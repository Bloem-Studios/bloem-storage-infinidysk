package infinidysk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxJSONResponseBytes = 16 << 20 // 16 MiB cap on /api/v1/files JSON responses
	maxRedirects         = 5
	apiRequestTimeout    = 30 * time.Second
	indexPageSize        = 1000
	maxIndexPages        = 200 // up to 200k files in one index refresh
)

var (
	ErrNotFound         = errors.New("infinidysk: entry not found")
	ErrPermissionDenied = errors.New("infinidysk: permission denied")
	ErrRevisionConflict = errors.New("infinidysk: file revision or size changed")
	ErrUnavailable      = errors.New("infinidysk: backend unavailable")
	errCrossOrigin      = errors.New("infinidysk: cross-origin redirect refused")
	errTooManyRedirects = errors.New("infinidysk: too many redirects")
)

// APIFileEntry mirrors Infinidysk's GET /api/v1/files entry object.
type APIFileEntry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Kind   string `json:"kind"` // "directory", "file", "symlink"
	ItemID string `json:"item_id"`
	Size   *int64 `json:"size"`
	Added  *int64 `json:"added"` // Unix milliseconds
	State  string `json:"state"`
	Target string `json:"target"`
}

type apiFilePage struct {
	Entries []APIFileEntry `json:"entries"`
	Total   int64          `json:"total"`
}

type apiSingleFile struct {
	Entry APIFileEntry `json:"entry"`
}

// Client talks to one Infinidysk server over HTTP keep-alive connections.
type Client struct {
	cfg       NormalizedConfig
	transport *http.Transport
	apiClient *http.Client
	readSem   chan struct{}

	indexMu      sync.Mutex
	indexByID    map[string]APIFileEntry
	indexExpires time.Time
	indexFlight  *indexRefresh
}

type indexRefresh struct {
	done chan struct{}
	err  error
}

// NewClient constructs a connection-pooled HTTP client for cfg.
func NewClient(cfg NormalizedConfig, customTransport *http.Transport) *Client {
	tr := customTransport
	if tr == nil {
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   128,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DisableCompression:    true,
		}
	}
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errTooManyRedirects
		}
		if !sameOrigin(req.URL, cfg.Origin) {
			return errCrossOrigin
		}
		return nil
	}
	return &Client{
		cfg:       cfg,
		transport: tr,
		apiClient: &http.Client{
			Transport:     tr,
			CheckRedirect: checkRedirect,
		},
		readSem: make(chan struct{}, cfg.MaxConcurrentReads),
	}
}

// Close releases idle HTTP connections.
func (c *Client) Close() {
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// ShardedIDPath returns Infinidysk's 5-level hex-sharded /.ids path for a UUID.
func ShardedIDPath(id string) (string, error) {
	if !isUUID(id) {
		return "", errors.New("invalid item uuid")
	}
	return fmt.Sprintf("/.ids/%c/%c/%c/%c/%c/%s", id[0], id[1], id[2], id[3], id[4], id), nil
}

// ListDir queries GET /api/v1/files for one directory page.
func (c *Client) ListDir(ctx context.Context, dirPath string, limit, offset int) ([]APIFileEntry, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()

	q := url.Values{}
	q.Set("path", dirPath)
	q.Set("sort", "name")
	q.Set("order", "asc")
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))

	var page apiFilePage
	if err := c.getJSON(ctx, "/api/v1/files?"+q.Encode(), &page); err != nil {
		return nil, 0, err
	}
	return page.Entries, page.Total, nil
}

