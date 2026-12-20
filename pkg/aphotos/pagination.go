package aphotos

import (
	"context"
	"fmt"
	"time"
)

const (
	MaxPageLimit        = 200
	MaxNodeOffsetWindow = 9999
)

type Page[T any] struct {
	Items                  []T                           `json:"items"`
	TotalCount             int                           `json:"totalCount"`
	Offset                 int                           `json:"offset"`
	Limit                  int                           `json:"limit"`
	NextOffset             int                           `json:"nextOffset"`
	HasMore                bool                          `json:"hasMore"`
	Complete               bool                          `json:"complete"`
	TruncatedByOffsetLimit bool                          `json:"truncatedByOffsetLimit,omitempty"`
	Warnings               []string                      `json:"warnings,omitempty"`
	Aggregations           map[string][]AggregationEntry `json:"aggregations,omitempty"`
}

func normalizeOffsetAndLimit(offset, limit int) (normOffset, normLimit int, err error) {
	if offset < 0 {
		return 0, 0, &InvalidFilterError{
			Message: fmt.Sprintf("offset must be >= 0, got %d", offset),
		}
	}
	if limit < 0 {
		return 0, 0, &InvalidFilterError{
			Message: fmt.Sprintf("limit must be >= 0, got %d", limit),
		}
	}
	if limit > MaxPageLimit {
		return 0, 0, &InvalidFilterError{
			Message: fmt.Sprintf("limit %d exceeds maximum page limit %d", limit, MaxPageLimit),
		}
	}
	if limit == 0 {
		limit = MaxPageLimit
	}
	return offset, limit, nil
}

func normalizeBoundedOffsetAndLimit(endpoint string, offset, limit int) (normOffset, normLimit int, err error) {
	if limit > MaxPageLimit {
		limit = MaxPageLimit
	}
	normOffset, normLimit, err = normalizeOffsetAndLimit(offset, limit)
	if err != nil {
		return 0, 0, err
	}
	if normOffset >= MaxNodeOffsetWindow {
		return 0, 0, &InvalidFilterError{
			Endpoint: endpoint,
			Message:  fmt.Sprintf("offset %d exceeds maximum node offset window %d", normOffset, MaxNodeOffsetWindow),
		}
	}
	if normOffset+normLimit > MaxNodeOffsetWindow {
		normLimit = MaxNodeOffsetWindow - normOffset
	}
	return normOffset, normLimit, nil
}

func buildSinglePage(items []Node, totalCount, offset, limit int, aggs map[string][]AggregationEntry) *Page[Node] {
	if items == nil {
		items = []Node{}
	}
	nextOffset := offset + limit
	var hasMore bool
	if totalCount > 0 {
		hasMore = offset+limit < totalCount && len(items) > 0
	} else {
		hasMore = len(items) == limit && limit > 0
	}
	return &Page[Node]{
		Items:        items,
		TotalCount:   totalCount,
		Offset:       offset,
		Limit:        limit,
		NextOffset:   nextOffset,
		HasMore:      hasMore,
		Complete:     true,
		Aggregations: aggs,
	}
}

func paginateUnbounded(
	ctx context.Context,
	endpoint string,
	startOffset int,
	pageLimit int,
	fetchPage func(ctx context.Context, offset, limit int) (*Page[Node], error),
) (*Page[Node], error) {
	return paginateNodes(ctx, endpoint, startOffset, pageLimit, 0, fetchPage)
}

func paginateBounded9999(
	ctx context.Context,
	endpoint string,
	startOffset int,
	pageLimit int,
	fetchPage func(ctx context.Context, offset, limit int) (*Page[Node], error),
) (*Page[Node], error) {
	return paginateNodes(ctx, endpoint, startOffset, pageLimit, MaxNodeOffsetWindow, fetchPage)
}

