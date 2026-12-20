package aphotos_test

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetRootSingleflightSharesInflightCall(t *testing.T) {
	var calls atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		time.Sleep(5 * time.Millisecond)
		return jsonResponse(req, http.StatusOK, `{"count":1,"data":[{"id":"root","ownerId":"owner","kind":"FOLDER","status":"AVAILABLE","isRoot":true}]}`), nil
	})
	client := newTestClient(t, rt)

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			root, err := client.GetRoot(context.Background())
			if err != nil {
				t.Errorf("GetRoot failed: %v", err)
				return
			}
			if root.ID != "root" {
				t.Errorf("root.ID = %q, want root", root.ID)
			}
		})
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("HTTP round trips = %d, want 1", got)
	}
}

func TestGetRootSingleflightDoesNotCacheResultOrError(t *testing.T) {
	var calls atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			return jsonResponse(req, http.StatusBadGateway, `{"message":"unavailable"}`), nil
		}
		return jsonResponse(req, http.StatusOK, `{"count":1,"data":[{"id":"root","ownerId":"owner","kind":"FOLDER","status":"AVAILABLE","isRoot":true}]}`), nil
	})
	client := newTestClient(t, rt)

	if _, err := client.GetRoot(context.Background()); err == nil {
		t.Fatal("first GetRoot succeeded, want error")
	}
	root, err := client.GetRoot(context.Background())
	if err != nil {
		t.Fatalf("second GetRoot failed: %v", err)
	}
	if root.ID != "root" {
		t.Fatalf("root.ID = %q, want root", root.ID)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("HTTP round trips = %d, want 2", got)
	}
}
