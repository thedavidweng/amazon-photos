package aphotos

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type preflightRoundTripFunc func(*http.Request) (*http.Response, error)

func (f preflightRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newPreflightTestClient(t *testing.T, rt http.RoundTripper) *Client {
	t.Helper()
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
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func jsonResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestUploadPreflightSkipSeeksHashesAndUploadsZeroBytes(t *testing.T) {
	prefix := []byte("prefix")
	payload := []byte("content-after-prefix")
	all := append(append([]byte(nil), prefix...), payload...)
	sum := md5.Sum(payload)
	remoteMD5 := strings.ToUpper(hex.EncodeToString(sum[:]))

	var postCalls atomic.Int32
	var uploadedBytes atomic.Int64
	client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			if got := req.URL.Query().Get("limit"); got != "200" {
				t.Errorf("limit = %q, want 200", got)
			}
			filters := req.URL.Query().Get("filters")
			for _, want := range []string{"kind:FILE", "status:AVAILABLE", "name:seekable.bin", "parents:ROOT"} {
				if !strings.Contains(filters, want) {
					t.Errorf("filters %q missing %q", filters, want)
				}
			}
			body := fmt.Sprintf(`{"count":1,"data":[{"id":"REMOTE_SEEK","name":"seekable.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q,"size":%d}}]}`, remoteMD5, len(payload))
			return jsonResponse(req, http.StatusOK, body), nil
		}
		postCalls.Add(1)
		n, _ := io.Copy(io.Discard, req.Body)
		uploadedBytes.Add(n)
		return jsonResponse(req, http.StatusCreated, `{"id":"UNEXPECTED_UPLOAD"}`), nil
	}))

	reader := bytes.NewReader(all)
	if _, err := reader.Seek(int64(len(prefix)), io.SeekStart); err != nil {
		t.Fatal(err)
	}
	res, err := client.Upload(context.Background(), UploadRequest{
		Name:           "seekable.bin",
		ParentNodeID:   "ROOT",
		Body:           reader,
		Size:           int64(len(payload)),
		ConflictPolicy: ConflictSkip,
	})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if res.Status != TransferSkipped || res.Bytes != 0 || res.NodeID != "REMOTE_SEEK" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if postCalls.Load() != 0 || uploadedBytes.Load() != 0 {
		t.Fatalf("POST calls = %d, uploaded bytes = %d; want zero", postCalls.Load(), uploadedBytes.Load())
	}
	pos, err := reader.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatal(err)
	}
	if pos != int64(len(prefix)) {
		t.Fatalf("seeker position = %d, want rewound to %d", pos, len(prefix))
	}
	if !strings.EqualFold(res.MD5, remoteMD5) {
		t.Fatalf("MD5 = %q, want %q", res.MD5, remoteMD5)
	}
}

type cancelingReadSeeker struct {
	r      *bytes.Reader
	cancel context.CancelFunc
	once   atomic.Bool
}

func (r *cancelingReadSeeker) Read(p []byte) (int, error) {
	if r.once.CompareAndSwap(false, true) {
		r.cancel()
	}
	return r.r.Read(p)
}

func (r *cancelingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return r.r.Seek(offset, whence)
}

