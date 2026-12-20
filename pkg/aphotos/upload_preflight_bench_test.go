package aphotos

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type throttledReadCloser struct {
	r        io.Reader
	bytesPer int64
	last     time.Time
	credit   time.Duration
}

func (t *throttledReadCloser) Read(p []byte) (int, error) {
	if len(p) > 16*1024 {
		p = p[:16*1024]
	}
	if t.last.IsZero() {
		t.last = time.Now()
	}
	elapsed := time.Since(t.last)
	t.credit += elapsed
	t.last = t.last.Add(elapsed)
	cost := time.Duration(len(p)) * time.Second / time.Duration(t.bytesPer)
	if cost > t.credit {
		delay := cost - t.credit
		time.Sleep(delay)
		t.last = t.last.Add(delay)
		t.credit = 0
	} else {
		t.credit -= cost
	}
	return t.r.Read(p)
}

func (t *throttledReadCloser) Close() error { return nil }

type uploadConflictBenchTransport struct {
	remoteMD5  string
	uploaded   atomic.Int64
	nodeLookup atomic.Int64
}

func (rt *uploadConflictBenchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		rt.nodeLookup.Add(1)
		body := fmt.Sprintf(`{"count":1,"data":[{"id":"REMOTE_HIT","name":"preflight.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q,"size":1048576}}]}`, rt.remoteMD5)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	}
	limited := &throttledReadCloser{r: req.Body, bytesPer: 1 << 20}
	buf := make([]byte, 16*1024)
	for {
		n, err := limited.Read(buf)
		if n > 0 {
			rt.uploaded.Add(int64(n))
		}
		if err != nil {
			break
		}
	}
	return &http.Response{
		StatusCode: http.StatusConflict,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"message":"NODE_EXISTS"}`)),
		Request:    req,
	}, nil
}

func BenchmarkUploadConflictSkipRemoteHit(b *testing.B) {
	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	sum := md5.Sum(payload)
	rt := &uploadConflictBenchTransport{remoteMD5: hex.EncodeToString(sum[:])}
	client, err := NewClient(Options{
		Region: RegionUS,
		Cookies: map[string]string{
			"session-id": "111-2222222-3333333",
			"ubid-main":  "130-0000000-0000000",
			"at-main":    "Atza|synthetic-token-value",
		},
		Transport:  rt,
		MaxRetries: 0,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	dir := b.TempDir()
	localPath := filepath.Join(dir, "preflight.bin")
	if err := os.WriteFile(localPath, payload, 0o600); err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := client.UploadFile(ctx, localPath, UploadOptions{
			ParentNodeID:   "ROOT",
			ConflictPolicy: ConflictSkip,
		})
		if err != nil {
			b.Fatalf("upload: %v", err)
		}
		if res.Status != TransferSkipped {
			b.Fatalf("status = %s", res.Status)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(rt.uploaded.Load())/float64(b.N), "uploaded-B/op")
}
