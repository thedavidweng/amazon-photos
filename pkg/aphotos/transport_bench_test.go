package aphotos_test

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thedavidweng/amazon-photos/pkg/aphotos"
)

func BenchmarkGetRootInflight32(b *testing.B) {
	var calls atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		time.Sleep(5 * time.Millisecond)
		return jsonResponse(req, http.StatusOK, `{"count":1,"data":[{"id":"root","ownerId":"owner","kind":"FOLDER","status":"AVAILABLE","isRoot":true}]}`), nil
	})
	client, err := aphotos.NewClient(aphotos.Options{
		Region: aphotos.RegionUS,
		Cookies: map[string]string{
			"session-id": "111-2222222-3333333",
			"ubid-main":  "130-0000000-0000000",
			"at-main":    "Atza|synthetic-token",
		},
		Transport:      rt,
		DisableRetries: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = client.Close() })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		before := calls.Load()
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if _, err := client.GetRoot(context.Background()); err != nil {
					b.Error(err)
				}
			})
		}
		wg.Wait()
		if got := calls.Load() - before; got != 1 {
			b.Fatalf("GetRoot made %d HTTP round trips for 32 concurrent callers, want 1", got)
		}
	}
}
