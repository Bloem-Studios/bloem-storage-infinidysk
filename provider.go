package infinidysk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	pb "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginproto/bloem/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	rootEntryID       = "root"
	directoryRevision = "infinidysk-dir-v1"
	fileRevPrefix     = "infinidysk-v1:"
	maxListEntries    = 512
	pageBudgetBytes   = 1024*1024 - 256
	maxReadChunkBytes = 128 * 1024
	maxEntryIDBytes   = 1024
)

var readChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, maxReadChunkBytes)
		return &b
	},
}

// Provider implements bloem.plugin.v1.StorageProvider against an Infinidysk
// server, using direct HTTP Range reads and either Infinidysk's JSON explorer
// API or a local symlink library tree for directory layout.
type Provider struct {
	pb.UnimplementedStorageProviderServer
	cfg    NormalizedConfig
	client *Client
}

// NewProvider creates a Provider from validated configuration.
func NewProvider(cfg NormalizedConfig, client *Client) *Provider {
	if client == nil {
		client = NewClient(cfg, nil)
	}
	return &Provider{cfg: cfg, client: client}
}

// Close releases underlying transport resources.
func (p *Provider) Close() error {
	if p.client != nil {
		p.client.Close()
	}
	return nil
}

func (p *Provider) Describe(ctx context.Context, _ *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	kinds := append([]string(nil), p.cfg.MediaKinds...)
	return &pb.DescribeResponse{
		Revision: 1,
		Sources: []*pb.Source{
			{
				Id:                   p.cfg.SourceID,
				Name:                 p.cfg.SourceName,
				RootEntryId:          rootEntryID,
				RevisionPinnedReads:  true,
				MediaKinds:           kinds,
				DirectoryOnlyListing: true,
			},
		},
	}, nil
}

type listCursor struct {
	DirectoryID     string `json:"d"`
	DirectoriesOnly bool   `json:"o,omitempty"`
	Offset          int    `json:"i"`
}

func (p *Provider) List(ctx context.Context, req *pb.ListRequest) (*pb.ListResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if req.GetSourceId() != p.cfg.SourceID {
		return nil, status.Error(codes.NotFound, "unknown storage source")
	}
	if req.GetChangesSince() != "" {
		return nil, status.Error(codes.FailedPrecondition, "change feed unsupported; full listing required")
	}

	dirID := req.GetDirectoryId()
	if dirID == "" {
		dirID = rootEntryID
	}
	relDir, err := decodeDirEntryID(dirID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid directory_id")
	}

	limit := int(req.GetMaxEntries())
	if limit <= 0 || limit > maxListEntries {
		limit = maxListEntries
	}

	offset := 0
	if rawCursor := req.GetCursor(); rawCursor != "" {
		cur, err := decodeCursor(rawCursor)
		if err != nil || cur.DirectoryID != dirID || cur.DirectoriesOnly != req.GetDirectoriesOnly() || cur.Offset < 0 {
			return nil, status.Error(codes.InvalidArgument, "invalid cursor")
		}
		offset = cur.Offset
	}

	var entries []*pb.Entry
	if p.cfg.LibraryRoot != "" {
		entries, err = p.listSymlinkDir(ctx, relDir, req.GetDirectoriesOnly())
	} else {
		entries, err = p.listDirectDir(ctx, relDir, req.GetDirectoriesOnly())
	}
	if err != nil {
		return nil, mapError(err)
	}

	if offset >= len(entries) {
		return &pb.ListResponse{Complete: true}, nil
	}

	page := make([]*pb.Entry, 0, min(limit, len(entries)-offset))
	usedBytes := 0
	nextOffset := offset
	for nextOffset < len(entries) && len(page) < limit {
		e := entries[nextOffset]
		sz := proto.Size(e)
		if len(page) > 0 && usedBytes+sz > pageBudgetBytes {
			break
		}
		page = append(page, e)
		usedBytes += sz
		nextOffset++
	}

	if nextOffset >= len(entries) {
		return &pb.ListResponse{
			Entries:  page,
			Complete: true,
		}, nil
	}
	nextCur, err := encodeCursor(listCursor{
		DirectoryID:     dirID,
		DirectoriesOnly: req.GetDirectoriesOnly(),
		Offset:          nextOffset,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "encode cursor failed")
	}
	return &pb.ListResponse{
		Entries:    page,
		NextCursor: nextCur,
		Complete:   false,
	}, nil
}