// paginateNodes merges deduplicated pages up to maxOffsetWindow (<=0 means unbounded).
// The first page is fetched serially to establish totalCount/hasMore/aggregations;
// later pages are fetched concurrently and merged strictly in ascending offset order,
// so partial results match the sequential stopping point exactly.
func paginateNodes(
	ctx context.Context,
	endpoint string,
	startOffset int,
	pageLimit int,
	maxOffsetWindow int,
	fetchPage func(ctx context.Context, offset, limit int) (*Page[Node], error),
) (*Page[Node], error) {
	bounded := maxOffsetWindow > 0
	if bounded && startOffset >= maxOffsetWindow {
		return nil, &InvalidFilterError{
			Endpoint: endpoint,
			Message:  fmt.Sprintf("offset %d exceeds maximum node offset window %d", startOffset, maxOffsetWindow),
		}
	}
	firstLimit := pageLimit
	if bounded {
		firstLimit = min(pageLimit, maxOffsetWindow-startOffset)
	}
	firstPage, err := fetchPage(ctx, startOffset, firstLimit)
	if err != nil {
		return nil, err
	}

	initCap := max(len(firstPage.Items), min(firstPage.TotalCount, MaxNodeOffsetWindow))
	state := newMergeState(len(firstPage.Items))
	merged := make([]Node, 0, initCap)
	state.appendUnique(&merged, firstPage.Items)

	totalCount := firstPage.TotalCount
	currentOffset := startOffset + firstLimit
	hasMore := firstPage.HasMore
	var warnings []string

	concurrency := paginationConcurrency(ctx)
	var fetchErr error
	fetchErrOffset := 0

	interrupted := func() (*Page[Node], error) {
		warnings = duplicateWarnings(state.dupCount)
		warnings = append(warnings, fmt.Sprintf("pagination interrupted at offset %d: %s", fetchErrOffset, Redact(fetchErr.Error())))
		partial := &Page[Node]{
			Items:        merged,
			TotalCount:   totalCount,
			Offset:       startOffset,
			Limit:        pageLimit,
			NextOffset:   fetchErrOffset,
			HasMore:      true,
			Complete:     false,
			Warnings:     warnings,
			Aggregations: firstPage.Aggregations,
		}
		return partial, &PartialResultError{
			Endpoint: endpoint,
			Message:  fmt.Sprintf("pagination incomplete at offset %d", fetchErrOffset),
			Warnings: warnings,
			Cause:    fetchErr,
		}
	}

	if concurrency <= 1 {
		for hasMore {
			if bounded && currentOffset >= maxOffsetWindow {
				break
			}
			if totalCount > 0 && currentOffset >= totalCount {
				break
			}
			stepLimit := pageLimit
			if bounded {
				stepLimit = min(pageLimit, maxOffsetWindow-currentOffset)
			}
			p, pErr := fetchPage(ctx, currentOffset, stepLimit)
			if pErr != nil {
				fetchErr = pErr
				fetchErrOffset = currentOffset
				return interrupted()
			}
			if p.TotalCount > totalCount {
				totalCount = p.TotalCount
			}
			if len(p.Items) == 0 {
				break
			}
			dupsBefore := state.dupCount
			state.appendUnique(&merged, p.Items)
			if state.dupCount-dupsBefore == len(p.Items) {
				break
			}
			currentOffset += stepLimit
			hasMore = p.HasMore
		}
	} else {
		terminated := false
		for hasMore && !terminated {
			entries := pagePlan(currentOffset, pageLimit, maxOffsetWindow, totalCount, concurrency)
			if len(entries) == 0 {
				break
			}
			mergePlanGroup(ctx, entries, concurrency, fetchPage, func(entry planEntry, p *Page[Node], pErr error) bool {
				if pErr != nil {
					fetchErr = pErr
					fetchErrOffset = entry.offset
					return false
				}
				if p.TotalCount > totalCount {
					totalCount = p.TotalCount
				}
				if len(p.Items) == 0 {
					terminated = true
					return false
				}
				dupsBefore := state.dupCount
				state.appendUnique(&merged, p.Items)
				if state.dupCount-dupsBefore == len(p.Items) {
					terminated = true
					return false
				}
				currentOffset = entry.offset + entry.limit
				hasMore = p.HasMore
				return p.HasMore
			})
			if fetchErr != nil {
				return interrupted()
			}
		}
	}
	dupCount := state.dupCount

	warnings = duplicateWarnings(dupCount)

	if bounded && (totalCount > maxOffsetWindow || (hasMore && currentOffset >= maxOffsetWindow)) {
		truncMsg := fmt.Sprintf("result count %d exceeds %s offset+limit window %d; enable TimeWindowSubdivide to avoid truncation", totalCount, endpoint, maxOffsetWindow)
		warnings = append(warnings, truncMsg)
		partial := &Page[Node]{
			Items:                  merged,
			TotalCount:             totalCount,
			Offset:                 startOffset,
			Limit:                  pageLimit,
			NextOffset:             currentOffset,
			HasMore:                true,
			Complete:               false,
			TruncatedByOffsetLimit: true,
			Warnings:               warnings,
			Aggregations:           firstPage.Aggregations,
		}
		return partial, &PartialResultError{
			Endpoint: endpoint,
			Message:  truncMsg,
			Warnings: warnings,
		}
	}

	return completePagination(endpoint, &Page[Node]{
		Items:        merged,
		TotalCount:   max(totalCount, len(merged)),
		Offset:       startOffset,
		Limit:        pageLimit,
		NextOffset:   currentOffset,
		HasMore:      false,
		Complete:     true,
		Warnings:     warnings,
		Aggregations: firstPage.Aggregations,
	})
}

func completePagination(endpoint string, page *Page[Node]) (*Page[Node], error) {
	if page.Offset+len(page.Items) < page.TotalCount {
		page.Complete = false
		page.HasMore = true
		message := fmt.Sprintf("pagination returned %d unique nodes from offset %d of advertised count %d", len(page.Items), page.Offset, page.TotalCount)
		page.Warnings = append(page.Warnings, message)
		return page, &PartialResultError{
			Endpoint: endpoint,
			Message:  message,
			Warnings: page.Warnings,
		}
	}
	return page, nil
}

