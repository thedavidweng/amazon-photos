package aphotos

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

type uploadConflictCandidateSet struct {
	eligible     int
	exact        *Node
	mismatched   *Node
	missingMD5   *Node
	firstWithMD5 *Node
}

func reduceUploadConflictCandidates(nodes []Node, name, parentID, hintNodeID, md5Hex string) uploadConflictCandidateSet {
	var reduced uploadConflictCandidateSet
	for i := range nodes {
		n := nodes[i]
		if strings.TrimSpace(n.ID) == "" || n.Status == NodeStatusTrash || n.Name != name || (n.Kind != "" && n.Kind != NodeKindFile) {
			continue
		}
		if parentID != "" && len(n.Parents) > 0 && !slices.Contains(n.Parents, parentID) {
			continue
		}
		reduced.eligible++
		remoteMD5 := ""
		if n.ContentProperties != nil {
			remoteMD5 = strings.TrimSpace(n.ContentProperties.MD5)
		}
		if remoteMD5 == "" {
			if reduced.missingMD5 == nil || (hintNodeID != "" && n.ID == hintNodeID) {
				cp := n
				reduced.missingMD5 = &cp
			}
			continue
		}
		if reduced.firstWithMD5 == nil {
			cp := n
			reduced.firstWithMD5 = &cp
		}
		if md5Hex != "" && strings.EqualFold(remoteMD5, md5Hex) {
			if reduced.exact == nil || (hintNodeID != "" && n.ID == hintNodeID) {
				cp := n
				reduced.exact = &cp
			}
			continue
		}
		if reduced.mismatched == nil || (hintNodeID != "" && n.ID == hintNodeID) {
			cp := n
			reduced.mismatched = &cp
		}
	}
	return reduced
}

func decideUploadPreflight(candidates uploadConflictCandidateSet, md5Hex string) (*Node, bool) {
	candidate := candidates.firstWithMD5
	if candidates.eligible != 1 || candidate == nil {
		return nil, false
	}
	if strings.EqualFold(strings.TrimSpace(candidate.ContentProperties.MD5), md5Hex) {
		return candidate, true
	}
	return nil, false
}

func decideUploadConflictVerification(
	candidates uploadConflictCandidateSet,
	name, md5Hex, hintNodeID string,
	conflictErr *ConflictError,
) (*Node, error) {
	if candidates.exact != nil {
		return candidates.exact, nil
	}
	if candidates.mismatched != nil {
		return nil, &ConflictError{
			StatusCode:        http.StatusConflict,
			Endpoint:          "/cdproxy/nodes",
			ConflictingNodeID: candidates.mismatched.ID,
			Message: fmt.Sprintf(
				"remote node %q (%s) exists with different MD5 (%s != %s)",
				name,
				candidates.mismatched.ID,
				candidates.mismatched.ContentProperties.MD5,
				md5Hex,
			),
		}
	}
	if candidates.missingMD5 != nil {
		return nil, &PartialResultError{
			Endpoint: "/cdproxy/nodes",
			Message:  fmt.Sprintf("remote node %q (%s) has no verifiable MD5; cannot confirm identical content", name, candidates.missingMD5.ID),
			Cause:    conflictErr,
		}
	}
	if hintNodeID != "" {
		return nil, &PartialResultError{
			Endpoint: "/cdproxy/nodes",
			Message:  fmt.Sprintf("conflicting remote node %q for %q could not be verified by MD5", hintNodeID, name),
			Cause:    conflictErr,
		}
	}
	return nil, nil
}

