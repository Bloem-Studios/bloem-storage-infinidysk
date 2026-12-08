package infinidysk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginproto/bloem/plugin/v1"
	runtimepb "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	testUUID1 = "01a23dbe-cee6-7030-a968-9c2870e032a2"
	testUUID2 = "01a242f7-b98a-7253-88ec-8055f659fc1b"
	testKey   = "secret-api-key"
	testUser  = "fallback"
	testPass  = "secret-dav-pass"
)

type fakeInfinidysk struct {
	server        *httptest.Server
	files         map[string][]byte
	dirs          map[string][]APIFileEntry
	indexCalls    atomic.Int32
	getFileCalls  atomic.Int32
	rangeCalls    atomic.Int32
	tamperTotal   atomic.Int64 // if >0, override Content-Range total to simulate revision conflict
	redirectOther atomic.Bool
}

func newFakeInfinidysk(t *testing.T) *fakeInfinidysk {
	t.Helper()
	// 300 KiB payload (> 2x 128 KiB read chunks) to test multi-chunk streaming.
	blob1 := bytes.Repeat([]byte("ABCDEFGH01234567"), 300*1024/16)
	blob2 := bytes.Repeat([]byte("ZYXWVUTS98765432"), 64*1024/16)
	sz1 := int64(len(blob1))
	sz2 := int64(len(blob2))
	added := int64(1796332244710)

	f := &fakeInfinidysk{
		files: map[string][]byte{
			testUUID1: blob1,
			testUUID2: blob2,
		},
		dirs: map[string][]APIFileEntry{
			"/content": {
				{Name: "movies", Path: "/content/movies", Kind: "directory", Added: &added},
				{Name: "tv", Path: "/content/tv", Kind: "directory", Added: &added},
				{Name: "loose.mkv", Path: "/content/loose.mkv", Kind: "file", ItemID: testUUID1, Size: &sz1, Added: &added, State: "healthy"},
			},
			"/content/tv": {
				{Name: "Show.S01E01.mkv", Path: "/content/tv/Show.S01E01.mkv", Kind: "file", ItemID: testUUID2, Size: &sz2, Added: &added, State: "healthy"},
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/files", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		dir := r.URL.Query().Get("path")
		if dir == "" {
			f.indexCalls.Add(1)
			all := []APIFileEntry{
				{Name: "loose.mkv", Path: "/content/loose.mkv", Kind: "file", ItemID: testUUID1, Size: &sz1, Added: &added, State: "healthy"},
				{Name: "Show.S01E01.mkv", Path: "/content/tv/Show.S01E01.mkv", Kind: "file", ItemID: testUUID2, Size: &sz2, Added: &added, State: "healthy"},
			}
			_ = json.NewEncoder(w).Encode(apiFilePage{Entries: all, Total: int64(len(all))})
			return
		}
		entries, ok := f.dirs[dir]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(apiFilePage{Entries: entries, Total: int64(len(entries))})
	})

	mux.HandleFunc("/api/v1/files/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.getFileCalls.Add(1)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/files/")
		blob, ok := f.files[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		sz := int64(len(blob))
		_ = json.NewEncoder(w).Encode(apiSingleFile{
			Entry: APIFileEntry{
				Name:   id + ".mkv",
				Path:   "/content/" + id + ".mkv",
				Kind:   "file",
				ItemID: id,
				Size:   &sz,
				Added:  &added,
				State:  "healthy",
			},
		})
	})

	mux.HandleFunc("/.ids/", func(w http.ResponseWriter, r *http.Request) {
		if f.redirectOther.Load() {
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != testUser || p != testPass {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.rangeCalls.Add(1)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/.ids/"), "/")
		if len(parts) != 6 {
			http.NotFound(w, r)
			return
		}
		uid := parts[5]
		blob, exists := f.files[uid]
		if !exists {
			http.NotFound(w, r)
			return
		}
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		sStr, eStr, found := strings.Cut(rng, "-")
		if !found {
			http.Error(w, "range required", http.StatusBadRequest)
			return
		}
		start, _ := strconv.ParseInt(sStr, 10, 64)
		end, _ := strconv.ParseInt(eStr, 10, 64)
		if start < 0 || end >= int64(len(blob)) || end < start {
			http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		total := int64(len(blob))
		if override := f.tamperTotal.Load(); override > 0 {
			total = override
		}
		slice := blob[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	})

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

type fakeReadStream struct {
	grpc.ServerStream
	ctx    context.Context
	chunks []*pb.ReadChunk
}

func (s *fakeReadStream) Context() context.Context       { return s.ctx }
func (s *fakeReadStream) SetHeader(metadata.MD) error    { return nil }
func (s *fakeReadStream) SendHeader(metadata.MD) error   { return nil }
func (s *fakeReadStream) SetTrailer(metadata.MD)         {}
func (s *fakeReadStream) SendMsg(any) error              { return nil }
func (s *fakeReadStream) RecvMsg(any) error              { return nil }
func (s *fakeReadStream) Send(chunk *pb.ReadChunk) error {
	// Mirror real gRPC ServerStream.Send, which marshals the message before returning.
	cp := &pb.ReadChunk{
		Offset: chunk.Offset,
		Data:   append([]byte(nil), chunk.Data...),
		Eof:    chunk.Eof,
	}
	s.chunks = append(s.chunks, cp)
	return nil
}

type discardReadStream struct {
	grpc.ServerStream
	ctx   context.Context
	bytes int64
}

func (s *discardReadStream) Context() context.Context     { return s.ctx }
func (s *discardReadStream) SetHeader(metadata.MD) error  { return nil }
func (s *discardReadStream) SendHeader(metadata.MD) error { return nil }
func (s *discardReadStream) SetTrailer(metadata.MD)       {}
func (s *discardReadStream) SendMsg(any) error            { return nil }
func (s *discardReadStream) RecvMsg(any) error            { return nil }
func (s *discardReadStream) Send(chunk *pb.ReadChunk) error {
	s.bytes += int64(len(chunk.Data))
	return nil
}

func TestConfigValidation(t *testing.T) {
	valid := Config{
		BaseURL:        "https://infinidysk.example:3000/",
		APIKey:         testKey,
		WebDAVUser:     testUser,
		WebDAVPassword: testPass,
	}
	norm, err := valid.Normalize()
	if err != nil {
		t.Fatalf("Normalize valid: %v", err)
	}
	if norm.SourceID != DefaultSourceID || norm.BaseURL != "https://infinidysk.example:3000" || norm.RootPath != "/content" {
		t.Fatalf("unexpected normalized config: %+v", norm)
	}

	// Plain HTTP rejected unless AllowInsecureHTTP is true.
	httpCfg := valid
	httpCfg.BaseURL = "http://192.0.2.10:3000"
	if _, err := httpCfg.Normalize(); err == nil {
		t.Fatal("expected HTTP without opt-in to fail")
	}
	httpCfg.AllowInsecureHTTP = true
	if _, err := httpCfg.Normalize(); err != nil {
		t.Fatalf("expected HTTP with opt-in to pass: %v", err)
	}

	// Reject userinfo, query, bad library_root, bad media_kind.
	for name, mutate := range map[string]func(*Config){
		"userinfo":     func(c *Config) { c.BaseURL = "https://u:p@infinidysk.example" },
		"query":        func(c *Config) { c.BaseURL = "https://infinidysk.example?x=1" },
		"dot-root":     func(c *Config) { c.RootPath = "/content/../etc" },
		"rel-libroot":  func(c *Config) { c.LibraryRoot = "relative/path" },
		"root-libroot": func(c *Config) { c.LibraryRoot = "/" },
		"bad-kind":     func(c *Config) { c.MediaKinds = []string{"ebook"} },
		"colon-user":   func(c *Config) { c.WebDAVUser = "a:b" },
	} {
		c := valid
		mutate(&c)
		if _, err := c.Normalize(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestDirectModeListStatReadAndErrors(t *testing.T) {
	fake := newFakeInfinidysk(t)
	norm, err := Config{
		BaseURL:           fake.server.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := NewProvider(norm, nil)
	defer p.Close()

	ctx := context.Background()
	desc, err := p.Describe(ctx, &pb.DescribeRequest{})
	if err != nil || len(desc.Sources) != 1 || !desc.Sources[0].RevisionPinnedReads || !desc.Sources[0].DirectoryOnlyListing {
		t.Fatalf("unexpected Describe: %v %+v", err, desc)
	}

	// Directories-only listing omits files.
	dirsResp, err := p.List(ctx, &pb.ListRequest{
		SourceId:        norm.SourceID,
		DirectoryId:     rootEntryID,
		DirectoriesOnly: true,
	})
	if err != nil || !dirsResp.Complete || len(dirsResp.Entries) != 2 {
		t.Fatalf("unexpected dirs-only List: err=%v resp=%+v", err, dirsResp)
	}

	// Paginated full listing (max_entries=2 across 3 entries).
	p1, err := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: rootEntryID, MaxEntries: 2})
	if err != nil || p1.Complete || len(p1.Entries) != 2 || p1.NextCursor == "" {
		t.Fatalf("unexpected page 1: err=%v resp=%+v", err, p1)
	}
	p2, err := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: rootEntryID, MaxEntries: 2, Cursor: p1.NextCursor})
	if err != nil || !p2.Complete || len(p2.Entries) != 1 {
		t.Fatalf("unexpected page 2: err=%v resp=%+v", err, p2)
	}
	fileEntry := p2.Entries[0]
	if fileEntry.Kind != pb.EntryKind_ENTRY_KIND_FILE || fileEntry.Name != "loose.mkv" {
		t.Fatalf("expected loose.mkv file entry, got %+v", fileEntry)
	}

	// Stat succeeds with matching revision and fails with FailedPrecondition on mismatch.
	st, err := p.Stat(ctx, &pb.StatRequest{SourceId: norm.SourceID, EntryId: fileEntry.Id, ExpectedRevision: fileEntry.Revision})
	if err != nil || st.Entry.Size != int64(len(fake.files[testUUID1])) {
		t.Fatalf("unexpected Stat: err=%v resp=%+v", err, st)
	}
	if _, err := p.Stat(ctx, &pb.StatRequest{SourceId: norm.SourceID, EntryId: fileEntry.Id, ExpectedRevision: fileRevision(testUUID1, 1)}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition on revision mismatch, got %v", err)
	}

	// Multi-chunk Read (> 2x 128 KiB chunks).
	stream := &fakeReadStream{ctx: ctx}
	wantOffset := int64(100)
	wantLen := int64(280 * 1024)
	if err := p.Read(&pb.ReadRequest{
		SourceId:         norm.SourceID,
		EntryId:          fileEntry.Id,
		ExpectedRevision: fileEntry.Revision,
		Offset:           wantOffset,
		Length:           wantLen,
	}, stream); err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if len(stream.chunks) != 3 {
		t.Fatalf("expected 3 chunks (128+128+24 KiB), got %d", len(stream.chunks))
	}
	var got bytes.Buffer
	cur := wantOffset
	for i, ch := range stream.chunks {
		if ch.Offset != cur {
			t.Fatalf("chunk %d offset=%d want=%d", i, ch.Offset, cur)
		}
		if (i == len(stream.chunks)-1) != ch.Eof {
			t.Fatalf("chunk %d eof=%v", i, ch.Eof)
		}
		got.Write(ch.Data)
		cur += int64(len(ch.Data))
	}
	wantBytes := fake.files[testUUID1][wantOffset : wantOffset+wantLen]
	if !bytes.Equal(got.Bytes(), wantBytes) {
		t.Fatal("read bytes mismatch")
	}

	// Zero-length read returns single eof chunk.
	zStream := &fakeReadStream{ctx: ctx}
	if err := p.Read(&pb.ReadRequest{
		SourceId:         norm.SourceID,
		EntryId:          fileEntry.Id,
		ExpectedRevision: fileEntry.Revision,
		Offset:           0,
		Length:           0,
	}, zStream); err != nil || len(zStream.chunks) != 1 || !zStream.chunks[0].Eof {
		t.Fatalf("unexpected zero-len read: err=%v chunks=%+v", err, zStream.chunks)
	}

	// Tampered Content-Range total -> FailedPrecondition.
	fake.tamperTotal.Store(int64(len(fake.files[testUUID1])) + 99)
	if err := p.Read(&pb.ReadRequest{
		SourceId:         norm.SourceID,
		EntryId:          fileEntry.Id,
		ExpectedRevision: fileEntry.Revision,
		Offset:           0,
		Length:           1024,
	}, &fakeReadStream{ctx: ctx}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition on total-size drift, got %v", err)
	}
	fake.tamperTotal.Store(0)

	// Cross-origin redirect refused without leaking credentials.
	fake.redirectOther.Store(true)
	if err := p.Read(&pb.ReadRequest{
		SourceId:         norm.SourceID,
		EntryId:          fileEntry.Id,
		ExpectedRevision: fileEntry.Revision,
		Offset:           0,
		Length:           1024,
	}, &fakeReadStream{ctx: ctx}); status.Code(err) != codes.Unavailable {
		t.Fatalf("expected Unavailable on cross-origin redirect, got %v", err)
	}
	fake.redirectOther.Store(false)
}

func TestSymlinkTreeMode(t *testing.T) {
	fake := newFakeInfinidysk(t)
	libRoot := t.TempDir()
	showDir := filepath.Join(libRoot, "TV", "Show (2025)", "Season 01")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Valid sharded symlink into Infinidysk /.ids/
	idPath, err := ShardedIDPath(testUUID2)
	if err != nil {
		t.Fatal(err)
	}
	validLink := filepath.Join(showDir, "Show.S01E01.mkv")
	if err := os.Symlink("/mnt/fallback/dav"+idPath, validLink); err != nil {
		t.Fatal(err)
	}
	// Invalid symlink pointing to host /etc/passwd must be ignored!
	if err := os.Symlink("/etc/passwd", filepath.Join(showDir, "evil.mkv")); err != nil {
		t.Fatal(err)
	}

	norm, err := Config{
		BaseURL:           fake.server.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		LibraryRoot:       libRoot,
		LinkTargetPrefix:  "/mnt/fallback/dav",
		AllowInsecureHTTP: true,
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := NewProvider(norm, nil)
	defer p.Close()
	ctx := context.Background()

	// Walk root -> TV -> Show (2025) -> Season 01 with directories_only (zero API calls!).
	r1, err := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: rootEntryID, DirectoriesOnly: true})
	if err != nil || len(r1.Entries) != 1 || r1.Entries[0].Name != "TV" {
		t.Fatalf("root list: err=%v entries=%+v", err, r1)
	}
	if fake.indexCalls.Load() != 0 || fake.getFileCalls.Load() != 0 {
		t.Fatal("directories_only should make zero Infinidysk API calls in symlink-tree mode")
	}

	r2, _ := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: r1.Entries[0].Id, DirectoriesOnly: true})
	r3, _ := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: r2.Entries[0].Id, DirectoriesOnly: true})
	r4, err := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: r3.Entries[0].Id})
	if err != nil || len(r4.Entries) != 1 || r4.Entries[0].Name != "Show.S01E01.mkv" {
		t.Fatalf("season list should contain only valid infinidysk symlink, got err=%v entries=%+v", err, r4)
	}
	if fake.indexCalls.Load() != 1 {
		t.Fatalf("expected 1 batched index fetch, got %d", fake.indexCalls.Load())
	}

	// Read directly via HTTP Range from Infinidysk (no FUSE mount exists at /mnt/fallback/dav!).
	ep := r4.Entries[0]
	stream := &fakeReadStream{ctx: ctx}
	if err := p.Read(&pb.ReadRequest{
		SourceId:         norm.SourceID,
		EntryId:          ep.Id,
		ExpectedRevision: ep.Revision,
		Offset:           1024,
		Length:           4096,
	}, stream); err != nil {
		t.Fatalf("Read symlink entry failed: %v", err)
	}
	if len(stream.chunks) != 1 || !bytes.Equal(stream.chunks[0].Data, fake.files[testUUID2][1024:5120]) {
		t.Fatal("symlink-mode read payload mismatch")
	}

	// If symlink target changes on disk, Stat detects it with FailedPrecondition.
	_ = os.Remove(validLink)
	idPath1, _ := ShardedIDPath(testUUID1)
	_ = os.Symlink("/mnt/fallback/dav"+idPath1, validLink)
	if _, err := p.Stat(ctx, &pb.StatRequest{SourceId: norm.SourceID, EntryId: ep.Id}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition when symlink target changes, got %v", err)
	}
}

