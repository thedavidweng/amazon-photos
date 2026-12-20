package aphotos

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	defaultTrashFilter = "kind:(FILE* OR FOLDER*) AND status:(TRASH*)"
	defaultTrashSort   = "['modifiedDate DESC']"
)

type TrashListOptions struct {
	Limit  int
	Offset int
	Sort   string
	Filter string
}

type moveToTrashPayload struct {
	Recurse            string   `json:"recurse"`
	Op                 string   `json:"op"`
	Filters            string   `json:"filters"`
	ConflictResolution string   `json:"conflictResolution"`
	Value              []string `json:"value"`
	ResourceVersion    string   `json:"resourceVersion"`
	ContentType        string   `json:"ContentType"`
}

type restoreFromTrashPayload struct {
	Recurse            string   `json:"recurse"`
	Op                 string   `json:"op"`
	ConflictResolution string   `json:"conflictResolution"`
	Value              []string `json:"value"`
	ResourceVersion    string   `json:"resourceVersion"`
	ContentType        string   `json:"ContentType"`
}

func (c *Client) ListTrash(ctx context.Context, opts TrashListOptions) ([]Node, int, error) {
	normOffset, normLimit, err := normalizeBoundedOffsetAndLimit("/trash", opts.Offset, opts.Limit)
	if err != nil {
		return nil, 0, err
	}

	filter := strings.TrimSpace(opts.Filter)
	if filter == "" {
		filter = defaultTrashFilter
	}
	sortExpr := strings.TrimSpace(opts.Sort)
	if sortExpr == "" {
		sortExpr = defaultTrashSort
	}

	params := baseQueryParams()
	params.Set("filters", filter)
	params.Set("sort", sortExpr)
	params.Set("limit", strconv.Itoa(normLimit))
	params.Set("offset", strconv.Itoa(normOffset))

	var resp nodesListResponse
	if err := c.readNodesJSON(ctx, "/trash", params, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Data, *resp.Count, nil
}

func (c *Client) ListAllTrash(ctx context.Context) ([]Node, error) {
	page, err := paginateBounded9999(ctx, "/trash", 0, MaxPageLimit, func(ctx context.Context, offset, limit int) (*Page[Node], error) {
		items, total, pErr := c.ListTrash(ctx, TrashListOptions{
			Limit:  limit,
			Offset: offset,
		})
		if pErr != nil {
			return nil, pErr
		}
		return buildSinglePage(items, total, offset, limit, nil), nil
	})
	if page != nil {
		return page.Items, err
	}
	return nil, err
}

func (c *Client) MoveToTrash(ctx context.Context, nodeIDs []string) error {
	plan, err := planNodeIDs(nodeIDs)
	if err != nil {
		return err
	}
	cleaned := nodeIDsFromPlan(plan)

	// PATCH /trash accepts VISUAL_COLLECTION nodes with 2xx but never trashes
	// them, so kinds are validated up front and the post-state is read back.
	validation := executeIndexedNodeOps(ctx, cap(c.metaSem), plan, func(ctx context.Context, item indexedNodeID) (*Node, error) {
		node, err := c.GetNode(ctx, item.id)
		if err != nil {
			return nil, err
		}
		if node.Kind != NodeKindFile && node.Kind != NodeKindFolder {
			return nil, &UnsupportedNodeKindError{
				NodeID:    item.id,
				Kind:      node.Kind,
				Operation: "trash add",
				Message:   fmt.Sprintf("node %s has kind %q, which cannot be moved to trash; use 'aphotos albums delete' for albums", item.id, string(node.Kind)),
			}
		}
		return node, nil
	})
	if err := lowestIndexedNodeFailure(validation); err != nil {
		return err
	}

	verifyCtx, stopVerification := context.WithCancel(ctx)
	defer stopVerification()
	// Keep one metadata slot open for the next serial trash batch while verification runs.
	initialVerificationWorkers := max(cap(c.metaSem)-1, 0)
	verificationStream := newIndexedNodeOpStream(verifyCtx, initialVerificationWorkers, len(plan), func(ctx context.Context, item indexedNodeID) (*Node, error) {
		node, err := c.GetNode(ctx, item.id)
		if err != nil {
			return nil, err
		}
		if node.Status != NodeStatusTrash {
			return nil, &RemoteProtocolError{
				Endpoint: "/trash",
				Message:  fmt.Sprintf("node %s still has status %q after move to trash", item.id, string(node.Status)),
			}
		}
		return node, nil
	})

	offset := 0
	for _, batch := range chunkNodeIDs(cleaned, MaxTrashBatchSize) {
		payload := moveToTrashPayload{
			Recurse:            "true",
			Op:                 "add",
			Filters:            "",
			ConflictResolution: "RENAME",
			Value:              batch,
			ResourceVersion:    "V2",
			ContentType:        "JSON",
		}
		if err := c.doMutateJSON(ctx, http.MethodPatch, "/trash", payload, nil); err != nil {
			stopVerification()
			verificationStream.finish()
			return err
		}
		for i := offset; i < offset+len(batch); i++ {
			verificationStream.enqueue(plan[i])
		}
		offset += len(batch)
	}

	verificationStream.startWorkers(verifyCtx, cap(c.metaSem)-initialVerificationWorkers)
	return lowestIndexedNodeFailure(verificationStream.finish())
}

func (c *Client) RestoreFromTrash(ctx context.Context, nodeIDs []string) error {
	plan, err := planNodeIDs(nodeIDs)
	if err != nil {
		return err
	}
	cleaned := nodeIDsFromPlan(plan)

	for _, batch := range chunkNodeIDs(cleaned, MaxTrashBatchSize) {
		payload := restoreFromTrashPayload{
			Recurse:            "true",
			Op:                 "remove",
			ConflictResolution: "RENAME",
			Value:              batch,
			ResourceVersion:    "V2",
			ContentType:        "JSON",
		}
		if err := c.doMutateJSON(ctx, http.MethodPatch, "/trash", payload, nil); err != nil {
			return err
		}
	}
	return nil
}