// GetFile fetches metadata for one item UUID via GET /api/v1/files/{id}.
func (c *Client) GetFile(ctx context.Context, id string) (APIFileEntry, error) {
	if !isUUID(id) {
		return APIFileEntry{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()

	var resp apiSingleFile
	if err := c.getJSON(ctx, "/api/v1/files/"+url.PathEscape(id), &resp); err != nil {
		return APIFileEntry{}, err
	}
	if resp.Entry.ItemID == "" {
		resp.Entry.ItemID = id
	}
	return resp.Entry, nil
}

// LookupIndexed returns cached metadata for id in symlink-tree mode, refreshing
// the full flat index with singleflight coalescing when expired, and falling back
// to a single GetFile on cache miss.
func (c *Client) LookupIndexed(ctx context.Context, id string) (APIFileEntry, error) {
	if !isUUID(id) {
		return APIFileEntry{}, ErrNotFound
	}
	if entry, ok := c.lookupCache(id); ok {
		return entry, nil
	}
	if err := c.refreshIndex(ctx); err == nil {
		if entry, ok := c.lookupCache(id); ok {
			return entry, nil
		}
	}
	entry, err := c.GetFile(ctx, id)
	if err != nil {
		return APIFileEntry{}, err
	}
	c.storeOne(entry)
	return entry, nil
}

func (c *Client) lookupCache(id string) (APIFileEntry, bool) {
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if c.indexByID == nil || time.Now().After(c.indexExpires) {
		return APIFileEntry{}, false
	}
	e, ok := c.indexByID[id]
	return e, ok
}

func (c *Client) storeOne(e APIFileEntry) {
	if e.ItemID == "" {
		return
	}
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if c.indexByID == nil {
		c.indexByID = make(map[string]APIFileEntry)
		c.indexExpires = time.Now().Add(c.cfg.IndexTTL)
	}
	c.indexByID[e.ItemID] = e
}

func (c *Client) refreshIndex(ctx context.Context) error {
	c.indexMu.Lock()
	if c.indexByID != nil && time.Now().Before(c.indexExpires) {
		c.indexMu.Unlock()
		return nil
	}
	if flight := c.indexFlight; flight != nil {
		c.indexMu.Unlock()
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &indexRefresh{done: make(chan struct{})}
	c.indexFlight = flight
	c.indexMu.Unlock()

	byID, err := c.fetchFullIndex(ctx)

	c.indexMu.Lock()
	if err == nil {
		c.indexByID = byID
		c.indexExpires = time.Now().Add(c.cfg.IndexTTL)
	}
	flight.err = err
	c.indexFlight = nil
	close(flight.done)
	c.indexMu.Unlock()
	return err
}

func (c *Client) fetchFullIndex(ctx context.Context) (map[string]APIFileEntry, error) {
	out := make(map[string]APIFileEntry, 1024)
	offset := 0
	for pageNum := 0; pageNum < maxIndexPages; pageNum++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pageCtx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
		var page apiFilePage
		q := url.Values{}
		q.Set("limit", strconv.Itoa(indexPageSize))
		q.Set("offset", strconv.Itoa(offset))
		err := c.getJSON(pageCtx, "/api/v1/files?"+q.Encode(), &page)
		cancel()
		if err != nil {
			return nil, err
		}
		for _, e := range page.Entries {
			if e.ItemID != "" {
				out[e.ItemID] = e
			}
		}
		if len(page.Entries) < indexPageSize {
			break
		}
		offset += len(page.Entries)
		if page.Total > 0 && int64(offset) >= page.Total {
			break
		}
	}
	return out, nil
}

// OpenRange opens a streaming HTTP Range GET directly against Infinidysk's
// sharded /.ids/ endpoint, validating Content-Range against expectedSize.
// The caller must close the returned io.ReadCloser.
func (c *Client) OpenRange(ctx context.Context, id string, offset, length, expectedSize int64) (io.ReadCloser, error) {
	idPath, err := ShardedIDPath(id)
	if err != nil {
		return nil, ErrNotFound
	}
	if length <= 0 || offset < 0 || offset+length > expectedSize {
		return nil, ErrRevisionConflict
	}

	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+idPath, nil)
	if err != nil {
		<-c.readSem
		return nil, ErrUnavailable
	}
	req.SetBasicAuth(c.cfg.WebDAVUser, c.cfg.WebDAVPassword)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))

	resp, err := c.apiClient.Do(req)
	if err != nil {
		<-c.readSem
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, ErrUnavailable
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset || end != offset+length-1 || total != expectedSize {
			resp.Body.Close()
			<-c.readSem
			if ok && total != expectedSize {
				return nil, ErrRevisionConflict
			}
			return nil, ErrUnavailable
		}
	case http.StatusOK:
		if offset != 0 || length != expectedSize || (resp.ContentLength >= 0 && resp.ContentLength != expectedSize) {
			resp.Body.Close()
			<-c.readSem
			return nil, ErrRevisionConflict
		}
	case http.StatusRequestedRangeNotSatisfiable:
		resp.Body.Close()
		<-c.readSem
		return nil, ErrRevisionConflict
	case http.StatusNotFound:
		resp.Body.Close()
		<-c.readSem
		return nil, ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		resp.Body.Close()
		<-c.readSem
		return nil, ErrPermissionDenied
	default:
		resp.Body.Close()
		<-c.readSem
		return nil, ErrUnavailable
	}

	return &semReadCloser{
		ReadCloser: resp.Body,
		release:    func() { <-c.readSem },
	}, nil
}

type semReadCloser struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (s *semReadCloser) Close() error {
	err := s.ReadCloser.Close()
	s.once.Do(s.release)
	return err
}

func (c *Client) getJSON(ctx context.Context, relPath string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+relPath, nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("X-Api-Key", c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.apiClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrUnavailable
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes+1))
		if err != nil || len(data) > maxJSONResponseBytes {
			return ErrUnavailable
		}
		if err := json.Unmarshal(data, dest); err != nil {
			return ErrUnavailable
		}
		return nil
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrPermissionDenied
	default:
		return ErrUnavailable
	}
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimPrefix(header, "bytes ")
	rangePart, totalPart, found := strings.Cut(rest, "/")
	if !found || totalPart == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(startStr, 10, 64)
	e, err2 := strconv.ParseInt(endStr, 10, 64)
	t, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || s < 0 || e < s || t <= e {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return true
}
