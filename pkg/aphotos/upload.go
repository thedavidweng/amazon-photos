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
	"net/url"
	"path/filepath"
	"strings"
)

type UploadRequest struct {
	Name            string
	ParentNodeID    string
	AutoResolveRoot bool
	Body            io.Reader
	Size            int64
	ContentType     string
	LocalPath       string
	ConflictPolicy  ConflictPolicy
	Progress        ProgressFunc
}

type UploadOptions struct {
	Name            string
	ParentNodeID    string
	AutoResolveRoot bool
	ContentType     string
	ConflictPolicy  ConflictPolicy
	Progress        ProgressFunc
}

func (c *Client) Upload(ctx context.Context, req UploadRequest) (*TransferResult, error) {
	if err := ctx.Err(); err != nil {
		return failedTransferResult("", req.Name, req.LocalPath, 0, "", err), err
	}

	name := strings.TrimSpace(req.Name)
	if name == "" && strings.TrimSpace(req.LocalPath) != "" {
		name = filepath.Base(strings.TrimSpace(req.LocalPath))
	}
	if name == "" {
		err := &ConfigError{Field: "name", Message: "upload file name is required"}
		return failedTransferResult("", name, req.LocalPath, 0, "", err), err
	}
	if req.Body == nil && strings.TrimSpace(req.LocalPath) == "" {
		err := &ConfigError{Field: "body", Message: "upload body reader or local path is required"}
		return failedTransferResult("", name, req.LocalPath, 0, "", err), err
	}

	policy, err := normalizeConflictPolicy(req.ConflictPolicy)
	if err != nil {
		return failedTransferResult("", name, req.LocalPath, 0, "", err), err
	}

	parentID := strings.TrimSpace(req.ParentNodeID)
	if parentID == "" && req.AutoResolveRoot {
		root, rootErr := c.GetRoot(ctx)
		if rootErr != nil {
			return failedTransferResult("", name, req.LocalPath, 0, "", rootErr), rootErr
		}
		parentID = root.ID
	}

	var seeker io.ReadSeeker
	var seekerStart int64
	if rs, ok := req.Body.(io.ReadSeeker); ok {
		if pos, seekErr := rs.Seek(0, io.SeekCurrent); seekErr == nil {
			seeker = rs
			seekerStart = pos
		}
	}

	if policy == ConflictSkip {
		if preflight := c.preflightUploadConflictSkip(ctx, req, name, parentID, seeker, seekerStart); preflight != nil {
			return preflight, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return failedTransferResult("", name, req.LocalPath, 0, "", err), err
	}

	res, err := c.uploadOnce(ctx, req, name, parentID, seeker, seekerStart, false)
	if err == nil {
		return res, nil
	}

	var conflictErr *ConflictError
	if !errors.As(err, &conflictErr) {
		return res, err
	}

	switch policy {
	case ConflictFail:
		return res, err
	case ConflictSkip:
		return c.handleConflictSkip(ctx, res, conflictErr, name, parentID)
	case ConflictRename:
		return c.handleConflictRename(ctx, req, res, conflictErr, name, parentID, seeker, seekerStart)
	default:
		return res, err
	}
}

func (c *Client) uploadOnce(
	ctx context.Context,
	req UploadRequest,
	name, parentID string,
	seeker io.ReadSeeker,
	seekerStart int64,
	replay bool,
) (*TransferResult, error) {
	var bodyReader io.Reader
	var closer io.Closer
	size := req.Size

	if replay {
		switch {
		case seeker != nil:
			if _, err := seeker.Seek(seekerStart, io.SeekStart); err != nil {
				return failedTransferResult("", name, req.LocalPath, 0, "", err), err
			}
			bodyReader = seeker
		case strings.TrimSpace(req.LocalPath) != "":
			f, info, err := openLocalUploadFile(req.LocalPath)
			if err != nil {
				return failedTransferResult("", name, req.LocalPath, 0, "", err), err
			}
			bodyReader = f
			closer = f
			if size <= 0 {
				size = info.Size()
			}
		default:
			err := &ConflictError{
				StatusCode: http.StatusConflict,
				Endpoint:   "/cdproxy/nodes",
				Message:    "cannot rename on conflict: upload body is not replayable",
			}
			return failedTransferResult("", name, req.LocalPath, 0, "", err), err
		}
	} else {
		if req.Body != nil {
			bodyReader = req.Body
		} else {
			f, info, err := openLocalUploadFile(req.LocalPath)
			if err != nil {
				return failedTransferResult("", name, req.LocalPath, 0, "", err), err
			}
			bodyReader = f
			closer = f
			if size <= 0 {
				size = info.Size()
			}
		}
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	release, err := c.acquireSem(ctx, c.uploadSem)
	if err != nil {
		return failedTransferResult("", name, req.LocalPath, 0, "", err), err
	}
	defer release()

	u, err := url.Parse(c.regionCfg.UploadURL)
	if err != nil {
		cfgErr := &ConfigError{Field: "upload_url", Message: "invalid upload URL", Cause: err}
		return failedTransferResult("", name, req.LocalPath, 0, "", cfgErr), cfgErr
	}
	q := u.Query()
	q.Set("name", name)
	q.Set("kind", string(NodeKindFile))
	if parentID != "" {
		q.Set("parentNodeId", parentID)
	}
	u.RawQuery = q.Encode()

	stream := &hashingProgressReader{
		r:          bodyReader,
		hasher:     md5.New(),
		progress:   req.Progress,
		sourcePath: req.LocalPath,
		name:       name,
		totalBytes: size,
	}

	if size == 0 && req.Progress != nil {
		req.Progress(TransferProgress{
			SourcePath:       req.LocalPath,
			Name:             name,
			BytesTransferred: 0,
			TotalBytes:       0,
		})
	}

	reqBody := struct{ io.Reader }{stream}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), reqBody)
	if err != nil {
		cfgErr := &ConfigError{Field: "upload_url", Message: "failed to construct upload request", Cause: err}
		return failedTransferResult("", name, req.LocalPath, 0, "", cfgErr), cfgErr
	}
	c.setCommonHeaders(httpReq)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", detectUploadContentType(req.ContentType, name))
	if size > 0 {
		httpReq.ContentLength = size
	}

	resp, err := c.httpClient.Do(httpReq)
	if err == nil && resp != nil && resp.StatusCode >= 400 && (stream.readBytes < size || (size == 0 && stream.readBytes == 0)) {
		_, _ = io.Copy(io.Discard, stream)
	}
	computedMD5 := hex.EncodeToString(stream.hasher.Sum(nil))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return failedTransferResult("", name, req.LocalPath, stream.readBytes, computedMD5, ctxErr), ctxErr
		}
		netErr := &TransientNetworkError{
			Endpoint: "/cdproxy/nodes",
			Message:  Redact(err.Error()),
			Cause:    err,
		}
		return failedTransferResult("", name, req.LocalPath, stream.readBytes, computedMD5, netErr), netErr
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return failedTransferResult("", name, req.LocalPath, stream.readBytes, computedMD5, ctxErr), ctxErr
		}
		netErr := &TransientNetworkError{
			StatusCode: resp.StatusCode,
			Endpoint:   "/cdproxy/nodes",
			RequestID:  extractRequestID(resp.Header),
			RetryAfter: parseRetryAfter(resp.Header),
			Message:    Redact(readErr.Error()),
			Cause:      readErr,
		}
		return failedTransferResult("", name, req.LocalPath, stream.readBytes, computedMD5, netErr), netErr
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		httpErr := classifyHTTPError("/cdproxy/nodes", resp, respBody, parseRetryAfter(resp.Header))
		return failedTransferResult("", name, req.LocalPath, stream.readBytes, computedMD5, httpErr), httpErr
	}

	var node Node
	if len(bytes.TrimSpace(respBody)) > 0 {
		if err := json.Unmarshal(respBody, &node); err != nil {
			unconfErr := &PartialResultError{
				Endpoint: "/cdproxy/nodes",
				Message:  "upload returned HTTP success but response JSON could not be verified",
				Cause:    err,
			}
			return &TransferResult{
				Status:       TransferUnconfirmed,
				Name:         name,
				LocalPath:    req.LocalPath,
				Bytes:        stream.readBytes,
				MD5:          computedMD5,
				Error:        unconfErr,
				ErrorMessage: unconfErr.Error(),
			}, unconfErr
		}
	}

	if strings.TrimSpace(node.ID) == "" {
		unconfErr := &PartialResultError{
			Endpoint: "/cdproxy/nodes",
			Message:  fmt.Sprintf("upload HTTP %d returned without verifiable node ID", resp.StatusCode),
		}
		return &TransferResult{
			Status:       TransferUnconfirmed,
			Name:         name,
			LocalPath:    req.LocalPath,
			Bytes:        stream.readBytes,
			MD5:          computedMD5,
			Error:        unconfErr,
			ErrorMessage: unconfErr.Error(),
		}, unconfErr
	}

	return &TransferResult{
		Status:    TransferConfirmed,
		NodeID:    node.ID,
		Node:      &node,
		Name:      name,
		LocalPath: req.LocalPath,
		Bytes:     stream.readBytes,
		MD5:       computedMD5,
	}, nil
}
