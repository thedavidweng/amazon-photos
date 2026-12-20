package aphotos

import (
	"fmt"
	"strings"
	"testing"
)

func TestDecodeNodesListPreservesExactRawAndSchema(t *testing.T) {
	first := `{ "id":"n1", "name":"quote \"inside\".mp4", "kind":"FILE", "status":"AVAILABLE", "ownerId":"owner", "parents":["root"], "createdDate":"2025-01-02T03:04:05.000Z", "modifiedDate":"2025-01-03T03:04:05.000Z", "contentProperties":{"size":"123", "contentDate":"2025-01-01T03:04:05.000Z", "video":{"bitrate":22368.0, "frameRate":29.97}}, "settings":{"favorite":true}, "future":{"nested":[1,2,3]} }`
	input := `{"count":2,"data":[` + first + `,{"info":{"nodeId":"fallback"},"kind":"FOLDER","status":"AVAILABLE"}],"aggregations":{"x":1}}`
	var resp nodesListResponse
	if err := decodeNodesListResponse([]byte(input), &resp); err != nil {
		t.Fatalf("decodeNodesListResponse failed: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("len(Data) = %d, want 2", len(resp.Data))
	}
	if string(resp.Data[0].Raw) != first {
		t.Fatalf("Raw changed:\n got %q\nwant %q", resp.Data[0].Raw, first)
	}
	if resp.Data[0].Name != `quote "inside".mp4` {
		t.Fatalf("Name = %q", resp.Data[0].Name)
	}
	if resp.Data[0].ContentProperties == nil || resp.Data[0].ContentProperties.Size != 123 || resp.Data[0].ContentProperties.Video == nil || resp.Data[0].ContentProperties.Video.Bitrate != 22368 {
		t.Fatalf("ContentProperties = %+v", resp.Data[0].ContentProperties)
	}
	if resp.Data[1].ID != "fallback" {
		t.Fatalf("fallback ID = %q", resp.Data[1].ID)
	}
	if string(resp.Aggregations) != `{"x":1}` {
		t.Fatalf("Aggregations = %q", resp.Aggregations)
	}
}

func TestDecodeNodesListParallelPagePreservesOrder(t *testing.T) {
	var body strings.Builder
	body.WriteString(`{"count":200,"data":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `{"id":"node%03d","kind":"FILE","status":"AVAILABLE","contentProperties":{"video":{"bitrate":15000000}}}`, i)
	}
	body.WriteString(`]}`)
	var resp nodesListResponse
	if err := decodeNodesListResponse([]byte(body.String()), &resp); err != nil {
		t.Fatalf("decodeNodesListResponse failed: %v", err)
	}
	if len(resp.Data) != 200 {
		t.Fatalf("len(Data) = %d, want 200", len(resp.Data))
	}
	for i, node := range resp.Data {
		want := fmt.Sprintf("node%03d", i)
		if node.ID != want {
			t.Fatalf("Data[%d].ID = %q, want %q", i, node.ID, want)
		}
		if len(node.Raw) == 0 {
			t.Fatalf("Data[%d] has empty Raw", i)
		}
	}
}

func TestDecodeNodesListRejectsMalformedNode(t *testing.T) {
	var resp nodesListResponse
	if err := decodeNodesListResponse([]byte(`{"count":1,"data":[{"id":"broken","parents":[}]}]`), &resp); err == nil {
		t.Fatal("malformed node decoded without an error")
	}
}