func TestUploadPreflightContextCancelDuringHashDoesNotSkip(t *testing.T) {
	payload := bytes.Repeat([]byte("timeout-sensitive"), 4096)
	sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(sum[:])
	var postCalls atomic.Int32
	client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			body := fmt.Sprintf(`{"count":1,"data":[{"id":"REMOTE_TIMEOUT","name":"timeout.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q}}]}`, md5Hex)
			return jsonResponse(req, http.StatusOK, body), nil
		}
		postCalls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		return jsonResponse(req, http.StatusCreated, `{"id":"UNEXPECTED"}`), nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	reader := &cancelingReadSeeker{r: bytes.NewReader(payload), cancel: cancel}
	res, err := client.Upload(ctx, UploadRequest{
		Name:           "timeout.bin",
		ParentNodeID:   "ROOT",
		Body:           reader,
		Size:           int64(len(payload)),
		ConflictPolicy: ConflictSkip,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if res == nil || res.Status == TransferSkipped {
		t.Fatalf("unexpected skipped result: %+v", res)
	}
	if postCalls.Load() != 0 {
		t.Fatalf("POST calls = %d, want 0", postCalls.Load())
	}
}

func TestUploadPreflightAmbiguousCandidatesFallThroughToUpload(t *testing.T) {
	payload := []byte("ambiguous-content")
	sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(sum[:])
	var postCalls atomic.Int32
	client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			body := fmt.Sprintf(`{"count":2,"data":[{"id":"REMOTE_ONE","name":"ambiguous.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q}},{"id":"REMOTE_TWO","name":"ambiguous.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q}}]}`, md5Hex, md5Hex)
			return jsonResponse(req, http.StatusOK, body), nil
		}
		postCalls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		return jsonResponse(req, http.StatusCreated, `{"id":"AUTHORITATIVE_UPLOAD"}`), nil
	}))

	res, err := client.Upload(context.Background(), UploadRequest{
		Name:           "ambiguous.bin",
		ParentNodeID:   "ROOT",
		Body:           bytes.NewReader(payload),
		Size:           int64(len(payload)),
		ConflictPolicy: ConflictSkip,
	})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if res.Status != TransferConfirmed || res.Bytes != int64(len(payload)) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if postCalls.Load() != 1 {
		t.Fatalf("POST calls = %d, want 1 authoritative upload", postCalls.Load())
	}
}

func TestUploadPreflightPartialListingFallsThroughToUpload(t *testing.T) {
	payload := []byte("partial-listing-content")
	sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(sum[:])
	var postCalls atomic.Int32
	client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			body := fmt.Sprintf(`{"count":2,"data":[{"id":"REMOTE_PARTIAL","name":"partial.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q}}]}`, md5Hex)
			return jsonResponse(req, http.StatusOK, body), nil
		}
		postCalls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		return jsonResponse(req, http.StatusCreated, `{"id":"AUTHORITATIVE_PARTIAL_UPLOAD"}`), nil
	}))

	res, err := client.Upload(context.Background(), UploadRequest{
		Name:           "partial.bin",
		ParentNodeID:   "ROOT",
		Body:           bytes.NewReader(payload),
		Size:           int64(len(payload)),
		ConflictPolicy: ConflictSkip,
	})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if res.Status != TransferConfirmed || res.Bytes != int64(len(payload)) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if postCalls.Load() != 1 {
		t.Fatalf("POST calls = %d, want 1 authoritative upload", postCalls.Load())
	}
}

func TestUploadPreflightErrorAndNonSeekableBodyUseAuthoritativeUpload(t *testing.T) {
	payload := []byte("one-shot-content")
	sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(sum[:])

	t.Run("preflight error falls through", func(t *testing.T) {
		var postCalls atomic.Int32
		client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return nil, errors.New("metadata unavailable")
			}
			postCalls.Add(1)
			_, _ = io.Copy(io.Discard, req.Body)
			return jsonResponse(req, http.StatusCreated, `{"id":"UPLOADED_AFTER_PREFLIGHT_ERROR"}`), nil
		}))
		res, err := client.Upload(context.Background(), UploadRequest{
			Name:           "fallback.bin",
			ParentNodeID:   "ROOT",
			Body:           bytes.NewReader(payload),
			Size:           int64(len(payload)),
			ConflictPolicy: ConflictSkip,
		})
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		if res.Status != TransferConfirmed || postCalls.Load() != 1 {
			t.Fatalf("result = %+v, POST calls = %d", res, postCalls.Load())
		}
	})

	t.Run("non-seekable body never preflights", func(t *testing.T) {
		var getCalls atomic.Int32
		var postCalls atomic.Int32
		client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				getCalls.Add(1)
				body := fmt.Sprintf(`{"count":1,"data":[{"id":"REMOTE","name":"oneshot.bin","kind":"FILE","status":"AVAILABLE","contentProperties":{"md5":%q}}]}`, md5Hex)
				return jsonResponse(req, http.StatusOK, body), nil
			}
			postCalls.Add(1)
			_, _ = io.Copy(io.Discard, req.Body)
			return jsonResponse(req, http.StatusCreated, `{"id":"ONE_SHOT_UPLOAD"}`), nil
		}))
		nonSeekable := struct{ io.Reader }{bytes.NewReader(payload)}
		res, err := client.Upload(context.Background(), UploadRequest{
			Name:           "oneshot.bin",
			ParentNodeID:   "ROOT",
			Body:           nonSeekable,
			Size:           int64(len(payload)),
			ConflictPolicy: ConflictSkip,
		})
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		if res.Status != TransferConfirmed || postCalls.Load() != 1 {
			t.Fatalf("result = %+v, POST calls = %d", res, postCalls.Load())
		}
		if getCalls.Load() != 0 {
			t.Fatalf("GET calls = %d, want no preflight for one-shot body", getCalls.Load())
		}
	})
}

