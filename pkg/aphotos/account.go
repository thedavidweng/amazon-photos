package aphotos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type nodesListResponse struct {
	Count        *int            `json:"count"`
	Data         []Node          `json:"data"`
	Aggregations json.RawMessage `json:"aggregations,omitempty"`
}

func (c *Client) readNodesJSON(ctx context.Context, endpoint string, params url.Values, resp *nodesListResponse) error {
	if err := c.doReadJSON(ctx, endpoint, params, resp); err != nil {
		return err
	}
	if resp.Count == nil || resp.Data == nil {
		return &RemoteProtocolError{
			Endpoint: endpoint,
			Message:  "node list response requires count and a data array",
		}
	}
	if *resp.Count < len(resp.Data) {
		return &RemoteProtocolError{
			Endpoint: endpoint,
			Message:  "node list count is less than the number of returned nodes",
		}
	}
	offset, _ := strconv.Atoi(params.Get("offset"))
	if len(resp.Data) == 0 && offset < *resp.Count {
		return &RemoteProtocolError{
			Endpoint: endpoint,
			Message:  fmt.Sprintf("empty node list at offset %d before advertised count %d", offset, *resp.Count),
		}
	}
	for i := range resp.Data {
		if strings.TrimSpace(resp.Data[i].ID) == "" {
			return &RemoteProtocolError{
				Endpoint: endpoint,
				Message:  fmt.Sprintf("node list item %d has no node ID", i),
			}
		}
	}
	return nil
}

type UsageBucket struct {
	Bytes int64 `json:"bytes"`
	Count int64 `json:"count"`
}

