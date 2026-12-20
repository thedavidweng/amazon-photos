package aphotos

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

type trackingFetch struct {
	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	requests    []int
	total       int
	latency     time.Duration
	failAt      map[int]error
	emptyPages  map[int]bool
	dupPages    map[int]int // offset -> duplicate every item of this offset
}

func newTrackingFetch(total int, latency time.Duration) *trackingFetch {
	return &trackingFetch{
		total:      total,
		latency:    latency,
		failAt:     map[int]error{},
		emptyPages: map[int]bool{},
		dupPages:   map[int]int{},
	}
}

func (f *trackingFetch) fetch(ctx context.Context, offset, limit int) (*Page[Node], error) {
	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	f.requests = append(f.requests, offset)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	if err, ok := f.failAt[offset]; ok {
		return nil, err
	}
	if f.latency > 0 {
		select {
		case <-time.After(f.latency):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.emptyPages[offset] {
		return &Page[Node]{Items: []Node{}, TotalCount: f.total, Offset: offset, Limit: limit, HasMore: true}, nil
	}
	if offset >= f.total {
		return &Page[Node]{Items: []Node{}, TotalCount: f.total, Offset: offset, Limit: limit}, nil
	}
	end := min(offset+limit, f.total)
	items := make([]Node, 0, end-offset)
	src := offset
	if dupFrom, ok := f.dupPages[offset]; ok {
		src = dupFrom
	}
	for i := 0; i < end-offset; i++ {
		items = append(items, Node{ID: fmt.Sprintf("node-%d", src+i)})
	}
	return &Page[Node]{
		Items:      items,
		TotalCount: f.total,
		Offset:     offset,
		Limit:      limit,
		HasMore:    end < f.total,
	}, nil
}

func idsOf(items []Node) []string {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	return ids
}

func TestParallelPaginationMatchesSequentialOrder(t *testing.T) {
	ctx := withPaginationConcurrency(context.Background(), 8)
	fetch := newTrackingFetch(10*MaxPageLimit, time.Millisecond)
	page, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch.fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 10*MaxPageLimit {
		t.Fatalf("got %d items", len(page.Items))
	}
	for i, id := range idsOf(page.Items) {
		want := fmt.Sprintf("node-%d", i)
		if id != want {
			t.Fatalf("item %d: got %s want %s", i, id, want)
		}
	}
	if !page.Complete {
		t.Fatal("expected complete page")
	}
}

func TestParallelPaginationCapsConcurrency(t *testing.T) {
	ctx := withPaginationConcurrency(context.Background(), 3)
	fetch := newTrackingFetch(20*MaxPageLimit, 2*time.Millisecond)
	if _, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch.fetch); err != nil {
		t.Fatal(err)
	}
	if fetch.maxInFlight > 3 {
		t.Fatalf("max in-flight %d exceeds cap 3", fetch.maxInFlight)
	}
	if fetch.maxInFlight < 2 {
		t.Fatalf("max in-flight %d: expected parallel fetching", fetch.maxInFlight)
	}
}

func TestParallelPaginationErrorMatchesSequentialStop(t *testing.T) {
	boom := errors.New("boom")
	total := 10 * MaxPageLimit
	failOffset := 4 * MaxPageLimit

	seq := newTrackingFetch(total, 0)
	seq.failAt[failOffset] = boom
	seqPage, seqErr := paginateUnbounded(context.Background(), "/search", 0, MaxPageLimit, seq.fetch)
	if seqErr == nil {
		t.Fatal("expected sequential error")
	}

	ctx := withPaginationConcurrency(context.Background(), 8)
	par := newTrackingFetch(total, 0)
	par.failAt[failOffset] = boom
	parPage, parErr := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, par.fetch)
	if parErr == nil {
		t.Fatal("expected parallel error")
	}

	if !slices.Equal(idsOf(seqPage.Items), idsOf(parPage.Items)) {
		t.Fatalf("parallel partial items differ from sequential: seq=%d par=%d", len(seqPage.Items), len(parPage.Items))
	}
	if parPage.NextOffset != seqPage.NextOffset {
		t.Fatalf("NextOffset: seq=%d par=%d", seqPage.NextOffset, parPage.NextOffset)
	}
	var partial *PartialResultError
	if !errors.As(parErr, &partial) {
		t.Fatalf("expected PartialResultError, got %v", parErr)
	}
	// No page beyond the failing offset may appear in the merged result.
	for _, item := range parPage.Items {
		var n int
		if _, err := fmt.Sscanf(item.ID, "node-%d", &n); err == nil && n >= failOffset {
			t.Fatalf("item %s from beyond failure point present", item.ID)
		}
	}
}

