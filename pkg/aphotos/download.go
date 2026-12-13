package aphotos

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type DownloadRequest struct {
	NodeID         string
	OwnerID        string
	DestDir        string
	FileName       string
	ExpectedSize   int64
	ExpectedMD5    string
	ConflictPolicy ConflictPolicy
	Progress       ProgressFunc
}

func (c *Client) Download(ctx context.Context, req DownloadRequest) (*TransferResult, error) {
	if err := ctx.Err(); err != nil {
		return failedTransferResult(req.NodeID, req.FileName, "", 0, "", err), err
	}

	nodeID := strings.TrimSpace(req.NodeID)
	if nodeID == "" {
		err := &ConfigError{Field: "node_id", Message: "download node ID is required"}
		return failedTransferResult("", req.FileName, "", 0, "", err), err
	}
	destDir := strings.TrimSpace(req.DestDir)
	if destDir == "" {
		err := &ConfigError{Field: "dest_dir", Message: "download destination directory is required"}
		return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
	}
	policy, err := normalizeConflictPolicy(req.ConflictPolicy)
	if err != nil {
		return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
	}
	req.ConflictPolicy = policy

	cleanDestDir := filepath.Clean(destDir)
	if err := os.MkdirAll(cleanDestDir, 0o755); err != nil {
		return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
	}

	if explicitName := sanitizeSingleFileName(req.FileName); explicitName != "" && policy != ConflictRename {
		explicitPath, pathErr := joinWithinDir(cleanDestDir, explicitName)
		if pathErr != nil {
			return failedTransferResult(nodeID, explicitName, "", 0, "", pathErr), pathErr
		}
		if info, statErr := os.Stat(explicitPath); statErr == nil {
			return resolveExistingDownloadFile(nodeID, explicitName, explicitPath, info.Size(), policy)
		}
	}
	ownerID := strings.TrimSpace(req.OwnerID)
	if ownerID == "" {
		root, err := c.GetRoot(ctx)
		if err != nil {
			return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
		}
		ownerID = strings.TrimSpace(root.OwnerID)
		if ownerID == "" {
			err := &RemoteProtocolError{
				Endpoint: "/nodes",
				Message:  "root node response missing ownerId required for download",
			}
			return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
		}
	}

	endpointPath := fmt.Sprintf("/nodes/%s/contentRedirection", url.PathEscape(nodeID))
	q := make(url.Values, 2)
	q.Set("querySuffix", "?download=true")
	q.Set("ownerId", ownerID)
	fullURL := c.regionCfg.DriveURL + endpointPath + "?" + q.Encode()

	dlClient := c.downloadHTTPClient()

	var lastResult *TransferResult
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return failedTransferResult(nodeID, req.FileName, "", 0, "", err), err
		}

		res, retryable, err := c.downloadAttempt(ctx, dlClient, endpointPath, fullURL, cleanDestDir, nodeID, req)
		if err == nil {
			return res, nil
		}
		lastResult = res
		lastErr = err
		if !retryable || attempt >= c.maxRetries {
			return lastResult, lastErr
		}
		var retryAfter time.Duration
		if rlErr, ok := errors.AsType[*RateLimitError](err); ok {
			retryAfter = rlErr.RetryAfter
		}
		if wErr := c.waitRetry(ctx, attempt, retryAfter); wErr != nil {
			return failedTransferResult(nodeID, req.FileName, "", 0, "", wErr), wErr
		}
	}

	return lastResult, lastErr
}

func (c *Client) downloadHTTPClient() *http.Client {
	cloned := *c.httpClient
	cloned.Timeout = 0
	origCheck := c.httpClient.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Cookie")
			req.Header.Del("x-amzn-sessionid")
			req.Header.Del("Authorization")
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	return &cloned
}

