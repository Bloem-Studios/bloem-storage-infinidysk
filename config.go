package infinidysk

import (
	"errors"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultSourceID           = "infinidysk"
	DefaultSourceName         = "Infinidysk"
	DefaultRootPath           = "/content"
	DefaultLinkTargetPrefix   = "/mnt/fallback/dav"
	DefaultMaxConcurrentReads = 128
	MaxConcurrentReadsLimit   = 512
	DefaultIndexTTLSeconds    = 120
	MaxIndexTTLSeconds        = 600
)

var sourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Config configures one Infinidysk native storage source.
type Config struct {
	SourceID           string   `json:"source_id"`
	SourceName         string   `json:"source_name"`
	BaseURL            string   `json:"base_url"`
	APIKey             string   `json:"api_key"`
	WebDAVUser         string   `json:"webdav_user"`
	WebDAVPassword     string   `json:"webdav_password"`
	RootPath           string   `json:"root_path"`
	LibraryRoot        string   `json:"library_root"`
	LinkTargetPrefix   string   `json:"link_target_prefix"`
	MediaKinds         []string `json:"media_kinds"`
	AllowInsecureHTTP  bool     `json:"allow_insecure_http"`
	MaxConcurrentReads int      `json:"max_concurrent_reads"`
	IndexTTLSeconds    int      `json:"index_ttl_seconds"`
}

// NormalizedConfig holds validated, canonicalized connection settings.
type NormalizedConfig struct {
	SourceID           string
	SourceName         string
	Origin             string
	BaseURL            string
	APIKey             string
	WebDAVUser         string
	WebDAVPassword     string
	RootPath           string
	LibraryRoot        string
	LinkTargetPrefix   string
	MediaKinds         []string
	MaxConcurrentReads int
	IndexTTL           time.Duration
}