func TestUploadBatchPreflightSkipsHundredExistingFilesWithZeroBytes(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("already-in-cloud")
	sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(sum[:])
	count := 100
	nodes := make([]Node, count)
	paths := make([]string, count)
	for i := range count {
		name := fmt.Sprintf("photo%03d.jpg", i)
		paths[i] = filepath.Join(dir, name)
		if err := os.WriteFile(paths[i], payload, 0o600); err != nil {
			t.Fatal(err)
		}
		nodes[i] = Node{
			ID:     fmt.Sprintf("REMOTE_%03d", i),
			Name:   name,
			Kind:   NodeKindFile,
			Status: NodeStatusAvailable,
			ContentProperties: &ContentProperties{
				MD5:  md5Hex,
				Size: int64(len(payload)),
			},
		}
	}
	respBody, err := json.Marshal(nodesListResponse{Count: &count, Data: nodes})
	if err != nil {
		t.Fatal(err)
	}

	var postCalls atomic.Int32
	var uploadedBytes atomic.Int64
	var getCalls atomic.Int32
	client := newPreflightTestClient(t, preflightRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			getCalls.Add(1)
			return jsonResponse(req, http.StatusOK, string(respBody)), nil
		}
		postCalls.Add(1)
		n, _ := io.Copy(io.Discard, req.Body)
		uploadedBytes.Add(n)
		return jsonResponse(req, http.StatusConflict, `{"message":"NODE_EXISTS"}`), nil
	}))

	results, err := client.UploadBatch(context.Background(), paths, BatchUploadOptions{
		ParentNodeID:   "ROOT",
		ConflictPolicy: ConflictSkip,
		Concurrency:    4,
	})
	if err != nil {
		t.Fatalf("UploadBatch: %v", err)
	}
	if len(results) != count {
		t.Fatalf("results = %d, want %d", len(results), count)
	}
	for i, res := range results {
		if res.Status != TransferSkipped || res.Bytes != 0 || res.NodeID == "" {
			t.Fatalf("result %d = %+v, want zero-byte verified skip", i, res)
		}
	}
	if postCalls.Load() != 0 || uploadedBytes.Load() != 0 {
		t.Fatalf("POST calls = %d, uploaded bytes = %d; want zero", postCalls.Load(), uploadedBytes.Load())
	}
	if getCalls.Load() != int32(count) {
		t.Fatalf("GET calls = %d, want one preflight per file", getCalls.Load())
	}
}

func TestUploadConflictCandidateReducerAndDecisions(t *testing.T) {
	md5Hex := "0123456789abcdef0123456789abcdef"
	matching := Node{
		ID:     "MATCH",
		Name:   "same.jpg",
		Status: NodeStatusAvailable,
		ContentProperties: &ContentProperties{
			MD5: strings.ToUpper(md5Hex),
		},
	}
	otherName := Node{ID: "OTHER", Name: "other.jpg", Status: NodeStatusAvailable}
	trashed := Node{ID: "TRASHED", Name: "same.jpg", Status: NodeStatusTrash}

	reduced := reduceUploadConflictCandidates([]Node{otherName, trashed, matching}, "same.jpg", "ROOT", "", md5Hex)
	if reduced.eligible != 1 || reduced.exact == nil || reduced.exact.ID != "MATCH" {
		t.Fatalf("unexpected reduction: %+v", reduced)
	}
	node, skip := decideUploadPreflight(reduced, md5Hex)
	if !skip || node == nil || node.ID != "MATCH" {
		t.Fatalf("decision = %+v, %t", node, skip)
	}

	reduced = reduceUploadConflictCandidates([]Node{matching, matching}, "same.jpg", "ROOT", "", md5Hex)
	if _, skip := decideUploadPreflight(reduced, md5Hex); skip {
		t.Fatal("ambiguous candidates must not skip in preflight")
	}
}