func (c *Client) downloadAttempt(
	ctx context.Context,
	dlClient *http.Client,
	endpointPath, fullURL, cleanDestDir, nodeID string,
	req DownloadRequest,
) (*TransferResult, bool, error) {
	release, err := c.acquireSem(ctx, c.metaSem)
	if err != nil {
		return failedTransferResult(nodeID, req.FileName, "", 0, "", err), false, err
	}
	defer release()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, http.NoBody)
	if err != nil {
		cfgErr := &ConfigError{Field: "endpoint", Message: "failed to construct download request", Cause: err}
		return failedTransferResult(nodeID, req.FileName, "", 0, "", cfgErr), false, cfgErr
	}
	c.setCommonHeaders(httpReq)

	resp, err := dlClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return failedTransferResult(nodeID, req.FileName, "", 0, "", ctxErr), false, ctxErr
		}
		netErr := &TransientNetworkError{
			Endpoint: endpointPath,
			Message:  Redact(err.Error()),
			Cause:    err,
		}
		return failedTransferResult(nodeID, req.FileName, "", 0, "", netErr), true, netErr
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		retryAfter := parseRetryAfter(resp.Header)
		httpErr := classifyHTTPError(endpointPath, resp, errBody, retryAfter)
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return failedTransferResult(nodeID, req.FileName, "", 0, "", httpErr), retryable, httpErr
	}
	if resp.StatusCode != http.StatusOK {
		protoErr := &RemoteProtocolError{
			StatusCode: resp.StatusCode,
			Endpoint:   endpointPath,
			RequestID:  extractRequestID(resp.Header),
			Message:    fmt.Sprintf("unexpected HTTP status %d on download", resp.StatusCode),
		}
		return failedTransferResult(nodeID, req.FileName, "", 0, "", protoErr), false, protoErr
	}

	safeName := resolveDownloadFileName(req.FileName, resp.Header.Get("Content-Disposition"), nodeID)
	finalPath, err := joinWithinDir(cleanDestDir, safeName)
	if err != nil {
		return failedTransferResult(nodeID, safeName, "", 0, "", err), false, err
	}
	if req.ConflictPolicy != ConflictRename {
		if info, statErr := os.Stat(finalPath); statErr == nil {
			res, existErr := resolveExistingDownloadFile(nodeID, safeName, finalPath, info.Size(), req.ConflictPolicy)
			return res, false, existErr
		}
	}
	totalBytes := req.ExpectedSize
	var contentLen int64 = -1
	if clStr := strings.TrimSpace(resp.Header.Get("Content-Length")); clStr != "" {
		if parsedCL, parseErr := strconv.ParseInt(clStr, 10, 64); parseErr == nil && parsedCL >= 0 {
			contentLen = parsedCL
			if totalBytes <= 0 {
				totalBytes = parsedCL
			}
		}
	}

	tmpFile, err := os.CreateTemp(cleanDestDir, ".aphotos-dl-*.part")
	if err != nil {
		return failedTransferResult(nodeID, safeName, "", 0, "", err), false, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := md5.New()
	stream := &hashingProgressReader{
		r:          resp.Body,
		hasher:     hasher,
		progress:   req.Progress,
		sourcePath: finalPath,
		name:       safeName,
		totalBytes: totalBytes,
	}

	if totalBytes == 0 && req.Progress != nil {
		req.Progress(TransferProgress{
			SourcePath:       finalPath,
			Name:             safeName,
			BytesTransferred: 0,
			TotalBytes:       0,
		})
	}

	written, copyErr := pooledCopy(tmpFile, stream)
	computedMD5 := hex.EncodeToString(hasher.Sum(nil))
	if copyErr != nil {
		cleanupTmp()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return failedTransferResult(nodeID, safeName, "", written, computedMD5, ctxErr), false, ctxErr
		}
		netErr := &TransientNetworkError{
			StatusCode: resp.StatusCode,
			Endpoint:   endpointPath,
			RequestID:  extractRequestID(resp.Header),
			Message:    Redact(copyErr.Error()),
			Cause:      copyErr,
		}
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, netErr), true, netErr
	}

	if err := ctx.Err(); err != nil {
		cleanupTmp()
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, err), false, err
	}

	if contentLen >= 0 && written != contentLen {
		cleanupTmp()
		truncErr := &TransientNetworkError{
			StatusCode: resp.StatusCode,
			Endpoint:   endpointPath,
			RequestID:  extractRequestID(resp.Header),
			Message:    fmt.Sprintf("truncated download body: got %d bytes, Content-Length was %d", written, contentLen),
		}
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, truncErr), true, truncErr
	}

	if req.ExpectedSize > 0 && written != req.ExpectedSize {
		cleanupTmp()
		sizeErr := &RemoteProtocolError{
			StatusCode: resp.StatusCode,
			Endpoint:   endpointPath,
			RequestID:  extractRequestID(resp.Header),
			Message:    fmt.Sprintf("downloaded size mismatch: got %d bytes, expected %d", written, req.ExpectedSize),
		}
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, sizeErr), false, sizeErr
	}

	md5Verified := false
	if expectedMD5 := strings.TrimSpace(req.ExpectedMD5); expectedMD5 != "" {
		if !strings.EqualFold(computedMD5, expectedMD5) {
			cleanupTmp()
			md5Err := &RemoteProtocolError{
				StatusCode: resp.StatusCode,
				Endpoint:   endpointPath,
				RequestID:  extractRequestID(resp.Header),
				Message:    fmt.Sprintf("downloaded MD5 mismatch: got %s, expected %s", computedMD5, expectedMD5),
			}
			return failedTransferResult(nodeID, safeName, "", written, computedMD5, md5Err), false, md5Err
		}
		md5Verified = true
	}

	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, err), false, err
	}

	resolvedName, resolvedPath, skipped, err := finalizeDownloadTempFile(tmpPath, cleanDestDir, safeName, req.ConflictPolicy)
	if err != nil {
		_ = os.Remove(tmpPath)
		return failedTransferResult(nodeID, safeName, "", written, computedMD5, err), false, err
	}
	if skipped {
		return &TransferResult{
			Status:           TransferSkipped,
			NodeID:           nodeID,
			Name:             resolvedName,
			LocalPath:        resolvedPath,
			Bytes:            written,
			MD5:              computedMD5,
			MD5Verified:      md5Verified,
			ConflictResolved: true,
		}, false, nil
	}

	var warning string
	if !md5Verified {
		warning = fmt.Sprintf("node %s downloaded without remote MD5 verification (expected MD5 was not available)", nodeID)
	}
	return &TransferResult{
		Status:           TransferConfirmed,
		NodeID:           nodeID,
		Name:             resolvedName,
		LocalPath:        resolvedPath,
		Bytes:            written,
		MD5:              computedMD5,
		MD5Verified:      md5Verified,
		ConflictResolved: resolvedName != safeName,
		Warning:          warning,
	}, false, nil
}

func resolveExistingDownloadFile(nodeID, name, path string, size int64, policy ConflictPolicy) (*TransferResult, error) {
	if policy == ConflictSkip {
		return &TransferResult{
			Status:           TransferSkipped,
			NodeID:           nodeID,
			Name:             name,
			LocalPath:        path,
			Bytes:            size,
			ConflictResolved: true,
		}, nil
	}
	conflictErr := &ConflictError{
		Endpoint:          "/nodes/contentRedirection",
		ConflictingNodeID: nodeID,
		Message:           fmt.Sprintf("local file %q already exists at %s", name, path),
	}
	res := failedTransferResult(nodeID, name, "", 0, "", conflictErr)
	res.LocalPath = path
	return res, conflictErr
}
