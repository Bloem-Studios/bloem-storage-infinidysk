package infinidysk

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"sync"

	pb "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginproto/bloem/plugin/v1"
	runtimepb "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdk "github.com/Bloem-Studios/bloem-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

//go:embed manifest.json
var manifestJSON []byte

// Service wraps Provider with immutable-per-process host configuration.
type Service struct {
	pb.UnimplementedStorageProviderServer
	mu       sync.RWMutex
	provider *Provider
}

func (s *Service) Configure(ctx context.Context, r *runtimepb.ConfigureRequest) (*runtimepb.ConfigureResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider != nil {
		return nil, status.Error(codes.FailedPrecondition, "restart required to reconfigure")
	}
	if len(r.GetConfig()) == 0 {
		return &runtimepb.ConfigureResponse{}, nil
	}
	if len(r.Config) != 1 || r.Config[0].GetKey() != "connection" || r.Config[0].GetValue() == nil {
		return nil, status.Error(codes.InvalidArgument, "connection config entry required")
	}
	fields := r.Config[0].Value.AsMap()
	raw, err := json.Marshal(fields)
	if err != nil || len(raw) > 16384 {
		return nil, status.Error(codes.InvalidArgument, "invalid connection configuration")
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, status.Error(codes.InvalidArgument, "invalid connection JSON")
	}
	// Incomplete startup settings leave the source unconfigured without network I/O.
	if cfg.BaseURL == "" || cfg.APIKey == "" || cfg.WebDAVUser == "" || cfg.WebDAVPassword == "" {
		return &runtimepb.ConfigureResponse{}, nil
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.provider = NewProvider(norm, nil)
	return &runtimepb.ConfigureResponse{}, nil
}

func (s *Service) ConfigureEntries(ctx context.Context, entries []*runtimepb.ConfigEntry) error {
	_, err := s.Configure(ctx, &runtimepb.ConfigureRequest{Config: entries})
	return err
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider == nil {
		return nil
	}
	err := s.provider.Close()
	s.provider = nil
	return err
}

func (s *Service) ready() error {
	if s.provider == nil {
		return status.Error(codes.FailedPrecondition, "source not configured")
	}
	return nil
}

func (s *Service) Describe(ctx context.Context, r *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.provider.Describe(ctx, r)
}

func (s *Service) List(ctx context.Context, r *pb.ListRequest) (*pb.ListResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.provider.List(ctx, r)
}

func (s *Service) Stat(ctx context.Context, r *pb.StatRequest) (*pb.StatResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.provider.Stat(ctx, r)
}

func (s *Service) Read(r *pb.ReadRequest, stream grpc.ServerStreamingServer[pb.ReadChunk]) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ready(); err != nil {
		return err
	}
	return s.provider.Read(r, stream)
}

// Serve runs the plugin binary (including the manifest subcommand).
func Serve() {
	s := new(Service)
	defer s.Close()
	sdk.ServeManifestWithOptions(
		manifestJSON,
		"",
		sdk.CapabilityServers{},
		sdk.WithStorageProvider(s),
		sdk.WithConfigure(s.ConfigureEntries),
	)
}
