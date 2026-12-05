package infinidysk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	maxIndexPages        = 2000 // up to 2M files in one index refresh
	maxMissingCacheSize  = 10000
	defaultIdleConns     = 128
	transportReadBuf     = 256 << 10
	transportWriteBuf    = 64 << 10
	maxRangeAttempts     = 2
	rangeRetryDelay      = 150 * time.Millisecond
	coalesceMinRead      = 512 << 10
	coalesceWindow       = 16 << 20
	maxSkipGap           = 64 << 10
	idleStreamTTL        = 5 * time.Second
	idleReapInterval     = 2 * time.Second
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
	cfg             NormalizedConfig
	baseURL         *url.URL
	basicAuthHeader string
	transport       *http.Transport
	apiClient       *http.Client
	readSem         chan struct{}

	indexMu      sync.Mutex
	indexByID    map[string]APIFileEntry
	missingByID  map[string]struct{}
	indexExpires time.Time
	indexFlight  *indexRefresh

	streamMu       sync.Mutex
	idleStreams    []*idleStream
	maxIdleStreams int
	lastSeqEnd     map[string]int64 // itemID -> end offset of last completed Read (adaptive sequential detection)

	closeCtx    context.Context
	closeCancel context.CancelFunc
	bgWG        sync.WaitGroup
}

type idleStream struct {
	itemID       string
	expectedSize int64
	nextOffset   int64
	remaining    int64
	body         io.ReadCloser
	cancel       context.CancelFunc
	expires      time.Time
}

type indexRefresh struct {
	done chan struct{}
	err  error
}

// NewClient constructs a connection-pooled HTTP client for cfg.
func NewClient(cfg NormalizedConfig, customTransport *http.Transport) *Client {
	tr := customTransport
	if tr == nil {
		idleConns := max(defaultIdleConns, cfg.MaxConcurrentReads)
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          idleConns,
			MaxIdleConnsPerHost:   idleConns,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ReadBufferSize:        transportReadBuf,
			WriteBufferSize:       transportWriteBuf,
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
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.WebDAVUser+":"+cfg.WebDAVPassword))
	parsedBase, _ := url.Parse(cfg.BaseURL)
	closeCtx, closeCancel := context.WithCancel(context.Background())
	maxIdle := min(max(32, cfg.MaxConcurrentReads), 128)
	c := &Client{
		cfg:             cfg,
		baseURL:         parsedBase,
		basicAuthHeader: authHeader,
		transport:       tr,
		apiClient: &http.Client{
			Transport:     tr,
			CheckRedirect: checkRedirect,
		},
		readSem:        make(chan struct{}, cfg.MaxConcurrentReads),
		maxIdleStreams: maxIdle,
		lastSeqEnd:     make(map[string]int64, 64),
		closeCtx:       closeCtx,
		closeCancel:    closeCancel,
	}
	c.bgWG.Add(1)
	go c.reapIdleStreams()
	return c
}