func (c *Client) queryUploadConflictNodes(ctx context.Context, name, parentID string) ([]Node, bool, error) {
	params := baseQueryParams()
	params.Set("limit", "200")
	params.Set("offset", "0")

	fb := NewFilter().Kind(NodeKindFile).Status(NodeStatusAvailable).NameExact(name)
	if parentID != "" {
		fb.ParentID(parentID)
	}
	filterExpr, err := fb.Build()
	if err != nil {
		return nil, false, err
	}
	params.Set("filters", filterExpr)

	var resp nodesListResponse
	if err := c.readNodesJSON(ctx, "/nodes", params, &resp); err != nil {
		return nil, false, err
	}
	return resp.Data, *resp.Count <= len(resp.Data), nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func uploadPreflightHash(ctx context.Context, req UploadRequest, seeker io.ReadSeeker, seekerStart int64) (string, error) {
	h := md5.New()
	if seeker != nil {
		if _, err := seeker.Seek(seekerStart, io.SeekStart); err != nil {
			return "", err
		}
		_, copyErr := pooledCopy(h, contextReader{ctx: ctx, r: seeker})
		_, seekErr := seeker.Seek(seekerStart, io.SeekStart)
		if copyErr != nil {
			return "", copyErr
		}
		if seekErr != nil {
			return "", seekErr
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if req.Body != nil || strings.TrimSpace(req.LocalPath) == "" {
		return "", &ConfigError{Field: "body", Message: "upload preflight requires a local path or seekable body"}
	}
	f, _, err := openLocalUploadFile(req.LocalPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if _, err := pooledCopy(h, contextReader{ctx: ctx, r: f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Client) preflightUploadConflictSkip(
	ctx context.Context,
	req UploadRequest,
	name, parentID string,
	seeker io.ReadSeeker,
	seekerStart int64,
) *TransferResult {
	if req.Body != nil {
		if seeker == nil {
			return nil
		}
	} else if strings.TrimSpace(req.LocalPath) == "" {
		return nil
	}
	nodes, complete, err := c.queryUploadConflictNodes(ctx, name, parentID)
	if err != nil || !complete {
		return nil
	}
	initial := reduceUploadConflictCandidates(nodes, name, parentID, "", "")
	if initial.eligible != 1 || initial.firstWithMD5 == nil {
		return nil
	}
	md5Hex, err := uploadPreflightHash(ctx, req, seeker, seekerStart)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	verifiedNode, skip := decideUploadPreflight(initial, md5Hex)
	if !skip {
		return nil
	}
	return &TransferResult{
		Status:           TransferSkipped,
		NodeID:           verifiedNode.ID,
		Node:             verifiedNode,
		Name:             name,
		LocalPath:        req.LocalPath,
		Bytes:            0,
		MD5:              md5Hex,
		ConflictResolved: true,
	}
}

func (c *Client) handleConflictSkip(
	ctx context.Context,
	failedRes *TransferResult,
	conflictErr *ConflictError,
	name, parentID string,
) (*TransferResult, error) {
	verifiedNode, verifyErr := c.findConflictingRemoteNode(ctx, name, parentID, failedRes.MD5, conflictErr)
	if verifyErr != nil {
		if _, ok := errors.AsType[*PartialResultError](verifyErr); ok {
			return &TransferResult{
				Status:       TransferUnconfirmed,
				Name:         name,
				LocalPath:    failedRes.LocalPath,
				Bytes:        failedRes.Bytes,
				MD5:          failedRes.MD5,
				Error:        verifyErr,
				ErrorMessage: Redact(verifyErr.Error()),
			}, verifyErr
		}
		return failedTransferResult("", name, failedRes.LocalPath, failedRes.Bytes, failedRes.MD5, verifyErr), verifyErr
	}
	if verifiedNode == nil {
		return failedRes, conflictErr
	}
	return &TransferResult{
		Status:           TransferSkipped,
		NodeID:           verifiedNode.ID,
		Node:             verifiedNode,
		Name:             name,
		LocalPath:        failedRes.LocalPath,
		Bytes:            failedRes.Bytes,
		MD5:              failedRes.MD5,
		ConflictResolved: true,
	}, nil
}

func (c *Client) findConflictingRemoteNode(
	ctx context.Context,
	name, parentID, md5Hex string,
	conflictErr *ConflictError,
) (*Node, error) {
	if strings.TrimSpace(md5Hex) == "" {
		return nil, &PartialResultError{
			Endpoint: "/cdproxy/nodes",
			Message:  fmt.Sprintf("cannot verify remote conflict for %q without local MD5", name),
			Cause:    conflictErr,
		}
	}

	nodes, _, err := c.queryUploadConflictNodes(ctx, name, parentID)
	if err != nil {
		return nil, err
	}
	hintNodeID := ""
	if conflictErr != nil {
		hintNodeID = strings.TrimSpace(conflictErr.ConflictingNodeID)
	}
	candidates := reduceUploadConflictCandidates(nodes, name, parentID, hintNodeID, md5Hex)
	return decideUploadConflictVerification(candidates, name, md5Hex, hintNodeID, conflictErr)
}

func (c *Client) handleConflictRename(
	ctx context.Context,
	req UploadRequest,
	failedRes *TransferResult,
	conflictErr *ConflictError,
	name, parentID string,
	seeker io.ReadSeeker,
	seekerStart int64,
) (*TransferResult, error) {
	if seeker == nil && strings.TrimSpace(req.LocalPath) == "" {
		return failedRes, conflictErr
	}
	renamed := disambiguateFileName(name, 1)
	res, err := c.uploadOnce(ctx, req, renamed, parentID, seeker, seekerStart, true)
	if err != nil {
		return res, err
	}
	res.ConflictResolved = true
	return res, nil
}
