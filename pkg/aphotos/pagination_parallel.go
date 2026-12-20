package aphotos

import (
	"context"
	"sync"
	"sync/atomic"
)

type paginationConcurrencyKey struct{}

func withPaginationConcurrency(ctx context.Context, concurrency int) context.Context {
	return context.WithValue(ctx, paginationConcurrencyKey{}, concurrency)
}

// paginationConcurrency reads the parallel pagination fan-out from ctx.
// Callers that do not opt in stay strictly sequential.
func paginationConcurrency(ctx context.Context) int {
	if v, ok := ctx.Value(paginationConcurrencyKey{}).(int); ok && v > 0 {
		return v
	}
	return 1
}

type planEntry struct {
	offset int
	limit  int
}

// pagePlan computes the offsets to fetch after the first page: every page up
// to totalCount when known, otherwise a bounded lookahead group of lookahead pages.
func pagePlan(fromOffset, pageLimit, maxOffsetWindow, totalCount, lookahead int) []planEntry {
	bounded := maxOffsetWindow > 0
	var entries []planEntry
	off := fromOffset
	for (!bounded || off < maxOffsetWindow) && (totalCount <= 0 || off < totalCount) {
		lim := pageLimit
		if bounded {
			lim = min(pageLimit, maxOffsetWindow-off)
		}
		if lim <= 0 {
			break
		}
		entries = append(entries, planEntry{offset: off, limit: lim})
		off += lim
		if totalCount <= 0 && len(entries) >= lookahead {
			break
		}
	}
	return entries
}

type planResult struct {
	idx  int
	page *Page[Node]
	err  error
}

// mergePlanGroup fetches entries concurrently capped at concurrency and invokes
// handle strictly in ascending plan order. When handle returns false the group
// context is canceled and later speculative results are discarded.
func mergePlanGroup(
	ctx context.Context,
	entries []planEntry,
	concurrency int,
	fetch func(ctx context.Context, offset, limit int) (*Page[Node], error),
	handle func(entry planEntry, page *Page[Node], err error) bool,
) {
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan planResult, len(entries))
	workers := min(concurrency, len(entries))
	var next atomic.Int64
	next.Store(-1)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1))
				if i >= len(entries) {
					return
				}
				select {
				case <-groupCtx.Done():
					results <- planResult{idx: i, err: groupCtx.Err()}
					return
				default:
				}
				e := entries[i]
				p, err := fetch(groupCtx, e.offset, e.limit)
				results <- planResult{idx: i, page: p, err: err}
			}
		}()
	}

	pending := make(map[int]planResult, workers)
	idx := 0
	for idx < len(entries) {
		r, ok := pending[idx]
		if !ok {
			r = <-results
			if r.idx != idx {
				pending[r.idx] = r
				continue
			}
		}
		delete(pending, idx)
		if !handle(entries[idx], r.page, r.err) {
			cancel()
			wg.Wait()
			return
		}
		idx++
	}
	cancel()
	wg.Wait()
}

type mergeState struct {
	seen     map[string]struct{}
	dupCount int
}

func newMergeState(sizeHint int) *mergeState {
	return &mergeState{seen: make(map[string]struct{}, sizeHint)}
}

// add records id and reports whether it is new. Empty IDs are never deduplicated.
func (m *mergeState) add(id string) bool {
	if id == "" {
		return true
	}
	if _, exists := m.seen[id]; exists {
		m.dupCount++
		return false
	}
	m.seen[id] = struct{}{}
	return true
}

func (m *mergeState) appendUnique(dst *[]Node, src []Node) {
	for i := range src {
		if m.add(src[i].ID) {
			*dst = append(*dst, src[i])
		}
	}
}