// Close releases idle HTTP connections, parked sequential streams, and background goroutines.
func (c *Client) Close() {
	if c.closeCancel != nil {
		c.closeCancel()
	}
	c.bgWG.Wait()
	c.closeAllIdleStreams()
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

func (c *Client) reapIdleStreams() {
	defer c.bgWG.Done()
	t := time.NewTicker(idleReapInterval)
	defer t.Stop()
	for {
		select {
		case <-c.closeCtx.Done():
			return
		case now := <-t.C:
			c.pruneExpiredStreams(now)
		}
	}
}

func (c *Client) pruneExpiredStreams(now time.Time) {
	var expired []*idleStream
	c.streamMu.Lock()
	if len(c.idleStreams) > 0 {
		kept := c.idleStreams[:0]
		for _, s := range c.idleStreams {
			if now.After(s.expires) {
				expired = append(expired, s)
			} else {
				kept = append(kept, s)
			}
		}
		c.idleStreams = kept
	}
	c.streamMu.Unlock()
	for _, s := range expired {
		s.cancel()
		_ = s.body.Close()
	}
}

func (c *Client) closeAllIdleStreams() {
	c.streamMu.Lock()
	all := c.idleStreams
	c.idleStreams = nil
	c.streamMu.Unlock()
	for _, s := range all {
		s.cancel()
		_ = s.body.Close()
	}
}

func (c *Client) cloneURL(relPath string) *url.URL {
	if c.baseURL == nil {
		u, _ := url.Parse(c.cfg.BaseURL + relPath)
		return u
	}
	u := *c.baseURL
	u.Path = c.baseURL.Path + relPath
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return &u
}

// ShardedIDPath returns Infinidysk's 5-level hex-sharded /.ids path for a UUID.
func ShardedIDPath(id string) (string, error) {
	if !isUUID(id) {
		return "", errors.New("invalid item uuid")
	}
	// "/.ids/" (6) + "x/x/x/x/x/" (10) + uuid (36) = 52 bytes
	var buf [52]byte
	copy(buf[:6], "/.ids/")
	buf[6], buf[7] = id[0], '/'
	buf[8], buf[9] = id[1], '/'
	buf[10], buf[11] = id[2], '/'
	buf[12], buf[13] = id[3], '/'
	buf[14], buf[15] = id[4], '/'
	copy(buf[16:], id)
	return string(buf[:]), nil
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
// the full flat index with singleflight coalescing when expired (serving stale
// entries immediately while refreshing in the background once warm), and falling
// back to a single GetFile on cache miss (negatively caching confirmed 404s until
// the next index TTL refresh so broken symlinks do not hammer the API).
func (c *Client) LookupIndexed(ctx context.Context, id string) (APIFileEntry, error) {
	if !isUUID(id) {
		return APIFileEntry{}, ErrNotFound
	}
	if entry, found, missing, stale := c.lookupCache(id); found || missing {
		if stale {
			c.triggerBackgroundRefresh()
		}
		if found {
			return entry, nil
		}
		return APIFileEntry{}, ErrNotFound
	}
	if err := c.refreshIndex(ctx); err == nil {
		if entry, found, missing, _ := c.lookupCache(id); found {
			return entry, nil
		} else if missing {
			return APIFileEntry{}, ErrNotFound
		}
	}
	entry, err := c.GetFile(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.storeMissing(id)
		}
		return APIFileEntry{}, err
	}
	c.storeOne(entry)
	return entry, nil
}

func (c *Client) lookupCache(id string) (entry APIFileEntry, found bool, missing bool, stale bool) {
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if c.indexByID == nil {
		return APIFileEntry{}, false, false, false
	}
	stale = time.Now().After(c.indexExpires)
	if e, ok := c.indexByID[id]; ok {
		return e, true, false, stale
	}
	if _, miss := c.missingByID[id]; miss {
		return APIFileEntry{}, false, true, stale
	}
	return APIFileEntry{}, false, false, stale
}

func (c *Client) triggerBackgroundRefresh() {
	if c.closeCtx == nil || c.closeCtx.Err() != nil {
		return
	}
	c.indexMu.Lock()
	if c.indexFlight != nil || (c.indexByID != nil && time.Now().Before(c.indexExpires)) {
		c.indexMu.Unlock()
		return
	}
	c.bgWG.Add(1)
	c.indexMu.Unlock()
	go func() {
		defer c.bgWG.Done()
		_ = c.refreshIndex(c.closeCtx)
	}()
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
	delete(c.missingByID, e.ItemID)
}

func (c *Client) storeMissing(id string) {
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if c.indexByID == nil || time.Now().After(c.indexExpires) {
		return
	}
	if len(c.missingByID) >= maxMissingCacheSize {
		return
	}
	if c.missingByID == nil {
		c.missingByID = make(map[string]struct{})
	}
	c.missingByID[id] = struct{}{}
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
		c.missingByID = nil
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

// RangeStream is an active leased HTTP Range stream against Infinidysk.
// Call Finish(true) after reading all requested bytes cleanly to allow
// sequential stream reuse, or Finish(false) / Close() to discard it.
type RangeStream struct {
	client       *Client
	itemID       string
	expectedSize int64
	nextOffset   int64
	remaining    int64
	body         io.ReadCloser
	cancel       context.CancelFunc
	stopWatch    func() bool
	reused       bool
	once         sync.Once
}

// Reused reports whether this stream was resumed from the sequential cursor pool.
func (r *RangeStream) Reused() bool { return r.reused }

// Read reads bytes from the underlying HTTP stream and advances cursor accounting.
func (r *RangeStream) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.nextOffset += int64(n)
		r.remaining -= int64(n)
	}
	return n, err
}

// Abort immediately cancels the underlying HTTP request to unblock any in-flight Read.
func (r *RangeStream) Abort() {
	if r.cancel != nil {
		r.cancel()
	}
}