// Normalize validates c and applies defaults without touching the network.
func (c Config) Normalize() (NormalizedConfig, error) {
	out := NormalizedConfig{
		SourceID:           strings.TrimSpace(c.SourceID),
		SourceName:         strings.TrimSpace(c.SourceName),
		APIKey:             strings.TrimSpace(c.APIKey),
		WebDAVUser:         strings.TrimSpace(c.WebDAVUser),
		WebDAVPassword:     c.WebDAVPassword,
		RootPath:           strings.TrimSpace(c.RootPath),
		LibraryRoot:        strings.TrimSpace(c.LibraryRoot),
		LinkTargetPrefix:   strings.TrimSpace(c.LinkTargetPrefix),
		MaxConcurrentReads: c.MaxConcurrentReads,
		IndexTTL:           time.Duration(c.IndexTTLSeconds) * time.Second,
	}
	if out.SourceID == "" {
		out.SourceID = DefaultSourceID
	}
	if !sourceIDPattern.MatchString(out.SourceID) {
		return NormalizedConfig{}, errors.New("invalid source_id")
	}
	if out.SourceName == "" {
		out.SourceName = DefaultSourceName
	}
	if len(out.SourceName) > 256 || hasControlChars(out.SourceName) {
		return NormalizedConfig{}, errors.New("invalid source_name")
	}

	origin, baseURL, err := normalizeBaseURL(c.BaseURL, c.AllowInsecureHTTP)
	if err != nil {
		return NormalizedConfig{}, err
	}
	out.Origin = origin
	out.BaseURL = baseURL

	if out.APIKey == "" || len(out.APIKey) > 1024 || hasControlChars(out.APIKey) {
		return NormalizedConfig{}, errors.New("invalid api_key")
	}
	if out.WebDAVUser == "" || len(out.WebDAVUser) > 256 || hasControlChars(out.WebDAVUser) || strings.Contains(out.WebDAVUser, ":") {
		return NormalizedConfig{}, errors.New("invalid webdav_user")
	}
	if out.WebDAVPassword == "" || len(out.WebDAVPassword) > 1024 || hasControlChars(out.WebDAVPassword) {
		return NormalizedConfig{}, errors.New("invalid webdav_password")
	}

	if out.RootPath == "" {
		out.RootPath = DefaultRootPath
	}
	if !strings.HasPrefix(out.RootPath, "/") || len(out.RootPath) > 1024 || hasControlChars(out.RootPath) || strings.Contains(out.RootPath, "\\") {
		return NormalizedConfig{}, errors.New("invalid root_path")
	}
	if hasDotSegment(out.RootPath) {
		return NormalizedConfig{}, errors.New("root_path must not contain dot segments")
	}
	out.RootPath = path.Clean(out.RootPath)

	if out.LibraryRoot != "" {
		if len(out.LibraryRoot) > 1024 || hasControlChars(out.LibraryRoot) || !filepath.IsAbs(out.LibraryRoot) {
			return NormalizedConfig{}, errors.New("invalid library_root")
		}
		if hasDotSegment(filepath.ToSlash(out.LibraryRoot)) {
			return NormalizedConfig{}, errors.New("library_root must not contain dot segments")
		}
		out.LibraryRoot = filepath.Clean(out.LibraryRoot)
		if out.LibraryRoot == "/" {
			return NormalizedConfig{}, errors.New("library_root must not be filesystem root")
		}
	}

	if out.LinkTargetPrefix == "" {
		out.LinkTargetPrefix = DefaultLinkTargetPrefix
	}
	if !strings.HasPrefix(out.LinkTargetPrefix, "/") || len(out.LinkTargetPrefix) > 1024 || hasControlChars(out.LinkTargetPrefix) {
		return NormalizedConfig{}, errors.New("invalid link_target_prefix")
	}
	out.LinkTargetPrefix = strings.TrimRight(path.Clean(out.LinkTargetPrefix), "/")

	if len(c.MediaKinds) == 0 {
		out.MediaKinds = []string{"movies", "series"}
	} else {
		seen := make(map[string]bool, len(c.MediaKinds))
		for _, k := range c.MediaKinds {
			k = strings.TrimSpace(k)
			if k == "movie" {
				// Accept legacy singular value from pre-v0.1.3 configs/forms and
				// normalize to Bloem's canonical plural media kind.
				k = "movies"
			}
			if k != "movies" && k != "series" {
				return NormalizedConfig{}, errors.New("unsupported media_kind")
			}
			if !seen[k] {
				seen[k] = true
				out.MediaKinds = append(out.MediaKinds, k)
			}
		}
	}

	if out.MaxConcurrentReads == 0 {
		out.MaxConcurrentReads = DefaultMaxConcurrentReads
	}
	if out.MaxConcurrentReads < 1 || out.MaxConcurrentReads > MaxConcurrentReadsLimit {
		return NormalizedConfig{}, errors.New("max_concurrent_reads out of range")
	}

	if c.IndexTTLSeconds == 0 {
		out.IndexTTL = DefaultIndexTTLSeconds * time.Second
	} else if c.IndexTTLSeconds < 1 || c.IndexTTLSeconds > MaxIndexTTLSeconds {
		return NormalizedConfig{}, errors.New("index_ttl_seconds out of range")
	}

	return out, nil
}

func normalizeBaseURL(raw string, allowHTTP bool) (origin, base string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || hasControlChars(raw) {
		return "", "", errors.New("invalid base_url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", errors.New("invalid base_url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(allowHTTP && scheme == "http") {
		return "", "", errors.New("base_url must use https unless allow_insecure_http is enabled")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", errors.New("base_url missing host")
	}
	port := u.Port()
	if port != "" {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n < 1 || n > 65535 {
			return "", "", errors.New("invalid base_url port")
		}
		if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
			port = ""
		}
	}
	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort = net.JoinHostPort(host, port)
	}
	origin = scheme + "://" + hostPort
	cleanPath := strings.TrimRight(u.EscapedPath(), "/")
	return origin, origin + cleanPath, nil
}

func sameOrigin(u *url.URL, origin string) bool {
	if u == nil || u.User != nil {
		return false
	}
	got, _, err := normalizeBaseURL((&url.URL{Scheme: u.Scheme, Host: u.Host}).String(), true)
	return err == nil && got == origin
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}