func (p *Provider) listDirectDir(ctx context.Context, relDir string, dirsOnly bool) ([]*pb.Entry, error) {
	apiDir := p.cfg.RootPath
	if relDir != "" {
		apiDir = path.Join(p.cfg.RootPath, relDir)
	}
	var all []*pb.Entry
	apiOffset := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, total, err := p.client.ListDir(ctx, apiDir, indexPageSize, apiOffset)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			name := strings.TrimSpace(item.Name)
			if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
				continue
			}
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			switch item.Kind {
			case "directory":
				id, ok := encodeDirEntryID(childRel)
				if !ok {
					continue
				}
				all = append(all, &pb.Entry{
					Id:               id,
					Name:             name,
					LogicalPath:      childRel,
					Kind:             pb.EntryKind_ENTRY_KIND_DIRECTORY,
					ModifiedUnixNano: millisToNano(item.Added),
					Revision:         directoryRevision,
				})
			case "file":
				if dirsOnly || !isUUID(item.ItemID) || item.Size == nil || *item.Size < 0 || isUnhealthyState(item.State) {
					continue
				}
				id, ok := encodeFileEntryID(item.ItemID, childRel)
				if !ok {
					continue
				}
				all = append(all, &pb.Entry{
					Id:               id,
					Name:             name,
					LogicalPath:      childRel,
					Kind:             pb.EntryKind_ENTRY_KIND_FILE,
					Size:             *item.Size,
					ModifiedUnixNano: millisToNano(item.Added),
					Revision:         fileRevision(item.ItemID, *item.Size),
				})
			case "symlink":
				if dirsOnly {
					continue
				}
				itemUUID, ok := p.extractDirectSymlinkID(item)
				if !ok {
					continue
				}
				size := int64(-1)
				added := item.Added
				if item.Size != nil && *item.Size >= 0 {
					if isUnhealthyState(item.State) {
						continue
					}
					size = *item.Size
				} else {
					meta, err := p.client.LookupIndexed(ctx, itemUUID)
					if err != nil || meta.Size == nil || *meta.Size < 0 || isUnhealthyState(meta.State) {
						continue
					}
					size = *meta.Size
					if added == nil {
						added = meta.Added
					}
				}
				id, ok := encodeFileEntryID(itemUUID, childRel)
				if !ok {
					continue
				}
				all = append(all, &pb.Entry{
					Id:               id,
					Name:             name,
					LogicalPath:      childRel,
					Kind:             pb.EntryKind_ENTRY_KIND_FILE,
					Size:             size,
					ModifiedUnixNano: millisToNano(added),
					Revision:         fileRevision(itemUUID, size),
				})
			}
		}
		if len(items) < indexPageSize {
			break
		}
		apiOffset += len(items)
		if total > 0 && int64(apiOffset) >= total {
			break
		}
	}
	sortEntries(all)
	return all, nil
}

