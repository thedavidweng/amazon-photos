package aphotos

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type retryDecision struct {
	retryable bool
}

func decideReadRetry(transportFailure bool, statusCode, attempt, maxRetries int) retryDecision {
	if attempt >= maxRetries {
		return retryDecision{}
	}
	if transportFailure || statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError {
		return retryDecision{retryable: true}
	}
	return retryDecision{}
}

func (c *Client) waitRetry(ctx context.Context, attempt int, retryAfter time.Duration) error {
	wait := c.computeBackoff(attempt)
	if retryAfter > 0 {
		capped := min(retryAfter, c.maxRetryAfter)
		if capped > wait {
			wait = capped
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return errors.New("aphotos: client is closed")
	case <-timer.C:
		return nil
	}
}

func (c *Client) computeBackoff(attempt int) time.Duration {
	shift := min(max(attempt, 0), 10)
	delay := min(c.baseBackoff*(1<<uint(shift)), c.maxBackoff)
	if delay <= 1 {
		return delay
	}
	half := int64(delay) / 2
	jitter := rand.Int64N(half + 1)
	return time.Duration(half + jitter)
}

func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	val := strings.TrimSpace(h.Get("Retry-After"))
	if val == "" {
		for k, vals := range h {
			if strings.EqualFold(k, "retry-after") && len(vals) > 0 {
				val = strings.TrimSpace(vals[0])
				break
			}
		}
	}
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
