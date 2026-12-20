package aphotos_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

func sleepFakeLatency(d time.Duration) {
	// Sleep overshoot is large enough to distort millisecond-scale concurrency benchmarks.
	deadline := time.Now().Add(d)
	if d > 700*time.Microsecond {
		time.Sleep(d - 700*time.Microsecond)
	}
	for time.Now().Before(deadline) {
	}
}

type nodeMutationBenchTransport struct {
	latency time.Duration
	trashed sync.Map
	gets    atomic.Int64
	patches atomic.Int64
}

func (rt *nodeMutationBenchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	sleepFakeLatency(rt.latency)

	if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/drive/v1/nodes/") {
		rt.gets.Add(1)
		id := strings.TrimPrefix(req.URL.Path, "/drive/v1/nodes/")
		status := "AVAILABLE"
		if _, ok := rt.trashed.Load(id); ok {
			status = "TRASH"
		}
		return jsonResponse(req, http.StatusOK, fmt.Sprintf(`{"id":%q,"kind":"FILE","status":%q}`, id, status)), nil
	}
	if req.Method == http.MethodPatch && req.URL.Path == "/drive/v1/trash" {
		rt.patches.Add(1)
		var body struct {
			Value []string `json:"value"`
		}
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &body)
		for _, id := range body.Value {
			rt.trashed.Store(id, true)
		}
		return jsonResponse(req, http.StatusOK, `{}`), nil
	}
	if req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/drive/v1/nodes/") {
		rt.patches.Add(1)
		id := strings.TrimPrefix(req.URL.Path, "/drive/v1/nodes/")
		return jsonResponse(req, http.StatusOK, fmt.Sprintf(`{"id":%q,"kind":"FILE","settings":{"favorite":true}}`, id)), nil
	}
	return jsonResponse(req, http.StatusNotFound, `{"message":"unexpected benchmark request"}`), nil
}

func (rt *nodeMutationBenchTransport) reset() {
	rt.trashed.Clear()
	rt.gets.Store(0)
	rt.patches.Store(0)
}

func newNodeMutationBenchClient(b *testing.B, rt http.RoundTripper, concurrency int) *aphotos.Client {
	b.Helper()
	client, err := aphotos.NewClient(aphotos.Options{
		Region: aphotos.RegionUS,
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
		b.Fatalf("NewClient failed: %v", err)
	}
	return client
}

func benchmarkNodeIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("node-%03d", i)
	}
	return ids
}

func benchmarkMoveToTrash100x5ms(b *testing.B, concurrency int) {
	rt := &nodeMutationBenchTransport{latency: 5 * time.Millisecond}
	client := newNodeMutationBenchClient(b, rt, concurrency)
	ids := benchmarkNodeIDs(100)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		rt.reset()
		b.StartTimer()
		if err := client.MoveToTrash(ctx, ids); err != nil {
			b.Fatalf("MoveToTrash failed: %v", err)
		}
	}
}

func BenchmarkMoveToTrash100x5ms(b *testing.B) {
	benchmarkMoveToTrash100x5ms(b, 8)
}

func BenchmarkMoveToTrash100x5msConcurrency4(b *testing.B) {
	benchmarkMoveToTrash100x5ms(b, 4)
}

func benchmarkSetFavorite100x5ms(b *testing.B, concurrency int) {
	rt := &nodeMutationBenchTransport{latency: 5 * time.Millisecond}
	client := newNodeMutationBenchClient(b, rt, concurrency)
	ids := benchmarkNodeIDs(100)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := client.SetFavorite(ctx, ids, true); err != nil {
			b.Fatalf("SetFavorite failed: %v", err)
		}
	}
}

func BenchmarkSetFavorite100x5ms(b *testing.B) {
	benchmarkSetFavorite100x5ms(b, 8)
}

func BenchmarkSetFavorite100x5msConcurrency4(b *testing.B) {
	benchmarkSetFavorite100x5ms(b, 4)
}