func (p *Provider) listSymlinkDir(ctx context.Context, relDir string, dirsOnly bool) ([]*pb.Entry, error) {
	fsDir, err := safeJoinUnder(p.cfg.LibraryRoot, relDir)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid directory path")
	}
	dirEntries, err := os.ReadDir(fsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, ErrUnavailable
	}

	var all []*pb.Entry
	for _, de := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := de.Name()
		if name == "" || strings.HasPrefix(name, ".") {
			continue
		}
		childRel := name
		if relDir != "" {
			childRel = relDir + "/" + name
		}
		fullPath := filepath.Join(fsDir, name)
		typ := de.Type()

		if typ.IsDir() {
			id, ok := encodeDirEntryID(childRel)
			if !ok {
				continue
			}
			var modNano int64
			if info, err := de.Info(); err == nil {
				modNano = info.ModTime().UnixNano()
			}
			all = append(all, &pb.Entry{
				Id:               id,
				Name:             name,
				LogicalPath:      childRel,
				Kind:             pb.EntryKind_ENTRY_KIND_DIRECTORY,
				ModifiedUnixNano: modNano,
				Revision:         directoryRevision,
			})
			continue
		}

		if dirsOnly {
			continue
		}

		if typ&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(fullPath)
		if err != nil {
			continue
		}
		itemUUID, ok := p.extractItemID(target)
		if !ok {
			continue
		}
		meta, err := p.client.LookupIndexed(ctx, itemUUID)
		if err != nil || meta.Size == nil || *meta.Size < 0 || isUnhealthyState(meta.State) {
			continue
		}
		id, ok := encodeFileEntryID(itemUUID, childRel)
		if !ok {
			continue
		}
		all = append(all, &pb.Entry{
			Id:               id,
			Name:             name,
			LogicalPath:      childRel,
			Kind:             pb.EntryKind_ENTRY_KIND_FILE,
			Size:             *meta.Size,
			ModifiedUnixNano: millisToNano(meta.Added),
			Revision:         fileRevision(itemUUID, *meta.Size),
		})
	}
	sortEntries(all)
	return all, nil
}

func (p *Provider) Stat(ctx context.Context, req *pb.StatRequest) (*pb.StatResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if req.GetSourceId() != p.cfg.SourceID {
		return nil, status.Error(codes.NotFound, "unknown storage source")
	}
	entryID := req.GetEntryId()
	if entryID == "" {
		return nil, status.Error(codes.InvalidArgument, "entry_id required")
	}

	if entryID == rootEntryID || strings.HasPrefix(entryID, "d:") {
		relDir, err := decodeDirEntryID(entryID)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid directory entry_id")
		}
		if req.GetExpectedRevision() != "" && req.GetExpectedRevision() != directoryRevision {
			return nil, status.Error(codes.FailedPrecondition, "directory revision mismatch")
		}
		entry, err := p.statDir(ctx, entryID, relDir)
		if err != nil {
			return nil, mapError(err)
		}
		return &pb.StatResponse{Entry: entry}, nil
	}

	itemUUID, relPath, err := decodeFileEntryID(entryID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid file entry_id")
	}
	if p.cfg.LibraryRoot != "" {
		// Verify the symlink still exists at relPath and points to itemUUID.
		fullPath, joinErr := safeJoinUnder(p.cfg.LibraryRoot, relPath)
		if joinErr != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid file path")
		}
		target, linkErr := os.Readlink(fullPath)
		if linkErr != nil {
			if os.IsNotExist(linkErr) {
				return nil, status.Error(codes.NotFound, "entry not found")
			}
			return nil, status.Error(codes.Unavailable, "cannot read library symlink")
		}
		gotUUID, ok := p.extractItemID(target)
		if !ok || gotUUID != itemUUID {
			return nil, status.Error(codes.FailedPrecondition, "symlink target changed")
		}
	}

	var meta APIFileEntry
	if p.cfg.LibraryRoot != "" && req.GetExpectedRevision() == "" {
		meta, err = p.client.LookupIndexed(ctx, itemUUID)
	} else {
		meta, err = p.client.GetFile(ctx, itemUUID)
	}
	if err != nil {
		return nil, mapError(err)
	}
	if isUnhealthyState(meta.State) {
		return nil, errFileUnhealthy
	}
	if meta.Size == nil || *meta.Size < 0 {
		return nil, status.Error(codes.Unavailable, "file size missing")
	}
	rev := fileRevision(itemUUID, *meta.Size)
	if exp := req.GetExpectedRevision(); exp != "" && exp != rev {
		return nil, status.Error(codes.FailedPrecondition, "revision mismatch")
	}
	name := path.Base(relPath)
	return &pb.StatResponse{
		Entry: &pb.Entry{
			Id:               entryID,
			Name:             name,
			LogicalPath:      relPath,
			Kind:             pb.EntryKind_ENTRY_KIND_FILE,
			Size:             *meta.Size,
			ModifiedUnixNano: millisToNano(meta.Added),
			Revision:         rev,
		},
	}, nil
}

