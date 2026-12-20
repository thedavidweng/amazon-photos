package aphotos

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func latencyFetch(total int, latency time.Duration) func(ctx context.Context, offset, limit int) (*Page[Node], error) {
	return func(ctx context.Context, offset, limit int) (*Page[Node], error) {
		select {
		case <-time.After(latency):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if offset >= total {
			return &Page[Node]{Items: []Node{}, TotalCount: total, Offset: offset, Limit: limit}, nil
		}
		end := min(offset+limit, total)
		items := make([]Node, 0, end-offset)
		for i := offset; i < end; i++ {
			items = append(items, Node{ID: fmt.Sprintf("node-%d", i)})
		}
		return &Page[Node]{
			Items:      items,
			TotalCount: total,
			Offset:     offset,
			Limit:      limit,
			HasMore:    end < total,
		}, nil
	}
}

func benchLatency(b *testing.B, concurrency int) {
	ctx := withPaginationConcurrency(context.Background(), concurrency)
	fetch := latencyFetch(50*MaxPageLimit, 5*time.Millisecond)
	b.ReportAllocs()
	for b.Loop() {
		page, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch)
		if err != nil {
			b.Fatal(err)
		}
		if len(page.Items) != 50*MaxPageLimit {
			b.Fatalf("got %d items", len(page.Items))
		}
	}
}

func BenchmarkPaginationLatency50x5ms(b *testing.B) {
	benchLatency(b, 8)
}

func BenchmarkPaginationLatency50x5msConc4(b *testing.B) {
	benchLatency(b, 4)
}