// Finish completes the lease. When clean is true and unread bytes remain in the
// coalesced window, the live TCP stream is parked for sequential reuse.
func (r *RangeStream) Finish(clean bool) {
	r.once.Do(func() {
		if r.stopWatch != nil {
			r.stopWatch()
		}
		if clean {
			r.client.recordSeqEnd(r.itemID, r.nextOffset)
		}
		if clean && r.remaining > 0 && r.client.closeCtx.Err() == nil {
			r.client.parkStream(&idleStream{
				itemID:       r.itemID,
				expectedSize: r.expectedSize,
				nextOffset:   r.nextOffset,
				remaining:    r.remaining,
				body:         r.body,
				cancel:       r.cancel,
				expires:      time.Now().Add(idleStreamTTL),
			})
		} else {
			if r.cancel != nil {
				r.cancel()
			}
			if r.body != nil {
				_ = r.body.Close()
			}
		}
		<-r.client.readSem
	})
}

// Close discards the stream (for io.ReadCloser callers).
func (r *RangeStream) Close() error {
	r.Finish(false)
	return nil
}

func (c *Client) checkoutStream(id string, expectedSize, offset, length int64) (*idleStream, int64) {
	now := time.Now()
	var expired []*idleStream
	var match *idleStream
	var matchSkip int64

	c.streamMu.Lock()
	if len(c.idleStreams) > 0 {
		kept := c.idleStreams[:0]
		for _, s := range c.idleStreams {
			if now.After(s.expires) {
				expired = append(expired, s)
				continue
			}
			if match == nil && s.itemID == id && s.expectedSize == expectedSize {
				skip := offset - s.nextOffset
				if skip >= 0 && skip <= maxSkipGap && s.remaining >= skip+length {
					match = s
					matchSkip = skip
					continue
				}
			}
			kept = append(kept, s)
		}
		c.idleStreams = kept
	}
	c.streamMu.Unlock()

	for _, s := range expired {
		s.cancel()
		_ = s.body.Close()
	}
	return match, matchSkip
}

func (c *Client) recordSeqEnd(id string, endOffset int64) {
	c.streamMu.Lock()
	if len(c.lastSeqEnd) >= 512 {
		clear(c.lastSeqEnd)
	}
	c.lastSeqEnd[id] = endOffset
	c.streamMu.Unlock()
}

func (c *Client) isSequential(id string, offset int64) bool {
	c.streamMu.Lock()
	prev, ok := c.lastSeqEnd[id]
	c.streamMu.Unlock()
	if !ok {
		return false
	}
	gap := offset - prev
	return gap >= 0 && gap <= maxSkipGap
}

func (c *Client) parkStream(s *idleStream) {
	if c.closeCtx.Err() != nil {
		s.cancel()
		_ = s.body.Close()
		return
	}
	var evicted *idleStream
	c.streamMu.Lock()
	if c.closeCtx.Err() != nil {
		c.streamMu.Unlock()
		s.cancel()
		_ = s.body.Close()
		return
	}
	if len(c.idleStreams) >= c.maxIdleStreams {
		evicted = c.idleStreams[0]
		copy(c.idleStreams, c.idleStreams[1:])
		c.idleStreams[len(c.idleStreams)-1] = s
	} else {
		c.idleStreams = append(c.idleStreams, s)
	}
	c.streamMu.Unlock()
	if evicted != nil {
		evicted.cancel()
		_ = evicted.body.Close()
	}
}

// OpenRange opens a streaming HTTP Range GET directly against Infinidysk's
// sharded /.ids/ endpoint, validating Content-Range against expectedSize.
// The caller must close the returned io.ReadCloser.
func (c *Client) OpenRange(ctx context.Context, id string, offset, length, expectedSize int64) (io.ReadCloser, error) {
	return c.OpenRangeStream(ctx, id, offset, length, expectedSize)
}

// OpenRangeStream returns a coalesced RangeStream, reusing a parked sequential
// HTTP stream when available and falling back to a fresh HTTP Range GET.
func (c *Client) OpenRangeStream(ctx context.Context, id string, offset, length, expectedSize int64) (*RangeStream, error) {
	return c.openRangeStream(ctx, id, offset, length, expectedSize, true)
}

// OpenRangeFresh always opens a brand-new HTTP Range GET without checking the
// sequential cursor pool (used to recover transparently from a stale idle socket).
func (c *Client) OpenRangeFresh(ctx context.Context, id string, offset, length, expectedSize int64) (*RangeStream, error) {
	return c.openRangeStream(ctx, id, offset, length, expectedSize, false)
}