func duplicateWarnings(dupCount int) []string {
	if dupCount > 0 {
		return []string{fmt.Sprintf("deduplicated %d duplicate node(s) across page boundaries", dupCount)}
	}
	return nil
}

type timeWindow struct {
	low           time.Time
	high          time.Time
	inclusiveLow  bool
	inclusiveHigh bool
}

func subdivideByTimeWindows(
	ctx context.Context,
	endpoint string,
	baseFilter string,
	dateField string,
	start, end time.Time,
	pageLimit int,
	fetchWithFilter func(ctx context.Context, filter string, offset, limit int) (*Page[Node], error),
) (*Page[Node], error) {
	if dateField == "" {
		dateField = "createdDate"
	}
	now := time.Now().UTC()
	if start.IsZero() {
		start = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	} else {
		start = start.UTC()
	}
	if end.IsZero() {
		end = now.Add(24 * time.Hour)
	} else {
		end = end.UTC()
	}
	if start.After(end) {
		return nil, &InvalidFilterError{
			Endpoint: endpoint,
			Message:  "WindowStart cannot be after WindowEnd",
		}
	}

	state := newMergeState(0)
	var merged []Node
	var warnings []string

	stack := []timeWindow{
		{low: start, high: end, inclusiveLow: true, inclusiveHigh: true},
	}

	for len(stack) > 0 {
		win := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		winFilter, err := composeWindowFilter(baseFilter, dateField, win)
		if err != nil {
			return nil, err
		}

		firstPage, err := fetchWithFilter(ctx, winFilter, 0, pageLimit)
		if err != nil {
			warnings = duplicateWarnings(state.dupCount)
			partial := &Page[Node]{
				Items:      merged,
				TotalCount: len(merged),
				Offset:     0,
				Limit:      pageLimit,
				HasMore:    true,
				Complete:   false,
				Warnings:   warnings,
			}
			return partial, &PartialResultError{
				Endpoint: endpoint,
				Message:  "time-window subdivision interrupted",
				Warnings: warnings,
				Cause:    err,
			}
		}

		if firstPage.TotalCount > MaxNodeOffsetWindow {
			span := win.high.Sub(win.low)
			if span <= time.Second {
				truncMsg := fmt.Sprintf("single-second time window still exceeds %d nodes (count=%d)", MaxNodeOffsetWindow, firstPage.TotalCount)
				warnings = duplicateWarnings(state.dupCount)
				warnings = append(warnings, truncMsg)
				partial := &Page[Node]{
					Items:                  merged,
					TotalCount:             firstPage.TotalCount,
					Offset:                 0,
					Limit:                  pageLimit,
					HasMore:                true,
					Complete:               false,
					TruncatedByOffsetLimit: true,
					Warnings:               warnings,
				}
				return partial, &PartialResultError{
					Endpoint: endpoint,
					Message:  truncMsg,
					Warnings: warnings,
				}
			}
			mid := win.low.Add(span / 2).UTC().Truncate(time.Second)
			if !mid.After(win.low) {
				mid = win.low.Add(time.Second)
			}
			// Push second half first so first half is popped next (chronological traversal).
			stack = append(stack,
				timeWindow{low: mid, high: win.high, inclusiveLow: true, inclusiveHigh: win.inclusiveHigh},
				timeWindow{low: win.low, high: mid, inclusiveLow: win.inclusiveLow, inclusiveHigh: false},
			)
			continue
		}

		winPage, err := paginateBounded9999(ctx, endpoint, 0, pageLimit, func(ctx context.Context, offset, limit int) (*Page[Node], error) {
			if offset == 0 && limit == pageLimit {
				return firstPage, nil
			}
			return fetchWithFilter(ctx, winFilter, offset, limit)
		})
		if err != nil {
			state.appendUnique(&merged, winPage.Items)
			warnings = duplicateWarnings(state.dupCount)
			warnings = append(warnings, winPage.Warnings...)
			partial := &Page[Node]{
				Items:                  merged,
				TotalCount:             len(merged),
				Offset:                 0,
				Limit:                  pageLimit,
				HasMore:                true,
				Complete:               false,
				TruncatedByOffsetLimit: winPage.TruncatedByOffsetLimit,
				Warnings:               warnings,
			}
			return partial, err
		}

		state.appendUnique(&merged, winPage.Items)
	}

	warnings = duplicateWarnings(state.dupCount)
	return &Page[Node]{
		Items:      merged,
		TotalCount: len(merged),
		Offset:     0,
		Limit:      pageLimit,
		NextOffset: len(merged),
		HasMore:    false,
		Complete:   true,
		Warnings:   warnings,
	}, nil
}

func composeWindowFilter(baseFilter, dateField string, win timeWindow) (string, error) {
	rangeExpr, err := NewFilter().DateRange(dateField, win.low, win.high, win.inclusiveLow, win.inclusiveHigh).Build()
	if err != nil {
		return "", err
	}
	if baseFilter == "" {
		return rangeExpr, nil
	}
	return fmt.Sprintf("(%s) AND %s", baseFilter, rangeExpr), nil
}