func TestServiceConfigureAndManifestSubcommand(t *testing.T) {
	fake := newFakeInfinidysk(t)
	svc := new(Service)
	defer svc.Close()

	// Unconfigured returns FailedPrecondition.
	if _, err := svc.Describe(context.Background(), &pb.DescribeRequest{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition before Configure, got %v", err)
	}

	val, err := structpb.NewStruct(map[string]any{
		"base_url":            fake.server.URL,
		"api_key":             testKey,
		"webdav_user":         testUser,
		"webdav_password":     testPass,
		"allow_insecure_http": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Configure(context.Background(), &runtimepb.ConfigureRequest{
		Config: []*runtimepb.ConfigEntry{{Key: "connection", Value: val}},
	}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	// Second Configure requires restart.
	if _, err := svc.Configure(context.Background(), &runtimepb.ConfigureRequest{
		Config: []*runtimepb.ConfigEntry{{Key: "connection", Value: val}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition on reconfigure, got %v", err)
	}

	// Build binary and verify `manifest` subcommand prints valid manifest JSON.
	bin := filepath.Join(t.TempDir(), "plugin")
	if out, err := exec.Command("go", "build", "-o", bin, "./cmd/bloem-storage-infinidysk").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "manifest").CombinedOutput()
	if err != nil {
		t.Fatalf("manifest command: %v\n%s", err, out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid manifest JSON: %v\n%s", err, out)
	}
	if m["pluginId"] != "bloem.storage.infinidysk" || m["version"] != "0.1.7" {
		t.Fatalf("unexpected manifest output: %+v", m)
	}
}

func TestDirectAPIModeVirtualSymlinksAndPureMoviesSeries(t *testing.T) {
	fake := newFakeInfinidysk(t)
	idPath1, _ := ShardedIDPath(testUUID1)
	idPath2, _ := ShardedIDPath(testUUID2)
	fake.dirs["/content/organized"] = []APIFileEntry{
		{Name: "Movie (2024) {tmdb-100}.mkv", Kind: "symlink", Target: "/mnt/fallback/dav" + idPath1},
		{Name: "Show - S01E01.mkv", Kind: "symlink", Target: idPath2},
		{Name: "bad.mkv", Kind: "symlink", Target: "/etc/passwd"},
	}

	norm, err := (Config{
		SourceID:          "infinidysk_pure",
		SourceName:        "Pure Infinidysk",
		BaseURL:           fake.server.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		RootPath:          "/content/organized",
		MediaKinds:        []string{"movies", "series"},
		AllowInsecureHTTP: true,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := NewProvider(norm, nil)
	defer p.Close()

	ctx := context.Background()
	desc, err := p.Describe(ctx, &pb.DescribeRequest{})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if len(desc.Sources) != 1 || len(desc.Sources[0].MediaKinds) != 2 || desc.Sources[0].MediaKinds[0] != "movies" || desc.Sources[0].MediaKinds[1] != "series" {
		t.Fatalf("unexpected describe: %+v", desc.Sources)
	}

	res, err := p.List(ctx, &pb.ListRequest{SourceId: norm.SourceID, DirectoryId: "root"})
	if err != nil {
		t.Fatalf("List virtual symlinks: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("expected 2 valid virtual symlinks (bad target skipped), got %d: %+v", len(res.Entries), res.Entries)
	}
	for _, entry := range res.Entries {
		stream := &fakeReadStream{ctx: ctx}
		if err := p.Read(&pb.ReadRequest{
			SourceId:         norm.SourceID,
			EntryId:          entry.Id,
			ExpectedRevision: entry.Revision,
			Offset:           0,
			Length:           512,
		}, stream); err != nil {
			t.Fatalf("Read %s failed: %v", entry.Name, err)
		}
		if len(stream.chunks) != 1 || len(stream.chunks[0].Data) != 512 {
			t.Fatalf("unexpected chunk count/size for %s", entry.Name)
		}
	}
}

func TestMultipleProvidersMirroredAndSubstituteOnSameInfinidysk(t *testing.T) {
	fake := newFakeInfinidysk(t)
	base := t.TempDir()
	mirrorRoot := filepath.Join(base, "harvest-tv")
	subRoot := filepath.Join(base, "harvest-sub-tv")

	epDir1 := filepath.Join(mirrorRoot, "television", "20s", "Show A (2025) {tvdb-111}", "Season 01")
	epDir2 := filepath.Join(subRoot, "television", "20s", "Show B (2025) {tvdb-222}", "Season 01")
	if err := os.MkdirAll(epDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(epDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	idPath1, _ := ShardedIDPath(testUUID1)
	idPath2, _ := ShardedIDPath(testUUID2)
	if err := os.Symlink("/mnt/fallback/dav"+idPath1, filepath.Join(epDir1, "Show A - S01E01.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/mnt/fallback/dav"+idPath2, filepath.Join(epDir2, "Show B - S01E01.mkv")); err != nil {
		t.Fatal(err)
	}

	makeProvider := func(sourceID, root string) *Provider {
		t.Helper()
		norm, err := (Config{
			SourceID:          sourceID,
			SourceName:        sourceID,
			BaseURL:           fake.server.URL,
			APIKey:            testKey,
			WebDAVUser:        testUser,
			WebDAVPassword:    testPass,
			LibraryRoot:       root,
			LinkTargetPrefix:  "/mnt/fallback/dav",
			MediaKinds:        []string{"series"},
			AllowInsecureHTTP: true,
		}).Normalize()
		if err != nil {
			t.Fatal(err)
		}
		p := NewProvider(norm, nil)
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	pMirror := makeProvider("infinidysk_harvest_tv", mirrorRoot)
	pSub := makeProvider("infinidysk_harvest_sub_tv", subRoot)

	walkFirstFile := func(p *Provider, sourceID string) *pb.Entry {
		t.Helper()
		ctx := context.Background()
		dirID := "root"
		for depth := 0; depth < 6; depth++ {
			res, err := p.List(ctx, &pb.ListRequest{SourceId: sourceID, DirectoryId: dirID})
			if err != nil {
				t.Fatalf("List(%s, %s): %v", sourceID, dirID, err)
			}
			for _, e := range res.Entries {
				if e.Kind == pb.EntryKind_ENTRY_KIND_FILE {
					return e
				}
				if e.Kind == pb.EntryKind_ENTRY_KIND_DIRECTORY {
					dirID = e.Id
					break
				}
			}
		}
		t.Fatalf("no file found for %s", sourceID)
		return nil
	}

	f1 := walkFirstFile(pMirror, "infinidysk_harvest_tv")
	f2 := walkFirstFile(pSub, "infinidysk_harvest_sub_tv")
	if f1.Name != "Show A - S01E01.mkv" || f2.Name != "Show B - S01E01.mkv" {
		t.Fatalf("unexpected files: %s, %s", f1.Name, f2.Name)
	}

	// Cross-source entry access must be rejected with NotFound.
	if _, err := pMirror.Stat(context.Background(), &pb.StatRequest{
		SourceId: "infinidysk_harvest_sub_tv",
		EntryId:  f2.Id,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound on cross-source Stat, got %v", err)
	}

	// Both read cleanly from the shared Infinidysk backend.
	for _, tc := range []struct {
		p      *Provider
		src    string
		entry  *pb.Entry
		expect []byte
	}{
		{pMirror, "infinidysk_harvest_tv", f1, fake.files[testUUID1][:256]},
		{pSub, "infinidysk_harvest_sub_tv", f2, fake.files[testUUID2][:256]},
	} {
		stream := &fakeReadStream{ctx: context.Background()}
		if err := tc.p.Read(&pb.ReadRequest{
			SourceId:         tc.src,
			EntryId:          tc.entry.Id,
			ExpectedRevision: tc.entry.Revision,
			Offset:           0,
			Length:           256,
		}, stream); err != nil {
			t.Fatalf("Read %s: %v", tc.src, err)
		}
		if len(stream.chunks) != 1 || !bytes.Equal(stream.chunks[0].Data, tc.expect) {
			t.Fatalf("payload mismatch for %s", tc.src)
		}
	}
}

func TestLookupIndexedNegativeCachesMissingUUIDAndScalesIdlePool(t *testing.T) {
	fake := newFakeInfinidysk(t)
	cfg, err := Config{
		SourceID:           "perf_test",
		BaseURL:            fake.server.URL,
		APIKey:             testKey,
		WebDAVUser:         testUser,
		WebDAVPassword:     testPass,
		AllowInsecureHTTP:  true,
		MaxConcurrentReads: 256,
		IndexTTLSeconds:    60,
	}.Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	c := NewClient(cfg, nil)
	defer c.Close()
	if c.transport.MaxIdleConnsPerHost != 256 || c.transport.MaxIdleConns != 256 {
		t.Fatalf("expected idle pool scaled to 256, got perHost=%d total=%d", c.transport.MaxIdleConnsPerHost, c.transport.MaxIdleConns)
	}

	missingID := "0190dead-beef-7000-8000-000000000404"
	ctx := context.Background()
	if _, err := c.LookupIndexed(ctx, missingID); err != ErrNotFound {
		t.Fatalf("first lookup: got %v want ErrNotFound", err)
	}
	callsAfterFirst := fake.getFileCalls.Load() + fake.indexCalls.Load()
	for i := 0; i < 10; i++ {
		if _, err := c.LookupIndexed(ctx, missingID); err != ErrNotFound {
			t.Fatalf("repeat lookup %d: got %v want ErrNotFound", i, err)
		}
	}
	if got := fake.getFileCalls.Load() + fake.indexCalls.Load(); got != callsAfterFirst {
		t.Fatalf("negative cache missed: api calls grew from %d to %d", callsAfterFirst, got)
	}
}

func BenchmarkShardedIDPath(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p, err := ShardedIDPath(testUUID1)
		if err != nil || len(p) != 52 {
			b.Fatalf("unexpected: %q %v", p, err)
		}
	}
}

func BenchmarkRead2MiB(b *testing.B) {
	const fileSize = 4 << 20
	payload := make([]byte, fileSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		sStr, eStr, _ := strings.Cut(rng, "-")
		start, _ := strconv.ParseInt(sStr, 10, 64)
		end, _ := strconv.ParseInt(eStr, 10, 64)
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	cfg, err := Config{
		SourceID:          "bench",
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}.Normalize()
	if err != nil {
		b.Fatal(err)
	}
	p := NewProvider(cfg, nil)
	defer p.Close()

	entryID, _ := encodeFileEntryID(testUUID1, "bench.mkv")
	rev := fileRevision(testUUID1, fileSize)
	req := &pb.ReadRequest{
		SourceId:         "bench",
		EntryId:          entryID,
		ExpectedRevision: rev,
		Offset:           0,
		Length:           2 << 20,
	}
	ctx := context.Background()

	b.SetBytes(2 << 20)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stream := &discardReadStream{ctx: ctx}
		if err := p.Read(req, stream); err != nil {
			b.Fatal(err)
		}
	}
}

func TestConfigMediaKindsCanonicalization(t *testing.T) {
	base := Config{
		BaseURL:        "https://infinidysk.example",
		APIKey:         testKey,
		WebDAVUser:     testUser,
		WebDAVPassword: testPass,
	}

	cases := []struct {
		name    string
		input   []string
		want    []string
		wantErr bool
	}{
		{name: "default", input: nil, want: []string{"movies", "series"}},
		{name: "canonical_movies_series", input: []string{"movies", "series"}, want: []string{"movies", "series"}},
		{name: "legacy_singular_movie", input: []string{"movie", "series"}, want: []string{"movies", "series"}},
		{name: "legacy_movie_only", input: []string{"movie"}, want: []string{"movies"}},
		{name: "dedup_legacy_and_canonical", input: []string{"movie", "movies", "series"}, want: []string{"movies", "series"}},
		{name: "unsupported", input: []string{"ebooks"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.MediaKinds = tc.input
			norm, err := cfg.Normalize()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %v, got nil", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize(%v): %v", tc.input, err)
			}
			if len(norm.MediaKinds) != len(tc.want) {
				t.Fatalf("got %v, want %v", norm.MediaKinds, tc.want)
			}
			for i := range tc.want {
				if norm.MediaKinds[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", norm.MediaKinds, tc.want)
				}
			}
		})
	}
}

func TestOpenRangeRetriesTransient503AndSkips404(t *testing.T) {
	payload := []byte("hello-infinidysk-retry")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.URL.Path == "/.ids/0/1/a/2/3/"+testUUID1 {
			if n == 1 {
				http.Error(w, "temporary upstream blip", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg, err := (Config{
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(cfg, nil)
	defer c.Close()

	rc, err := c.OpenRange(context.Background(), testUUID1, 0, int64(len(payload)), int64(len(payload)))
	if err != nil {
		t.Fatalf("OpenRange expected retry to succeed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != string(payload) || attempts.Load() != 2 {
		t.Fatalf("got=%q attempts=%d, want %q in 2 attempts", got, attempts.Load(), payload)
	}

	attempts.Store(0)
	if _, err := c.OpenRange(context.Background(), testUUID2, 0, 10, 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("404 must not retry, got %d attempts", attempts.Load())
	}
}

func TestUnhealthyStateFilteredInListAndStat(t *testing.T) {
	sz := int64(1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/files":
			_ = json.NewEncoder(w).Encode(apiFilePage{
				Entries: []APIFileEntry{
					{Name: "good.mkv", Kind: "file", ItemID: testUUID1, Size: &sz, State: "healthy"},
					{Name: "bad.mkv", Kind: "file", ItemID: testUUID2, Size: &sz, State: "corrupted"},
				},
				Total: 2,
			})
		case "/api/v1/files/" + testUUID2:
			_ = json.NewEncoder(w).Encode(apiSingleFile{
				Entry: APIFileEntry{Name: "bad.mkv", Kind: "file", ItemID: testUUID2, Size: &sz, State: "corrupted"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg, err := (Config{
		SourceID:          "infinidysk_health",
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := NewProvider(cfg, nil)
	defer p.Close()

	listResp, err := p.List(context.Background(), &pb.ListRequest{SourceId: cfg.SourceID, DirectoryId: "root"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listResp.Entries) != 1 || listResp.Entries[0].Name != "good.mkv" {
		t.Fatalf("expected only healthy entry, got %+v", listResp.Entries)
	}

	badID, _ := encodeFileEntryID(testUUID2, "bad.mkv")
	if _, err := p.Stat(context.Background(), &pb.StatRequest{SourceId: cfg.SourceID, EntryId: badID}); status.Code(err) != codes.DataLoss {
		t.Fatalf("expected DataLoss for corrupted Stat, got %v", err)
	}
}

// A read that fails is DataLoss only when Infinidysk itself now marks the file
// terminally unhealthy; a healthy file, or a state lookup that fails, keeps
// Unavailable, so an outage is never reported as lost data.
func TestReadFailureIsDataLossOnlyForUnhealthyFiles(t *testing.T) {
	sz := int64(1024)
	for _, tc := range []struct {
		name, state string
		lookup      int
		want        codes.Code
	}{
		{"action_needed", "action_needed", http.StatusOK, codes.DataLoss},
		{"healthy", "healthy", http.StatusOK, codes.Unavailable},
		{"lookup fails", "action_needed", http.StatusBadGateway, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/.ids/0/1/a/2/3/" + testUUID1:
					// missing articles: Infinidysk fails the range
					http.Error(w, "segment unavailable", http.StatusInternalServerError)
				case "/api/v1/files/" + testUUID1:
					if tc.lookup != http.StatusOK {
						http.Error(w, "api down", tc.lookup)
						return
					}
					_ = json.NewEncoder(w).Encode(apiSingleFile{
						Entry: APIFileEntry{Name: "x.mkv", Kind: "file", ItemID: testUUID1, Size: &sz, State: tc.state},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cfg, err := (Config{SourceID: "infinidysk_read", BaseURL: srv.URL, APIKey: testKey, WebDAVUser: testUser,
				WebDAVPassword: testPass, AllowInsecureHTTP: true}).Normalize()
			if err != nil {
				t.Fatal(err)
			}
			p := NewProvider(cfg, nil)
			defer p.Close()
			id, _ := encodeFileEntryID(testUUID1, "x.mkv")
			err = p.Read(&pb.ReadRequest{SourceId: cfg.SourceID, EntryId: id, ExpectedRevision: fileRevision(testUUID1, sz), Offset: 0, Length: 16},
				&discardReadStream{ctx: context.Background()})
			if status.Code(err) != tc.want {
				t.Fatalf("read failure answered %v, want %s", err, tc.want)
			}
		})
	}
}

func TestStaleWhileRevalidateIndexCache(t *testing.T) {
	sz1, sz2 := int64(100), int64(200)
	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := listCalls.Add(1)
		sz := sz1
		if n >= 2 {
			sz = sz2
		}
		_ = json.NewEncoder(w).Encode(apiFilePage{
			Entries: []APIFileEntry{{Name: "ep.mkv", Kind: "file", ItemID: testUUID1, Size: &sz, State: "healthy"}},
			Total:   1,
		})
	}))
	defer srv.Close()

	cfg, err := (Config{
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
		IndexTTLSeconds:   1,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(cfg, nil)
	defer c.Close()

	e1, err := c.LookupIndexed(context.Background(), testUUID1)
	if err != nil || *e1.Size != sz1 {
		t.Fatalf("first lookup: err=%v entry=%+v", err, e1)
	}
	// Force expiry and confirm immediate stale hit triggers background refresh.
	c.indexMu.Lock()
	c.indexExpires = time.Now().Add(-time.Second)
	c.indexMu.Unlock()

	e2, err := c.LookupIndexed(context.Background(), testUUID1)
	if err != nil || *e2.Size != sz1 {
		t.Fatalf("stale hit expected immediate cached value %d, got err=%v entry=%+v", sz1, err, e2)
	}
	// Wait briefly for background refresh to land.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e3, err := c.LookupIndexed(context.Background(), testUUID1)
		if err == nil && *e3.Size == sz2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("background stale-while-revalidate did not refresh size to %d (calls=%d)", sz2, listCalls.Load())
}

func TestSequentialStreamCoalescingAndForwardSkip(t *testing.T) {
	const fileSize = 16 << 20
	data := make([]byte, fileSize)
	for i := range data {
		data[i] = byte((i * 31) ^ (i >> 8))
	}
	var rangeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeCalls.Add(1)
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		sStr, eStr, _ := strings.Cut(rng, "-")
		start, _ := strconv.ParseInt(sStr, 10, 64)
		end, _ := strconv.ParseInt(eStr, 10, 64)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	defer srv.Close()

	cfg, err := (Config{
		SourceID:          "infinidysk_seq",
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := NewProvider(cfg, nil)
	defer p.Close()

	entryID, _ := encodeFileEntryID(testUUID1, "movie.mkv")
	rev := fileRevision(testUUID1, fileSize)
	ctx := context.Background()

	// 8 sequential 2 MiB reads over a 16 MiB file must coalesce into 1 HTTP GET.
	const block = 2 << 20
	for i := 0; i < 8; i++ {
		off := int64(i * block)
		stream := &fakeReadStream{ctx: ctx}
		if err := p.Read(&pb.ReadRequest{
			SourceId:         cfg.SourceID,
			EntryId:          entryID,
			ExpectedRevision: rev,
			Offset:           off,
			Length:           block,
		}, stream); err != nil {
			t.Fatalf("block %d Read: %v", i, err)
		}
		var got bytes.Buffer
		for _, ch := range stream.chunks {
			got.Write(ch.Data)
		}
		if !bytes.Equal(got.Bytes(), data[off:off+block]) {
			t.Fatalf("block %d byte mismatch", i)
		}
	}
	// Adaptive sequential coalescing: block 0 fetches exact 2 MiB (no waste on
	// random seeks), then blocks 1..7 coalesce into 1 single 14 MiB HTTP GET = 2 total.
	if calls := rangeCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 HTTP Range GETs for 8x2MiB adaptive sequential reads (block 0 + coalesced 1..7), got %d", calls)
	}

	// Verify small forward gap (<= 64 KiB) also reuses a coalesced parked stream.
	rangeCalls.Store(0)
	// First two sequential 1 MiB reads prime coalescing on offset 0..1 MiB -> 1..16 MiB.
	for i := 0; i < 2; i++ {
		s := &fakeReadStream{ctx: ctx}
		if err := p.Read(&pb.ReadRequest{
			SourceId:         cfg.SourceID,
			EntryId:          entryID,
			ExpectedRevision: rev,
			Offset:           int64(i * (1 << 20)),
			Length:           1 << 20,
		}, s); err != nil {
			t.Fatal(err)
		}
	}
	s3 := &fakeReadStream{ctx: ctx}
	skipOff := int64((2 << 20) + 16384)
	if err := p.Read(&pb.ReadRequest{
		SourceId:         cfg.SourceID,
		EntryId:          entryID,
		ExpectedRevision: rev,
		Offset:           skipOff,
		Length:           1 << 20,
	}, s3); err != nil {
		t.Fatal(err)
	}
	var got3 bytes.Buffer
	for _, ch := range s3.chunks {
		got3.Write(ch.Data)
	}
	if !bytes.Equal(got3.Bytes(), data[skipOff:skipOff+(1<<20)]) {
		t.Fatalf("forward-skip read mismatch")
	}
	if calls := rangeCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 HTTP GETs total with 16 KiB forward skip reusing coalesced stream, got %d", calls)
	}
}

func BenchmarkSequential16MiB(b *testing.B) {
	const fileSize = 16 << 20
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), fileSize/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		sStr, eStr, _ := strings.Cut(rng, "-")
		start, _ := strconv.ParseInt(sStr, 10, 64)
		end, _ := strconv.ParseInt(eStr, 10, 64)
		slice := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	cfg, err := Config{
		SourceID:          "bench",
		BaseURL:           srv.URL,
		APIKey:            testKey,
		WebDAVUser:        testUser,
		WebDAVPassword:    testPass,
		AllowInsecureHTTP: true,
	}.Normalize()
	if err != nil {
		b.Fatal(err)
	}
	p := NewProvider(cfg, nil)
	defer p.Close()

	entryID, _ := encodeFileEntryID(testUUID1, "bench.mkv")
	rev := fileRevision(testUUID1, fileSize)
	ctx := context.Background()

	b.SetBytes(fileSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for blk := int64(0); blk < fileSize; blk += 2 << 20 {
			stream := &discardReadStream{ctx: ctx}
			if err := p.Read(&pb.ReadRequest{
				SourceId:         "bench",
				EntryId:          entryID,
				ExpectedRevision: rev,
				Offset:           blk,
				Length:           2 << 20,
			}, stream); err != nil {
				b.Fatal(err)
			}
		}
	}
}