func (c *Client) openRangeStream(ctx context.Context, id string, offset, length, expectedSize int64, allowPool bool) (*RangeStream, error) {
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

	if allowPool {
		if idle, skip := c.checkoutStream(id, expectedSize, offset, length); idle != nil {
			stopWatch := context.AfterFunc(ctx, idle.cancel)
			if skip > 0 {
				if _, skipErr := io.CopyN(io.Discard, idle.body, skip); skipErr != nil {
					stopWatch()
					idle.cancel()
					_ = idle.body.Close()
					// Fall through to open a fresh HTTP Range GET.
					goto fresh
				}
				idle.nextOffset += skip
				idle.remaining -= skip
			}
			return &RangeStream{
				client:       c,
				itemID:       id,
				expectedSize: expectedSize,
				nextOffset:   idle.nextOffset,
				remaining:    idle.remaining,
				body:         idle.body,
				cancel:       idle.cancel,
				stopWatch:    stopWatch,
				reused:       true,
			}, nil
		}
	}

fresh:
	winLen := length
	if length >= coalesceMinRead && offset+length < expectedSize && c.isSequential(id, offset) {
		wantWin := max(length, int64(coalesceWindow))
		if avail := expectedSize - offset; wantWin > avail {
			wantWin = avail
		}
		winLen = wantWin
	}

	var rangeBuf [48]byte
	rb := append(rangeBuf[:0], "bytes="...)
	rb = strconv.AppendInt(rb, offset, 10)
	rb = append(rb, '-')
	rb = strconv.AppendInt(rb, offset+winLen-1, 10)
	rangeHeader := string(rb)

	for attempt := 0; attempt < maxRangeAttempts; attempt++ {
		streamCtx, streamCancel := context.WithCancel(c.closeCtx)
		stopWatch := context.AfterFunc(ctx, streamCancel)

		req := (&http.Request{
			Method:     http.MethodGet,
			URL:        c.cloneURL(idPath),
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     make(http.Header, 2),
		}).WithContext(streamCtx)
		req.Host = req.URL.Host
		req.Header.Set("Authorization", c.basicAuthHeader)
		req.Header.Set("Range", rangeHeader)

		resp, err := c.apiClient.Do(req)
		if err != nil {
			stopWatch()
			streamCancel()
			if ctx.Err() != nil {
				<-c.readSem
				return nil, ctx.Err()
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				<-c.readSem
				return nil, err
			}
			if attempt+1 < maxRangeAttempts && sleepWithContext(ctx, rangeRetryDelay) {
				continue
			}
			<-c.readSem
			return nil, ErrUnavailable
		}

		drainAndClose := func() {
			stopWatch()
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			streamCancel()
		}

		var gotLen int64
		switch resp.StatusCode {
		case http.StatusPartialContent:
			start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
			// Accept either our exact coalesced window or a smaller server-capped range
			// as long as it covers at least the caller's requested length.
			if !ok || start != offset || end < offset+length-1 || end > offset+winLen-1 || total != expectedSize {
				drainAndClose()
				<-c.readSem
				if ok && total != expectedSize {
					return nil, ErrRevisionConflict
				}
				return nil, ErrUnavailable
			}
			gotLen = end - start + 1
		case http.StatusOK:
			if offset != 0 || winLen != expectedSize || (resp.ContentLength >= 0 && resp.ContentLength != expectedSize) {
				drainAndClose()
				<-c.readSem
				return nil, ErrRevisionConflict
			}
			gotLen = expectedSize
		case http.StatusRequestedRangeNotSatisfiable:
			drainAndClose()
			<-c.readSem
			return nil, ErrRevisionConflict
		case http.StatusNotFound:
			drainAndClose()
			<-c.readSem
			return nil, ErrNotFound
		case http.StatusUnauthorized, http.StatusForbidden:
			drainAndClose()
			<-c.readSem
			return nil, ErrPermissionDenied
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			drainAndClose()
			if attempt+1 < maxRangeAttempts && sleepWithContext(ctx, rangeRetryDelay) {
				continue
			}
			<-c.readSem
			return nil, ErrUnavailable
		default:
			drainAndClose()
			<-c.readSem
			return nil, ErrUnavailable
		}

		return &RangeStream{
			client:       c,
			itemID:       id,
			expectedSize: expectedSize,
			nextOffset:   offset,
			remaining:    gotLen,
			body:         resp.Body,
			cancel:       streamCancel,
			stopWatch:    stopWatch,
			reused:       false,
		}, nil
	}

	<-c.readSem
	return nil, ErrUnavailable
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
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