func (p *Provider) statDir(ctx context.Context, entryID, relDir string) (*pb.Entry, error) {
	name := p.cfg.SourceName
	if relDir != "" {
		name = path.Base(relDir)
	}
	var modNano int64
	if p.cfg.LibraryRoot != "" {
		fsDir, err := safeJoinUnder(p.cfg.LibraryRoot, relDir)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid directory path")
		}
		info, err := os.Stat(fsDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, ErrNotFound
			}
			return nil, ErrUnavailable
		}
		if !info.IsDir() {
			return nil, ErrNotFound
		}
		modNano = info.ModTime().UnixNano()
	} else {
		apiDir := p.cfg.RootPath
		if relDir != "" {
			apiDir = path.Join(p.cfg.RootPath, relDir)
		}
		if _, _, err := p.client.ListDir(ctx, apiDir, 1, 0); err != nil {
			return nil, err
		}
	}
	return &pb.Entry{
		Id:               entryID,
		Name:             name,
		LogicalPath:      relDir,
		Kind:             pb.EntryKind_ENTRY_KIND_DIRECTORY,
		ModifiedUnixNano: modNano,
		Revision:         directoryRevision,
	}, nil
}

func (p *Provider) Read(req *pb.ReadRequest, stream grpc.ServerStreamingServer[pb.ReadChunk]) error {
	ctx := stream.Context()
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if req.GetSourceId() != p.cfg.SourceID {
		return status.Error(codes.NotFound, "unknown storage source")
	}
	itemUUID, _, err := decodeFileEntryID(req.GetEntryId())
	if err != nil {
		return status.Error(codes.InvalidArgument, "invalid file entry_id")
	}
	revUUID, expectedSize, err := parseFileRevision(req.GetExpectedRevision())
	if err != nil {
		return status.Error(codes.InvalidArgument, "expected_revision required")
	}
	if revUUID != itemUUID {
		return status.Error(codes.FailedPrecondition, "revision does not match entry")
	}
	offset := req.GetOffset()
	length := req.GetLength()
	if offset < 0 || length < 0 || offset > expectedSize || length > expectedSize-offset {
		return status.Error(codes.InvalidArgument, "read range out of bounds")
	}

	if length == 0 {
		meta, err := p.client.GetFile(ctx, itemUUID)
		if err != nil {
			return mapError(err)
		}
		if meta.Size == nil || *meta.Size != expectedSize {
			return status.Error(codes.FailedPrecondition, "file size changed")
		}
		return stream.Send(&pb.ReadChunk{Offset: offset, Data: nil, Eof: true})
	}

	rs, err := p.client.OpenRangeStream(ctx, itemUUID, offset, length, expectedSize)
	if err != nil {
		return p.readFailure(ctx, itemUUID, mapError(err))
	}

	bufPtr := readChunkPool.Get().(*[]byte)
	defer readChunkPool.Put(bufPtr)
	buf := *bufPtr

	// Read the first chunk; if a reused idle stream was closed by Infinidysk
	// while parked, transparently open a fresh stream before sending any bytes.
	wantFirst := int(min(int64(len(buf)), length))
	n, readErr := io.ReadFull(rs, buf[:wantFirst])
	if n == 0 && readErr != nil && rs.Reused() && ctx.Err() == nil {
		rs.Finish(false)
		rs, err = p.client.OpenRangeFresh(ctx, itemUUID, offset, length, expectedSize)
		if err != nil {
			return p.readFailure(ctx, itemUUID, mapError(err))
		}
		n, readErr = io.ReadFull(rs, buf[:wantFirst])
	}

	var chunk pb.ReadChunk
	remaining := length
	curOffset := offset
	if n > 0 {
		remaining -= int64(n)
		chunk.Offset = curOffset
		chunk.Data = buf[:n]
		chunk.Eof = remaining == 0
		if sendErr := stream.Send(&chunk); sendErr != nil {
			rs.Finish(false)
			return sendErr
		}
		curOffset += int64(n)
	}
	if readErr != nil {
		if remaining == 0 && (errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)) {
			rs.Finish(true)
			return nil
		}
		rs.Finish(false)
		return p.readFailure(ctx, itemUUID, mapReadStreamError(ctx, readErr))
	}

	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			rs.Finish(false)
			return status.FromContextError(err).Err()
		}
		want := int(min(int64(len(buf)), remaining))
		n, readErr := io.ReadFull(rs, buf[:want])
		if n > 0 {
			remaining -= int64(n)
			chunk.Offset = curOffset
			chunk.Data = buf[:n]
			chunk.Eof = remaining == 0
			// gRPC marshals chunk synchronously inside Send, so reusing buf on
			// the next iteration avoids allocating and copying 128 KiB per chunk.
			if sendErr := stream.Send(&chunk); sendErr != nil {
				rs.Finish(false)
				return sendErr
			}
			curOffset += int64(n)
		}
		if readErr != nil {
			if remaining == 0 && (errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)) {
				rs.Finish(true)
				return nil
			}
			rs.Finish(false)
			return p.readFailure(ctx, itemUUID, mapReadStreamError(ctx, readErr))
		}
	}
	rs.Finish(true)
	return nil
}

