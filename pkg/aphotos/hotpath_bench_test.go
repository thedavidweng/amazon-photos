package aphotos

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

var (
	benchmarkNodesPageJSON = buildBenchmarkNodesPageJSON()
	benchmarkUsageJSON     = []byte(`{"lastCalculated":"2025-01-02T03:04:05.000Z","photo":{"billable":{"bytes":123456789,"count":1234},"total":{"bytes":"123456789","count":"1234"}},"video":{"billable":{"bytes":223456789,"count":223},"total":{"bytes":"223456789","count":223}},"other":{"billable":{"bytes":3456789,"count":34},"total":{"bytes":3456789,"count":34}},"doc":{"billable":{"bytes":456789,"count":45},"total":{"bytes":456789,"count":45}}}`)
	benchmarkSecretInput   = strings.Join([]string{
		`GET /cdproxy/templink/abcdef123456?X-Amz-Signature=secret&session-id=sessionsecret&sig=sigsecret`,
		`Cookie: session-id=sessionsecret; ubid-main=ubidsecret; at-main=atsecret`,
		`Authorization: Basic secret`,
		`token Atza|secret-token-value`,
		`x-amz-cf-id=cfsecret`,
	}, "\n")
	benchmarkStringSink string
	benchmarkNodeSink   nodesListResponse
	benchmarkUsageSink  Usage
)

func buildBenchmarkNodesPageJSON() []byte {
	var sb strings.Builder
	sb.Grow(200 * 600)
	sb.WriteString(`{"count":200,"data":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id":"node%03d","name":"video%03d.mp4","kind":"FILE","status":"AVAILABLE","ownerId":"owner","isRoot":false,"parents":["root"],"createdDate":"2025-01-02T03:04:05.000Z","modifiedDate":"2025-01-03T03:04:05.000Z","contentProperties":{"version":2,"size":12345678,"md5":"0123456789abcdef0123456789abcdef","contentType":"video/mp4","extension":"mp4","contentDate":"2025-01-01T03:04:05.000Z","video":{"width":1920,"height":1080,"duration":12.5,"videoCodec":"h264","audioCodec":"aac","frameRate":29.97,"bitrate":22368.0}},"settings":{"favorite":false,"hidden":false}}`, i, i)
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

func BenchmarkRedactCleanJSON(b *testing.B) {
	input := string(benchmarkNodesPageJSON)
	if got := Redact(input); got != input {
		b.Fatal("clean input changed")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = Redact(input)
	}
}

func BenchmarkRedactWithSecrets(b *testing.B) {
	input := benchmarkSecretInput
	if got := Redact(input); got == input {
		b.Fatal("secret input was not redacted")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = Redact(input)
	}
}

func BenchmarkUnmarshalNodesPage200(b *testing.B) {
	var check nodesListResponse
	if err := decodeNodesListResponse(benchmarkNodesPageJSON, &check); err != nil {
		b.Fatal(err)
	}
	if len(check.Data) != 200 {
		b.Fatalf("got %d nodes", len(check.Data))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var resp nodesListResponse
		_ = decodeNodesListResponse(benchmarkNodesPageJSON, &resp)
		benchmarkNodeSink = resp
	}
}

func BenchmarkUnmarshalUsage(b *testing.B) {
	var check Usage
	if err := json.Unmarshal(benchmarkUsageJSON, &check); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var usage Usage
		_ = json.Unmarshal(benchmarkUsageJSON, &usage)
		benchmarkUsageSink = usage
	}
}
