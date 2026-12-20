package aphotos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type nodeOpsRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn nodeOpsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func nodeOpsJSONResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func newNodeOpsTestClient(t *testing.T, rt http.RoundTripper, concurrency int) *Client {
	t.Helper()
	client, err := NewClient(Options{
		Region: RegionUS,
		Cookies: map[string]string{
			"session-id": "111-2222222-3333333",
			"ubid-main":  "130-0000000-0000000",
			"at-main":    "Atza|synthetic-token",
		},
		Transport:              rt,
		DisableRetries:         true,
		MaxMetadataConcurrency: concurrency,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	return client
}

func TestPlanNodeIDsNormalizesAndIndexesInput(t *testing.T) {
	plan, err := planNodeIDs([]string{" first ", "second", "\tthird\n"})
	if err != nil {
		t.Fatalf("planNodeIDs returned error: %v", err)
	}
	want := []indexedNodeID{{index: 0, id: "first"}, {index: 1, id: "second"}, {index: 2, id: "third"}}
	if len(plan) != len(want) {
		t.Fatalf("plan length = %d, want %d", len(plan), len(want))
	}
	for i := range want {
		if plan[i] != want[i] {
			t.Fatalf("plan[%d] = %+v, want %+v", i, plan[i], want[i])
		}
	}
	ids := nodeIDsFromPlan(plan)
	if strings.Join(ids, ",") != "first,second,third" {
		t.Fatalf("unexpected flattened IDs: %v", ids)
	}
}

func TestChunkNodeIDsUsesInputOrderAndMaxTrashBatchSize(t *testing.T) {
	ids := make([]string, 120)
	for i := range ids {
		ids[i] = fmt.Sprintf("node-%03d", i)
	}
	chunks := chunkNodeIDs(ids, MaxTrashBatchSize)
	if len(chunks) != 3 || len(chunks[0]) != 50 || len(chunks[1]) != 50 || len(chunks[2]) != 20 {
		t.Fatalf("unexpected chunk sizes: %v", []int{len(chunks[0]), len(chunks[1]), len(chunks[2])})
	}
	if chunks[0][0] != "node-000" || chunks[1][0] != "node-050" || chunks[2][19] != "node-119" {
		t.Fatalf("chunks do not preserve input order")
	}
}

func TestExecuteIndexedNodeOpsBoundsConcurrencyAndRestoresInputOrder(t *testing.T) {
	plan, err := planNodeIDs([]string{"n-0", "n-1", "n-2", "n-3", "n-4", "n-5"})
	if err != nil {
		t.Fatalf("planNodeIDs returned error: %v", err)
	}
	var current atomic.Int32
	var maxSeen atomic.Int32
	results := executeIndexedNodeOps(context.Background(), 3, plan, func(ctx context.Context, item indexedNodeID) (string, error) {
		now := current.Add(1)
		for {
			maxValue := maxSeen.Load()
			if now <= maxValue || maxSeen.CompareAndSwap(maxValue, now) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		current.Add(-1)
		return item.id, nil
	})
	if len(results) != len(plan) {
		t.Fatalf("got %d results, want %d", len(results), len(plan))
	}
	for i, result := range results {
		if result.err != nil || result.index != i || result.value != fmt.Sprintf("n-%d", i) {
			t.Fatalf("result[%d] = %+v", i, result)
		}
	}
	if got := maxSeen.Load(); got < 2 || got > 3 {
		t.Fatalf("max concurrency = %d, want 2..3", got)
	}
}

func TestLowestIndexedNodeFailureIsDeterministic(t *testing.T) {
	low := errors.New("lower input failure")
	high := errors.New("higher input failure")
	results := []indexedNodeResult[int]{
		{index: 4, err: high},
		{index: 1, err: low},
		{index: 3},
	}
	if got := lowestIndexedNodeFailure(results); !errors.Is(got, low) {
		t.Fatalf("got %v, want lower input failure", got)
	}
	if got := lowestIndexedNodeFailure([]indexedNodeResult[int]{{index: 0}}); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
}

func TestSetFavoriteConcurrentPartialFailureReturnsOrderedSuccesses(t *testing.T) {
	var current atomic.Int32
	var maxSeen atomic.Int32
	rt := nodeOpsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		now := current.Add(1)
		for {
			maxValue := maxSeen.Load()
			if now <= maxValue || maxSeen.CompareAndSwap(maxValue, now) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		current.Add(-1)

		id := strings.TrimPrefix(req.URL.Path, "/drive/v1/nodes/")
		if id == "n-2" {
			return nodeOpsJSONResponse(req, http.StatusNotFound, `{"message":"node not found"}`), nil
		}
		return nodeOpsJSONResponse(req, http.StatusOK, fmt.Sprintf(`{"id":%q,"settings":{"favorite":true}}`, id)), nil
	})
	client := newNodeOpsTestClient(t, rt, 4)
	nodes, err := client.SetFavorite(context.Background(), []string{"n-1", "n-2", "n-3", "n-4"}, true)
	if err == nil {
		t.Fatal("expected partial failure")
	}
	var partial *PartialResultError
	if !errors.As(err, &partial) {
		t.Fatalf("expected PartialResultError, got %T (%v)", err, err)
	}
	var notFound *NotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("expected wrapped NotFoundError, got %T (%v)", err, err)
	}
	if len(nodes) != 3 || nodes[0].ID != "n-1" || nodes[1].ID != "n-3" || nodes[2].ID != "n-4" {
		t.Fatalf("successful nodes not reassembled in input order: %+v", nodes)
	}
	if got := maxSeen.Load(); got < 2 || got > 4 {
		t.Fatalf("max concurrency = %d, want 2..4", got)
	}
}

func TestMoveToTrashUsesParallelReadsAndSerialChunks(t *testing.T) {
	const count = 12
	var mu sync.Mutex
	var current atomic.Int32
	var maxSeen atomic.Int32
	trashed := make(map[string]bool, count)
	gets := 0
	trashPatches := 0

	rt := nodeOpsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		now := current.Add(1)
		for {
			maxValue := maxSeen.Load()
			if now <= maxValue || maxSeen.CompareAndSwap(maxValue, now) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		current.Add(-1)

		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/drive/v1/nodes/") {
			gets++
			id := strings.TrimPrefix(req.URL.Path, "/drive/v1/nodes/")
			status := "AVAILABLE"
			if trashed[id] {
				status = "TRASH"
			}
			return nodeOpsJSONResponse(req, http.StatusOK, fmt.Sprintf(`{"id":%q,"kind":"FILE","status":%q}`, id, status)), nil
		}
		if req.Method == http.MethodPatch && req.URL.Path == "/drive/v1/trash" {
			trashPatches++
			for i := range count {
				trashed[fmt.Sprintf("n-%02d", i)] = true
			}
			return nodeOpsJSONResponse(req, http.StatusOK, `{}`), nil
		}
		return nodeOpsJSONResponse(req, http.StatusNotFound, `{"message":"unexpected request"}`), nil
	})

	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("n-%02d", i)
	}
	client := newNodeOpsTestClient(t, rt, 4)
	if err := client.MoveToTrash(context.Background(), ids); err != nil {
		t.Fatalf("MoveToTrash returned error: %v", err)
	}
	if gets != 2*count || trashPatches != 1 {
		t.Fatalf("request counts: gets=%d trash patches=%d, want %d and 1", gets, trashPatches, 2*count)
	}
	if got := maxSeen.Load(); got < 2 || got > 4 {
		t.Fatalf("max concurrency = %d, want 2..4", got)
	}
}