// errFileUnhealthy answers for a file Infinidysk itself marks terminally
// unhealthy (isUnhealthyState). DataLoss, not Unavailable: the file will not
// read again, and Bloem's scan leaves such a file out instead of failing its
// whole location, which it must do for Unavailable (an outage looks the same).
var errFileUnhealthy = status.Error(codes.DataLoss, "file unhealthy in infinidysk")

// readFailure turns a read that failed as Unavailable into DataLoss when
// Infinidysk now reports the file terminally unhealthy: its own verdict, read
// fresh (GetFile, not the index cache). Anything else, including a failed
// lookup or a canceled request, keeps the original error, so an outage is never
// reported as lost data.
func (p *Provider) readFailure(ctx context.Context, itemUUID string, err error) error {
	if status.Code(err) != codes.Unavailable || ctx.Err() != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(ctx, apiRequestTimeout)
	defer cancel()
	meta, lookupErr := p.client.GetFile(checkCtx, itemUUID)
	if lookupErr == nil && isUnhealthyState(meta.State) {
		return errFileUnhealthy
	}
	return err
}

func mapReadStreamError(ctx context.Context, readErr error) error {
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
		return status.Error(codes.Unavailable, "unexpected EOF from Infinidysk")
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return status.FromContextError(ctx.Err()).Err()
	}
	return status.Error(codes.Unavailable, "read stream interrupted")
}

// extractDirectSymlinkID extracts the target item UUID for a virtual symlink
// returned by Infinidysk's JSON explorer API in Direct API mode.
func (p *Provider) extractDirectSymlinkID(item APIFileEntry) (string, bool) {
	if item.Target != "" {
		if id, ok := p.extractItemID(item.Target); ok {
			return id, true
		}
		if id, ok := extractShardedID(item.Target); ok {
			return id, true
		}
	}
	return "", false
}

// extractShardedID parses a bare /.ids/<5-level-shard>/<uuid> path.
func extractShardedID(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "/.ids/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(raw, "/.ids/"), "/")
	if len(parts) != 6 {
		return "", false
	}
	id := parts[5]
	if !isUUID(id) {
		return "", false
	}
	for i := 0; i < 5; i++ {
		if len(parts[i]) != 1 || parts[i][0] != id[i] {
			return "", false
		}
	}
	return id, true
}

