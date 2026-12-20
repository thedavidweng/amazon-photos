package aphotos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
)

func (c *Client) acquireSem(ctx context.Context, sem chan struct{}) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errors.New("aphotos: client is closed")
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	}
}

func (c *Client) doReadJSON(ctx context.Context, path string, query url.Values, out any) error {
	normPath := ensureLeadingSlash(path)
	fullURL := c.regionCfg.DriveURL + normPath
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		release, err := c.acquireSem(ctx, c.metaSem)
		if err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, http.NoBody)
		if err != nil {
			release()
			return &ConfigError{
				Field:   "endpoint",
				Message: "failed to construct HTTP request",
				Cause:   err,
			}
		}
		c.setCommonHeaders(req)
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			release()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			lastErr = &TransientNetworkError{
				Endpoint: normPath,
				Message:  Redact(err.Error()),
				Cause:    err,
			}
			if decideReadRetry(true, 0, attempt, c.maxRetries).retryable {
				if wErr := c.waitRetry(ctx, attempt, 0); wErr != nil {
					return wErr
				}
				continue
			}
			return lastErr
		}

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		release()

		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			lastErr = &TransientNetworkError{
				StatusCode: resp.StatusCode,
				Endpoint:   normPath,
				RequestID:  extractRequestID(resp.Header),
				RetryAfter: parseRetryAfter(resp.Header),
				Message:    Redact(readErr.Error()),
				Cause:      readErr,
			}
			if decideReadRetry(true, 0, attempt, c.maxRetries).retryable {
				if wErr := c.waitRetry(ctx, attempt, 0); wErr != nil {
					return wErr
				}
				continue
			}
			return lastErr
		}

		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			retryAfter := parseRetryAfter(resp.Header)
			httpErr := classifyHTTPError(normPath, resp, body, retryAfter)
			if decideReadRetry(false, resp.StatusCode, attempt, c.maxRetries).retryable {
				lastErr = httpErr
				if wErr := c.waitRetry(ctx, attempt, retryAfter); wErr != nil {
					return wErr
				}
				continue
			}
			return httpErr
		}

		if out != nil && resp.StatusCode != http.StatusNoContent {
			var err error
			if nodesResp, ok := out.(*nodesListResponse); ok {
				err = decodeNodesListResponse(body, nodesResp)
			} else {
				err = json.Unmarshal(body, out)
			}
			if err != nil {
				return &RemoteProtocolError{
					StatusCode: resp.StatusCode,
					Endpoint:   normPath,
					RequestID:  extractRequestID(resp.Header),
					Message:    "invalid JSON in response",
					Cause:      err,
				}
			}
		}
		return nil
	}

	return lastErr
}

func (c *Client) doMutateJSON(ctx context.Context, method, path string, payload, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normPath := ensureLeadingSlash(path)
	fullURL := c.regionCfg.DriveURL + normPath

	var bodyReader io.Reader = http.NoBody
	var contentLen int64
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return &ConfigError{
				Field:   "payload",
				Message: "failed to marshal JSON request body",
				Cause:   err,
			}
		}
		bodyReader = bytes.NewReader(encoded)
		contentLen = int64(len(encoded))
	}

	release, err := c.acquireSem(ctx, c.metaSem)
	if err != nil {
		return err
	}
	defer release()

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return &ConfigError{
			Field:   "endpoint",
			Message: "failed to construct HTTP request",
			Cause:   err,
		}
	}
	c.setCommonHeaders(req)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = contentLen
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &TransientNetworkError{
			Endpoint: normPath,
			Message:  Redact(err.Error()),
			Cause:    err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &TransientNetworkError{
			StatusCode: resp.StatusCode,
			Endpoint:   normPath,
			RequestID:  extractRequestID(resp.Header),
			RetryAfter: parseRetryAfter(resp.Header),
			Message:    Redact(readErr.Error()),
			Cause:      readErr,
		}
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return classifyHTTPError(normPath, resp, body, parseRetryAfter(resp.Header))
	}

	if out != nil && resp.StatusCode != http.StatusNoContent && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return &RemoteProtocolError{
				StatusCode: resp.StatusCode,
				Endpoint:   normPath,
				RequestID:  extractRequestID(resp.Header),
				Message:    "invalid JSON in response",
				Cause:      err,
			}
		}
	}
	return nil
}

func (c *Client) setCommonHeaders(req *http.Request) {
	req.Header.Set("x-amzn-sessionid", c.sessionID)
	req.Header.Set("Cookie", c.cookieHeader)
	req.Header.Set("User-Agent", c.userAgent)
}

func ensureLeadingSlash(p string) string {
	if p == "" || p[0] != '/' {
		return "/" + p
	}
	return p
}
