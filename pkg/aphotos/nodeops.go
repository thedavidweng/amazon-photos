package aphotos

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
)

const MaxTrashBatchSize = 50

type indexedNodeID struct {
	index int
	id    string
}

func planNodeIDs(nodeIDs []string) ([]indexedNodeID, error) {
	if len(nodeIDs) == 0 {
		return nil, &ConfigError{
			Field:   "node_ids",
			Message: "at least one node ID is required",
		}
	}
	plan := make([]indexedNodeID, 0, len(nodeIDs))
	for i, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, &ConfigError{
				Field:   "node_ids",
				Message: "node ID cannot be empty",
			}
		}
		plan = append(plan, indexedNodeID{index: i, id: id})
	}
	return plan, nil
}

func nodeIDsFromPlan(plan []indexedNodeID) []string {
	ids := make([]string, len(plan))
	for i, item := range plan {
		ids[i] = item.id
	}
	return ids
}

func chunkNodeIDs(ids []string, size int) [][]string {
	if size <= 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(ids)+size-1)/size)
	for start := 0; start < len(ids); start += size {
		end := min(start+size, len(ids))
		chunks = append(chunks, ids[start:end])
	}
	return chunks
}

type indexedNodeResult[T any] struct {
	index int
	value T
	err   error
}

func executeIndexedNodeOps[T any](ctx context.Context, concurrency int, plan []indexedNodeID, op func(context.Context, indexedNodeID) (T, error)) []indexedNodeResult[T] {
	results := make([]indexedNodeResult[T], len(plan))
	if len(plan) == 0 {
		return results
	}
	workers := min(max(concurrency, 1), len(plan))
	var next atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(plan) {
					return
				}
				item := plan[i]
				value, err := op(ctx, item)
				results[i] = indexedNodeResult[T]{index: item.index, value: value, err: err}
			}
		}()
	}
	wg.Wait()
	return results
}

func lowestIndexedNodeFailure[T any](results []indexedNodeResult[T]) error {
	failure := -1
	for i := range results {
		if results[i].err == nil {
			continue
		}
		if failure < 0 || results[i].index < results[failure].index {
			failure = i
		}
	}
	if failure < 0 {
		return nil
	}
	return results[failure].err
}

type indexedNodeOpStream[T any] struct {
	jobs    chan indexedNodeID
	results []indexedNodeResult[T]
	op      func(context.Context, indexedNodeID) (T, error)
	wg      sync.WaitGroup
}

func newIndexedNodeOpStream[T any](ctx context.Context, workers, size int, op func(context.Context, indexedNodeID) (T, error)) *indexedNodeOpStream[T] {
	stream := &indexedNodeOpStream[T]{
		jobs:    make(chan indexedNodeID, size),
		results: make([]indexedNodeResult[T], size),
		op:      op,
	}
	stream.startWorkers(ctx, workers)
	return stream
}

func (s *indexedNodeOpStream[T]) startWorkers(ctx context.Context, count int) {
	for range count {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for item := range s.jobs {
				value, err := s.op(ctx, item)
				s.results[item.index] = indexedNodeResult[T]{index: item.index, value: value, err: err}
			}
		}()
	}
}

func (s *indexedNodeOpStream[T]) enqueue(item indexedNodeID) {
	s.jobs <- item
}

func (s *indexedNodeOpStream[T]) finish() []indexedNodeResult[T] {
	close(s.jobs)
	s.wg.Wait()
	return s.results
}
