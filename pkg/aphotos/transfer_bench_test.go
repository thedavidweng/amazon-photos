package aphotos

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type benchRoundTripper struct {
	body []byte
}

func (rt *benchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Length":      {fmt.Sprintf("%d", len(rt.body))},
			"Content-Disposition": {`attachment; filename="bench.bin"`},
		},
		Body:    io.NopCloser(bytes.NewReader(rt.body)),
		Request: req,
	}, nil
}

func BenchmarkDownloadStreamCopy(b *testing.B) {
	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	rt := &benchRoundTripper{body: payload}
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
	md5Sum := fmt.Sprintf("%x", md5.Sum(payload))
	dir := b.TempDir()
	ctx := context.Background()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dest := filepath.Join(dir, fmt.Sprintf("run%d", i%64))
		if err := os.MkdirAll(dest, 0o755); err != nil {
			b.Fatal(err)
		}
		res, err := client.Download(ctx, DownloadRequest{
			NodeID:         "bench-node",
			OwnerID:        "bench-owner",
			DestDir:        dest,
			ExpectedSize:   int64(len(payload)),
			ExpectedMD5:    md5Sum,
			ConflictPolicy: ConflictRename,
		})
		if err != nil {
			b.Fatalf("download: %v", err)
		}
		if res.Bytes != int64(len(payload)) {
			b.Fatalf("bytes = %d", res.Bytes)
		}
		if err := os.Remove(res.LocalPath); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSanitizeSingleFileName(b *testing.B) {
	inputs := []string{
		"simple-photo.jpg",
		`C:\Users\test\Pictures\vacation photo (1).HEIC`,
		"nested/deep/path/\x01control\x7fchars.png",
		"",
		"../../etc/passwd",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sanitizeSingleFileName(inputs[i%len(inputs)])
	}
}

func BenchmarkCollectUploadFiles(b *testing.B) {
	dir := b.TempDir()
	for i := 0; i < 200; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("sub%02d", i%10))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("photo%03d.jpg", i)), []byte("x"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	paths := []string{dir}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		files, err := collectUploadFiles(paths, true, true)
		if err != nil {
			b.Fatal(err)
		}
		if len(files) == 0 {
			b.Fatal("no files collected")
		}
	}
}