func (ub *UsageBucket) UnmarshalJSON(data []byte) error {
	var raw struct {
		Bytes flexInt64 `json:"bytes"`
		Count flexInt64 `json:"count"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	ub.Bytes = int64(raw.Bytes)
	ub.Count = int64(raw.Count)
	return nil
}

type UsageCategory struct {
	Billable UsageBucket `json:"billable"`
	Total    UsageBucket `json:"total"`
}

type Usage struct {
	LastCalculated time.Time                `json:"lastCalculated"`
	Photo          UsageCategory            `json:"photo"`
	Video          UsageCategory            `json:"video"`
	Other          UsageCategory            `json:"other"`
	Doc            UsageCategory            `json:"doc"`
	Categories     map[string]UsageCategory `json:"categories,omitempty"`
	Raw            json.RawMessage          `json:"-"`
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return err
	}
	u.Categories = make(map[string]UsageCategory)
	for k, v := range rawMap {
		if k == "lastCalculated" {
			var ts string
			if err := json.Unmarshal(v, &ts); err == nil {
				u.LastCalculated = parseOptionalUTCTime(ts)
			}
			continue
		}
		var cat UsageCategory
		if err := json.Unmarshal(v, &cat); err != nil {
			continue
		}
		u.Categories[k] = cat
		switch k {
		case "photo":
			u.Photo = cat
		case "video":
			u.Video = cat
		case "other":
			u.Other = cat
		case "doc":
			u.Doc = cat
		}
	}
	u.Raw = append(json.RawMessage(nil), data...)
	return nil
}

func (c *Client) GetRoot(ctx context.Context) (*Node, error) {
	c.rootFlightMu.Lock()
	if flight := c.rootFlight; flight != nil {
		flight.waiters++
		c.rootFlightMu.Unlock()
		select {
		case <-flight.done:
			return cloneNode(flight.root), flight.err
		case <-ctx.Done():
			c.rootFlightMu.Lock()
			flight.waiters--
			if flight.leaderGone && flight.waiters == 0 && flight.cancel != nil {
				flight.cancel()
			}
			c.rootFlightMu.Unlock()
			return nil, ctx.Err()
		}
	}
	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	flight := &rootNodeFlight{done: make(chan struct{}), cancel: cancel}
	c.rootFlight = flight
	c.rootFlightMu.Unlock()

	go func() {
		root, err := c.fetchRoot(flightCtx)
		c.rootFlightMu.Lock()
		flight.root, flight.err = root, err
		if c.rootFlight == flight {
			c.rootFlight = nil
		}
		close(flight.done)
		c.rootFlightMu.Unlock()
		cancel()
	}()

	select {
	case <-flight.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return cloneNode(flight.root), flight.err
	case <-ctx.Done():
		c.rootFlightMu.Lock()
		flight.leaderGone = true
		if flight.waiters == 0 && flight.cancel != nil {
			flight.cancel()
		}
		c.rootFlightMu.Unlock()
		return nil, ctx.Err()
	}
}

func cloneNode(node *Node) *Node {
	if node == nil {
		return nil
	}
	cp := *node
	if node.Parents != nil {
		cp.Parents = append([]string(nil), node.Parents...)
	}
	if node.ParentMap != nil {
		cp.ParentMap = make(map[string][]string, len(node.ParentMap))
		for k, v := range node.ParentMap {
			cp.ParentMap[k] = append([]string(nil), v...)
		}
	}
	if node.ContentProperties != nil {
		props := *node.ContentProperties
		if node.ContentProperties.Image != nil {
			img := *node.ContentProperties.Image
			props.Image = &img
		}
		if node.ContentProperties.Video != nil {
			vid := *node.ContentProperties.Video
			props.Video = &vid
		}
		cp.ContentProperties = &props
	}
	if node.Settings != nil {
		settings := *node.Settings
		cp.Settings = &settings
	}
	if node.Raw != nil {
		cp.Raw = append(json.RawMessage(nil), node.Raw...)
	}
	return &cp
}

func (c *Client) fetchRoot(ctx context.Context) (*Node, error) {
	params := baseQueryParams()
	params.Set("filters", "isRoot:true")

	var resp nodesListResponse
	if err := c.doReadJSON(ctx, "/nodes", params, &resp); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || strings.TrimSpace(resp.Data[0].ID) == "" {
		return nil, &RemoteProtocolError{
			Endpoint: "/nodes",
			Message:  "root node response contained no valid root node",
		}
	}
	root := resp.Data[0]
	return &root, nil
}

func (c *Client) GetNode(ctx context.Context, nodeID string) (*Node, error) {
	trimmedID := strings.TrimSpace(nodeID)
	if trimmedID == "" {
		return nil, &ConfigError{
			Field:   "node_id",
			Message: "node ID is required",
		}
	}
	path := fmt.Sprintf("/nodes/%s", url.PathEscape(trimmedID))
	var node Node
	if err := c.doReadJSON(ctx, path, baseQueryParams(), &node); err != nil {
		if nfErr, ok := errors.AsType[*NotFoundError](err); ok {
			nfErr.NodeID = trimmedID
		}
		return nil, err
	}
	if strings.TrimSpace(node.ID) == "" {
		return nil, &RemoteProtocolError{Endpoint: path, Message: "node response contained no node ID"}
	}
	return &node, nil
}

func (c *Client) GetUsage(ctx context.Context) (*Usage, error) {
	var usage Usage
	if err := c.doReadJSON(ctx, "/account/usage", baseQueryParams(), &usage); err != nil {
		return nil, err
	}
	return &usage, nil
}

func baseQueryParams() url.Values {
	q := make(url.Values, 4)
	q.Set("asset", "ALL")
	q.Set("tempLink", "false")
	q.Set("resourceVersion", "V2")
	q.Set("ContentType", "JSON")
	return q
}

type flexInt64 int64

func (fi *flexInt64) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		*fi = 0
		return nil
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = bytes.TrimSpace(raw[1 : len(raw)-1])
		if len(raw) == 0 {
			*fi = 0
			return nil
		}
	}
	if v, ok := parseInt64ASCII(raw); ok {
		*fi = flexInt64(v)
		return nil
	}
	if !bytes.ContainsAny(raw, ".eE") {
		_, err := strconv.ParseInt(string(raw), 10, 64)
		return fmt.Errorf("invalid integer value %q: %w", string(data), err)
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return fmt.Errorf("invalid integer value %q: %w", string(data), err)
	}
	*fi = flexInt64(int64(f))
	return nil
}

func parseInt64ASCII(raw []byte) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	i := 0
	negative := false
	if raw[0] == '+' || raw[0] == '-' {
		negative = raw[0] == '-'
		i = 1
	}
	if i == len(raw) {
		return 0, false
	}
	limit := uint64(1)<<63 - 1
	if negative {
		limit++
	}
	var value uint64
	for ; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := uint64(c - '0')
		if value > (limit-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
	}
	if negative {
		if value == uint64(1)<<63 {
			return -1 << 63, true
		}
		return -int64(value), true
	}
	return int64(value), true
}
