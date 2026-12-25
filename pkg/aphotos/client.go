package aphotos

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMetadataConcurrency = 4
	DefaultUploadConcurrency   = 2
	DefaultMaxRetries          = 3
	DefaultBaseBackoff         = 100 * time.Millisecond
	DefaultMaxBackoff          = 5 * time.Second
	DefaultMaxRetryAfter       = 60 * time.Second
	defaultUserAgent           = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

type Options struct {
	Region                 Region
	Cookies                map[string]string
	HTTPClient             *http.Client
	Transport              http.RoundTripper
	DriveURL               string
	UploadURL              string
	ThumbnailURL           string
	UserAgent              string
	MaxMetadataConcurrency int
	MaxUploadConcurrency   int
	MaxRetries             int
	DisableRetries         bool
	BaseBackoff            time.Duration
	MaxBackoff             time.Duration
	MaxRetryAfter          time.Duration
}

type Client struct {
	httpClient    *http.Client
	regionCfg     RegionConfig
	cookies       map[string]string
	cookieHeader  string
	sessionID     string
	userAgent     string
	metaSem       chan struct{}
	uploadSem     chan struct{}
	maxRetries    int
	baseBackoff   time.Duration
	maxBackoff    time.Duration
	maxRetryAfter time.Duration
	closeOnce     sync.Once
	closed        chan struct{}
	rootFlightMu  sync.Mutex
	rootFlight    *rootNodeFlight
}

type rootNodeFlight struct {
	done       chan struct{}
	root       *Node
	err        error
	cancel     context.CancelFunc
	waiters    int
	leaderGone bool
}

func NewClient(opts Options) (*Client, error) {
	normCookies, err := normalizeAndValidateCookies(opts.Cookies)
	if err != nil {
		return nil, err
	}

	region := opts.Region
	if strings.TrimSpace(string(region)) == "" {
		inferred, inferErr := InferRegionFromCookies(normCookies)
		if inferErr != nil {
			return nil, inferErr
		}
		region = inferred
	}

	regionCfg, err := ResolveRegion(region)
	if err != nil {
		return nil, err
	}

	for _, reqCookie := range regionCfg.RequiredCookies {
		if strings.TrimSpace(normCookies[reqCookie]) == "" {
			return nil, &ConfigError{
				Field:   "cookies",
				Message: fmt.Sprintf("missing required cookie %q for region %q", reqCookie, regionCfg.Region),
			}
		}
	}

	if opts.DriveURL != "" {
		u, uErr := validateOverrideURL("drive_url", opts.DriveURL)
		if uErr != nil {
			return nil, uErr
		}
		regionCfg.DriveURL = u
	}
	if opts.UploadURL != "" {
		u, uErr := validateOverrideURL("upload_url", opts.UploadURL)
		if uErr != nil {
			return nil, uErr
		}
		regionCfg.UploadURL = u
	}
	if opts.ThumbnailURL != "" {
		u, uErr := validateOverrideURL("thumbnail_url", opts.ThumbnailURL)
		if uErr != nil {
			return nil, uErr
		}
		regionCfg.ThumbnailURL = u
	}

	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	} else {
		cloned := *hc
		hc = &cloned
	}
	if opts.Transport != nil {
		hc.Transport = opts.Transport
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = defaultUserAgent
	}

	metaConc := opts.MaxMetadataConcurrency
	if metaConc <= 0 {
		metaConc = DefaultMetadataConcurrency
	}
	uploadConc := opts.MaxUploadConcurrency
	if uploadConc <= 0 {
		uploadConc = DefaultUploadConcurrency
	}

	maxRetries := opts.MaxRetries
	if opts.DisableRetries || maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	}

	baseBackoff := opts.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = DefaultBaseBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	maxRetryAfter := opts.MaxRetryAfter
	if maxRetryAfter <= 0 {
		maxRetryAfter = DefaultMaxRetryAfter
	}

	return &Client{
		httpClient:    hc,
		regionCfg:     regionCfg,
		cookies:       normCookies,
		cookieHeader:  formatCookieHeader(normCookies, regionCfg.RequiredCookies),
		sessionID:     normCookies["session-id"],
		userAgent:     ua,
		metaSem:       make(chan struct{}, metaConc),
		uploadSem:     make(chan struct{}, uploadConc),
		maxRetries:    maxRetries,
		baseBackoff:   baseBackoff,
		maxBackoff:    maxBackoff,
		maxRetryAfter: maxRetryAfter,
		closed:        make(chan struct{}),
	}, nil
}

func (c *Client) RegionConfig() RegionConfig {
	rc := c.regionCfg
	rc.RequiredCookies = append([]string(nil), c.regionCfg.RequiredCookies...)
	return rc
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		close(c.closed)
		if c.httpClient != nil {
			c.httpClient.CloseIdleConnections()
		}
	})
	return nil
}

func normalizeAndValidateCookies(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, &ConfigError{
			Field:   "cookies",
			Message: "authentication cookies are required",
		}
	}
	norm := make(map[string]string, len(raw))
	for k, v := range raw {
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		ck := CanonicalCookieKey(k)
		if existing, exists := norm[ck]; exists && existing != val {
			return nil, &ConfigError{
				Field:   "cookies",
				Message: fmt.Sprintf("conflicting values for cookie alias %q", ck),
			}
		}
		norm[ck] = val
	}
	if strings.TrimSpace(norm["session-id"]) == "" {
		return nil, &ConfigError{
			Field:   "cookies",
			Message: "missing required cookie \"session-id\"",
		}
	}
	return norm, nil
}

func formatCookieHeader(cookies map[string]string, requiredOrder []string) string {
	seen := make(map[string]bool, len(cookies))
	parts := make([]string, 0, len(cookies))
	for _, k := range requiredOrder {
		if v, ok := cookies[k]; ok && v != "" {
			parts = append(parts, k+"="+v)
			seen[k] = true
		}
	}
	extra := make([]string, 0, len(cookies))
	for k, v := range cookies {
		if !seen[k] && v != "" {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		parts = append(parts, k+"="+cookies[k])
	}
	return strings.Join(parts, "; ")
}
