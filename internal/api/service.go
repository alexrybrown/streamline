package api

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"go.uber.org/zap"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/gen/go/streamline/v1/streamlinev1connect"
	"github.com/alexrybrown/streamline/internal/manager"
)

// streamReader defines the read-only persistence operations the API service
// requires. manager.Store satisfies this interface.
type streamReader interface {
	Get(ctx context.Context, streamID string) (*streamlinev1.Stream, error)
	List(ctx context.Context, pageSize int32, pageToken string) ([]*streamlinev1.Stream, string, error)
}

// ServiceConfig holds the dependencies for creating an API Service.
type ServiceConfig struct {
	Store streamReader
	Log   *zap.Logger
}

// Service implements the StreamlineAPIServiceHandler ConnectRPC handler.
type Service struct {
	store streamReader
	log   *zap.Logger
}

// Compile-time assertion that Service implements StreamlineAPIServiceHandler.
var _ streamlinev1connect.StreamlineAPIServiceHandler = (*Service)(nil)

// NewService creates a new API Service. It panics if Store is nil and defaults
// Log to a no-op logger when not provided.
func NewService(cfg ServiceConfig) *Service {
	if cfg.Store == nil {
		panic("api.NewService: Store is required")
	}

	log := cfg.Log
	if log == nil {
		log = zap.NewNop()
	}
	log = log.Named("api-service")

	return &Service{
		store: cfg.Store,
		log:   log,
	}
}

// GetStream retrieves a single stream by its ID.
func (service *Service) GetStream(ctx context.Context, request *connect.Request[streamlinev1.GetStreamRequest]) (*connect.Response[streamlinev1.GetStreamResponse], error) {
	log := service.log.With(zap.String("method", "GetStream"))

	streamID := request.Msg.GetStreamId()
	if streamID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("stream_id is required"))
	}

	stream, err := service.store.Get(ctx, streamID)
	if err != nil {
		if errors.Is(err, manager.ErrStreamNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("stream %s not found", streamID))
		}
		log.Error("failed to get stream", zap.String("streamID", streamID), zap.Error(err))
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get stream: %w", err))
	}

	return connect.NewResponse(&streamlinev1.GetStreamResponse{
		Stream: stream,
	}), nil
}

// ListStreams returns a paginated list of streams.
func (service *Service) ListStreams(ctx context.Context, request *connect.Request[streamlinev1.ListStreamsRequest]) (*connect.Response[streamlinev1.ListStreamsResponse], error) {
	log := service.log.With(zap.String("method", "ListStreams"))

	pageSize := request.Msg.GetPageSize()
	pageToken := request.Msg.GetPageToken()

	streams, nextPageToken, err := service.store.List(ctx, pageSize, pageToken)
	if err != nil {
		log.Error("failed to list streams", zap.Error(err))
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list streams: %w", err))
	}

	return connect.NewResponse(&streamlinev1.ListStreamsResponse{
		Streams:       streams,
		NextPageToken: nextPageToken,
	}), nil
}
