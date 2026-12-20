package aphotos

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

type nodeSettingsPatchPayload struct {
	Settings        map[string]bool `json:"settings"`
	ResourceVersion string          `json:"resourceVersion"`
	ContentType     string          `json:"ContentType"`
}

func (c *Client) SetFavorite(ctx context.Context, nodeIDs []string, favorite bool) ([]Node, error) {
	return c.patchNodesSettings(ctx, nodeIDs, map[string]bool{"favorite": favorite}, &NodeSettings{Favorite: favorite})
}

func (c *Client) SetHidden(ctx context.Context, nodeIDs []string, hidden bool) ([]Node, error) {
	return c.patchNodesSettings(ctx, nodeIDs, map[string]bool{"hidden": hidden}, &NodeSettings{Hidden: hidden})
}

func (c *Client) patchNodesSettings(ctx context.Context, nodeIDs []string, settingsMap map[string]bool, fallback *NodeSettings) ([]Node, error) {
	plan, err := planNodeIDs(nodeIDs)
	if err != nil {
		return nil, err
	}

	payload := nodeSettingsPatchPayload{
		Settings:        settingsMap,
		ResourceVersion: "V2",
		ContentType:     "JSON",
	}

	results := executeIndexedNodeOps(ctx, cap(c.metaSem), plan, func(ctx context.Context, item indexedNodeID) (Node, error) {
		path := fmt.Sprintf("/nodes/%s", url.PathEscape(item.id))
		var node Node
		if err := c.doMutateJSON(ctx, http.MethodPatch, path, payload, &node); err != nil {
			return Node{}, err
		}
		if node.ID == "" {
			node.ID = item.id
		}
		if node.Settings == nil && fallback != nil {
			cp := *fallback
			node.Settings = &cp
		}
		return node, nil
	})

	updated := make([]Node, 0, len(results))
	for _, result := range results {
		if result.err == nil {
			updated = append(updated, result.value)
		}
	}
	if err := lowestIndexedNodeFailure(results); err != nil {
		if len(updated) > 0 {
			return updated, &PartialResultError{
				Endpoint: "/nodes",
				Message:  fmt.Sprintf("updated settings for %d of %d nodes", len(updated), len(results)),
				Cause:    err,
			}
		}
		return nil, err
	}
	return updated, nil
}
