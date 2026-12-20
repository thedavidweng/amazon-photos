package aphotos

import (
	"context"
	"fmt"
	"testing"
)

func benchFetch(total int) func(ctx context.Context, offset, limit int) (*Page[Node], error) {
	return func(_ context.Context, offset, limit int) (*Page[Node], error) {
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

func BenchmarkPaginateUnbounded50Pages(b *testing.B) {
	ctx := context.Background()
	fetch := benchFetch(50 * MaxPageLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPaginateBounded9999(b *testing.B) {
	ctx := context.Background()
	fetch := benchFetch(MaxNodeOffsetWindow)
	b.ReportAllocs()
	for b.Loop() {
		page, err := paginateBounded9999(ctx, "/nodes", 0, MaxPageLimit, fetch)
		if err != nil {
			b.Fatal(err)
		}
		if len(page.Items) != MaxNodeOffsetWindow {
			b.Fatalf("got %d items", len(page.Items))
		}
	}
}

func BenchmarkPaginateUnbounded50PagesParallel(b *testing.B) {
	ctx := withPaginationConcurrency(context.Background(), DefaultMetadataConcurrency)
	fetch := benchFetch(50 * MaxPageLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := paginateUnbounded(ctx, "/search", 0, MaxPageLimit, fetch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPaginateBounded9999Parallel(b *testing.B) {
	ctx := withPaginationConcurrency(context.Background(), DefaultMetadataConcurrency)
	fetch := benchFetch(MaxNodeOffsetWindow)
	b.ReportAllocs()
	for b.Loop() {
		page, err := paginateBounded9999(ctx, "/nodes", 0, MaxPageLimit, fetch)
		if err != nil {
			b.Fatal(err)
		}
		if len(page.Items) != MaxNodeOffsetWindow {
			b.Fatalf("got %d items", len(page.Items))
		}
	}
}