func TestParallelPaginationAllDupesTerminate(t *testing.T) {
	total := 10 * MaxPageLimit
	dupOffset := 2 * MaxPageLimit

	seq := newTrackingFetch(total, 0)
	seq.dupPages[dupOffset] = 0
	seqPage, _ := paginateUnbounded(context.Background(), "/search", 0, MaxPageLimit, seq.fetch)

	ctx := withPaginationConcurrency(context.Background(), 8)
	par := newTrackingFetch(total, 0)
	par.dupPages[dupOffset] = 0
	parPage, _ := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, par.fetch)

	if !slices.Equal(idsOf(seqPage.Items), idsOf(parPage.Items)) {
		t.Fatalf("all-dupes termination mismatch: seq=%d par=%d", len(seqPage.Items), len(parPage.Items))
	}
}

func TestParallelPaginationEmptyPageTerminate(t *testing.T) {
	total := 10 * MaxPageLimit
	emptyOffset := 3 * MaxPageLimit

	seq := newTrackingFetch(total, 0)
	seq.emptyPages[emptyOffset] = true
	seqPage, _ := paginateUnbounded(context.Background(), "/search", 0, MaxPageLimit, seq.fetch)

	ctx := withPaginationConcurrency(context.Background(), 8)
	par := newTrackingFetch(total, 0)
	par.emptyPages[emptyOffset] = true
	parPage, _ := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, par.fetch)

	if !slices.Equal(idsOf(seqPage.Items), idsOf(parPage.Items)) {
		t.Fatalf("empty-page termination mismatch: seq=%d par=%d", len(seqPage.Items), len(parPage.Items))
	}
}

func TestParallelPaginationUnknownTotalLookahead(t *testing.T) {
	// Server does not advertise a total count; hasMore drives termination.
	fetch := func(_ context.Context, offset, limit int) (*Page[Node], error) {
		total := 5 * MaxPageLimit
		if offset >= total {
			return &Page[Node]{Items: []Node{}, TotalCount: 0, Offset: offset, Limit: limit}, nil
		}
		end := min(offset+limit, total)
		items := make([]Node, 0, end-offset)
		for i := offset; i < end; i++ {
			items = append(items, Node{ID: fmt.Sprintf("node-%d", i)})
		}
		return &Page[Node]{Items: items, TotalCount: 0, Offset: offset, Limit: limit, HasMore: end < total}, nil
	}
	ctx := withPaginationConcurrency(context.Background(), 4)
	page, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 5*MaxPageLimit {
		t.Fatalf("got %d items", len(page.Items))
	}
	for i, id := range idsOf(page.Items) {
		if id != fmt.Sprintf("node-%d", i) {
			t.Fatalf("item %d out of order: %s", i, id)
		}
	}
}

func TestParallelPaginationBounded9999(t *testing.T) {
	ctx := withPaginationConcurrency(context.Background(), 8)
	fetch := newTrackingFetch(MaxNodeOffsetWindow, 0)
	page, err := paginateBounded9999(ctx, "/nodes", 0, MaxPageLimit, fetch.fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != MaxNodeOffsetWindow {
		t.Fatalf("got %d items", len(page.Items))
	}
	for i, id := range idsOf(page.Items) {
		if id != fmt.Sprintf("node-%d", i) {
			t.Fatalf("item %d out of order: %s", i, id)
		}
	}
}

func TestPagePlan(t *testing.T) {
	cases := []struct {
		name                             string
		from, limit, window, total, look int
		want                             []planEntry
	}{
		{"known total", 200, 200, 0, 600, 4, []planEntry{{200, 200}, {400, 200}}},
		{"unknown total lookahead", 200, 200, 0, 0, 3, []planEntry{{200, 200}, {400, 200}, {600, 200}}},
		{"bounded window clamps limit", 9800, 200, MaxNodeOffsetWindow, 20000, 4, []planEntry{{9800, 199}}},
		{"bounded window exhausted", 9999, 200, MaxNodeOffsetWindow, 20000, 4, nil},
		{"total reached", 600, 200, 0, 600, 4, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pagePlan(tc.from, tc.limit, tc.window, tc.total, tc.look)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestParallelPaginationCancelDiscardsSpeculative(t *testing.T) {
	// The failing page errors immediately; later speculative work must be canceled.
	ctx := withPaginationConcurrency(context.Background(), 2)
	fetch := newTrackingFetch(50*MaxPageLimit, 5*time.Millisecond)
	fetch.failAt[MaxPageLimit] = errors.New("boom")
	_, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch.fetch)
	if err == nil {
		t.Fatal("expected error")
	}
	if len(fetch.requests) > 10 {
		t.Fatalf("expected cancellation to limit speculative fetches, got %d requests", len(fetch.requests))
	}
}