// extractItemID validates a symlink target pointing into /.ids/x/x/x/x/x/<uuid>
// and returns the extracted UUID.
func (p *Provider) extractItemID(target string) (string, bool) {
	target = strings.TrimSpace(target)
	if target == "" || hasControlChars(target) {
		return "", false
	}
	clean := path.Clean(filepath.ToSlash(target))
	rest := clean
	if p.cfg.LinkTargetPrefix != "" {
		if !strings.HasPrefix(clean, p.cfg.LinkTargetPrefix+"/") {
			return "", false
		}
		rest = strings.TrimPrefix(clean, p.cfg.LinkTargetPrefix)
	}
	if !strings.HasPrefix(rest, "/.ids/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(rest, "/.ids/"), "/")
	// Expected: 5 single-hex shards + full UUID (len 6)
	if len(parts) != 6 {
		return "", false
	}
	uid := parts[5]
	if !isUUID(uid) {
		return "", false
	}
	for i := 0; i < 5; i++ {
		if len(parts[i]) != 1 || parts[i][0] != uid[i] {
			return "", false
		}
	}
	return uid, true
}

func fileRevision(itemUUID string, size int64) string {
	return fileRevPrefix + itemUUID + ":" + strconv.FormatInt(size, 10)
}

func parseFileRevision(rev string) (string, int64, error) {
	if !strings.HasPrefix(rev, fileRevPrefix) {
		return "", 0, errors.New("invalid revision prefix")
	}
	body := strings.TrimPrefix(rev, fileRevPrefix)
	uid, sizeStr, ok := strings.Cut(body, ":")
	if !ok || !isUUID(uid) {
		return "", 0, errors.New("invalid revision uuid")
	}
	sz, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || sz < 0 {
		return "", 0, errors.New("invalid revision size")
	}
	return uid, sz, nil
}

func encodeDirEntryID(relPath string) (string, bool) {
	if relPath == "" {
		return rootEntryID, true
	}
	id := "d:" + base64.RawURLEncoding.EncodeToString([]byte(relPath))
	if len(id) > maxEntryIDBytes {
		return "", false
	}
	return id, true
}

func decodeDirEntryID(id string) (string, error) {
	if id == rootEntryID {
		return "", nil
	}
	if !strings.HasPrefix(id, "d:") || len(id) > maxEntryIDBytes {
		return "", errors.New("invalid dir id")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "d:"))
	if err != nil {
		return "", err
	}
	return validateRelPath(string(raw))
}

func encodeFileEntryID(itemUUID, relPath string) (string, bool) {
	if !isUUID(itemUUID) || relPath == "" {
		return "", false
	}
	id := "f:" + itemUUID + ":" + base64.RawURLEncoding.EncodeToString([]byte(relPath))
	if len(id) > maxEntryIDBytes {
		return "", false
	}
	return id, true
}

func decodeFileEntryID(id string) (itemUUID, relPath string, err error) {
	if !strings.HasPrefix(id, "f:") || len(id) > maxEntryIDBytes {
		return "", "", errors.New("invalid file id")
	}
	rest := strings.TrimPrefix(id, "f:")
	uid, enc, ok := strings.Cut(rest, ":")
	if !ok || !isUUID(uid) || enc == "" {
		return "", "", errors.New("invalid file id components")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", "", err
	}
	rel, err := validateRelPath(string(raw))
	if err != nil {
		return "", "", err
	}
	return uid, rel, nil
}

func validateRelPath(rel string) (string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || hasControlChars(rel) || hasDotSegment(rel) {
		return "", errors.New("invalid relative path")
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("invalid relative path")
	}
	return cleaned, nil
}

func safeJoinUnder(root, rel string) (string, error) {
	if rel == "" {
		return root, nil
	}
	cleanRel, err := validateRelPath(rel)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(root, filepath.FromSlash(cleanRel))
	if joined != root && !strings.HasPrefix(joined, root+string(filepath.Separator)) {
		return "", errors.New("path escapes root")
	}
	return joined, nil
}

func encodeCursor(c listCursor) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func decodeCursor(raw string) (listCursor, error) {
	var c listCursor
	if len(raw) > 2048 {
		return c, errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	return c, nil
}

func millisToNano(ms *int64) int64 {
	if ms == nil || *ms <= 0 {
		return 0
	}
	return *ms * 1_000_000
}

func sortEntries(entries []*pb.Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Kind != entries[j].Kind {
			// Directories before files for predictable browsing.
			return entries[i].Kind == pb.EntryKind_ENTRY_KIND_DIRECTORY
		}
		return entries[i].Name < entries[j].Name
	})
}

func isUnhealthyState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "corrupted", "failed", "unavailable", "missing", "unhealthy", "deleted", "error", "action_needed":
		return true
	default:
		return false
	}
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, "entry not found")
	case errors.Is(err, ErrPermissionDenied):
		return status.Error(codes.PermissionDenied, "Infinidysk denied access")
	case errors.Is(err, ErrRevisionConflict):
		return status.Error(codes.FailedPrecondition, "file revision or size changed")
	default:
		return status.Error(codes.Unavailable, "Infinidysk request failed")
	}
}
