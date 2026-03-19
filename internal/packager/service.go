package packager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	connectcors "connectrpc.com/cors"
	"connectrpc.com/grpcreflect"
	"github.com/rs/cors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/gen/go/streamline/v1/streamlinev1connect"
)

const (
	// hlsServePath is the URL path prefix for serving HLS content.
	hlsServePath = "/hls/"

	// kafkaPublishTimeout is the maximum time allowed for publishing
	// a single event to Kafka. Prevents indefinite blocking on broker issues.
	kafkaPublishTimeout = 5 * time.Second

	// httpShutdownTimeout is the maximum time to wait for in-flight HTTP
	// requests to complete during graceful shutdown.
	httpShutdownTimeout = 10 * time.Second

	// manifestWriteTimeout is the maximum time allowed for writing a manifest
	// to object storage. Prevents indefinite blocking on store issues.
	manifestWriteTimeout = 5 * time.Second

	// corsMaxAgeSeconds is the max age for CORS preflight cache.
	// 2 hours balances reducing preflight requests with allowing config changes.
	corsMaxAgeSeconds = 7200

	// hlsGetObjectTimeout is the maximum time allowed for reading an object
	// from the store when serving HLS content over HTTP.
	hlsGetObjectTimeout = 5 * time.Second

	// contentTypeManifest is the MIME type for HLS playlists per Apple's HLS spec.
	contentTypeManifest = "application/vnd.apple.mpegurl"
	// contentTypeMP4 is the MIME type for MP4 init segments.
	contentTypeMP4 = "video/mp4"
	// contentTypeM4S is the MIME type for CMAF/fMP4 media segments (ISO BMFF).
	contentTypeM4S = "video/iso.segment"

	// cacheControlManifest prevents caching of live playlists that change every segment.
	cacheControlManifest = "no-cache, no-store"
	// cacheControlInitSegment allows long caching since init segments rarely change.
	// 86400 seconds = 24 hours.
	cacheControlInitSegment = "max-age=86400"
	// cacheControlMediaSegment allows moderate caching since segments are immutable once written.
	// 3600 seconds = 1 hour.
	cacheControlMediaSegment = "max-age=3600"
)

// hlsExtension classifies file extensions for HLS content types and caching.
type hlsExtension string

const (
	hlsExtensionManifest hlsExtension = ".m3u8"
	hlsExtensionInit     hlsExtension = ".mp4"
	hlsExtensionMedia    hlsExtension = ".m4s"
)

// ServiceConfig holds configuration for the packager Service.
type ServiceConfig struct {
	// OutputDir is the base directory for local segment processing.
	// HLS content is served from the object store, not the filesystem.
	OutputDir string
	// Store is the object storage backend for segment and manifest writes.
	Store segmentStore
	// TargetDuration is the EXT-X-TARGETDURATION value in seconds.
	TargetDuration int
	// WindowSize is the maximum number of segments in the sliding window playlist.
	WindowSize int
	// Log is the parent logger. Nil defaults to a no-op logger.
	Log *zap.Logger
	// Publisher is the Kafka publisher for SegmentAvailable events.
	Publisher publisher
	// AllowedOrigins is the list of allowed CORS origins for browser clients.
	// An empty slice disables CORS (no Access-Control headers are sent).
	AllowedOrigins []string
}

// Service is the packager ConnectRPC service. It wires together the segment
// receiver, manifest generator, Kafka publisher, and HLS file server.
// Service implements PackagerServiceHandler.
type Service struct {
	receiver       *Receiver
	manifest       *ManifestGenerator
	publisher      publisher
	store          segmentStore
	log            *zap.Logger
	allowedOrigins []string
}

// Compile-time assertion that Service implements PackagerServiceHandler.
var _ streamlinev1connect.PackagerServiceHandler = (*Service)(nil)

// NewService creates a new packager Service. It panics if required config
// fields are missing or invalid.
func NewService(cfg ServiceConfig) *Service {
	if cfg.OutputDir == "" {
		panic("packager.ServiceConfig: OutputDir must not be empty")
	}
	if cfg.Store == nil {
		panic("packager.ServiceConfig: Store must not be nil")
	}
	if cfg.Publisher == nil {
		panic("packager.ServiceConfig: Publisher must not be nil")
	}
	if cfg.TargetDuration <= 0 {
		panic("packager.ServiceConfig: TargetDuration must be positive")
	}
	if cfg.WindowSize <= 0 {
		panic("packager.ServiceConfig: WindowSize must be positive")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}

	log := cfg.Log.Named("service")

	manifest := NewManifestGenerator(ManifestGeneratorConfig{
		Store:          cfg.Store,
		TargetDuration: cfg.TargetDuration,
		WindowSize:     cfg.WindowSize,
		Log:            cfg.Log,
	})

	service := &Service{
		manifest:       manifest,
		publisher:      cfg.Publisher,
		store:          cfg.Store,
		log:            log,
		allowedOrigins: cfg.AllowedOrigins,
	}

	service.receiver = NewReceiver(ReceiverConfig{
		Store:            cfg.Store,
		Log:              cfg.Log,
		OnSegmentWritten: service.onSegmentWritten,
	})

	return service
}

// PushSegment implements PackagerServiceHandler by delegating to the receiver.
func (service *Service) PushSegment(ctx context.Context, stream *connect.ClientStream[streamlinev1.PushSegmentRequest]) (*connect.Response[streamlinev1.PushSegmentResponse], error) {
	return service.receiver.PushSegment(ctx, stream)
}

// ResetStream clears all stream-specific state (dedup entries and manifest
// segment window) so the stream can be restarted with fresh sequence numbers.
func (service *Service) ResetStream(streamID string) {
	service.receiver.ResetStream(streamID)
	service.manifest.ResetStream(streamID)

	service.log.Info("stream state reset",
		zap.String("method", "ResetStream"),
		zap.String("streamID", streamID),
	)
}

// onSegmentWritten is the callback invoked after the receiver writes a segment.
// It updates the HLS manifest and publishes a SegmentAvailable event to Kafka
// concurrently. Both operations are independent and must complete before the
// callback returns. Errors are logged but do not prevent the other operation.
func (service *Service) onSegmentWritten(streamID string, segment SegmentInfo) {
	log := service.log.With(
		zap.String("method", "onSegmentWritten"),
		zap.String("streamID", streamID),
		zap.Int64("sequenceNumber", segment.SequenceNumber),
	)

	// Marshal the Kafka event synchronously — it's CPU-only and fast.
	playlistPath := streamID + "/" + playlistFilename

	event := &streamlinev1.SegmentAvailable{
		StreamId:       streamID,
		SequenceNumber: segment.SequenceNumber,
		PlaylistPath:   playlistPath,
		Timestamp:      timestamppb.Now(),
	}

	eventBytes, err := proto.Marshal(event)
	if err != nil {
		log.Error("failed to marshal SegmentAvailable event", zap.Error(err))
		return
	}

	// Run manifest update and Kafka publish concurrently. Both use
	// context.Background() because this callback must complete even if the
	// client disconnects — the segment is already stored.
	var waitGroup sync.WaitGroup
	waitGroup.Add(2) //nolint:mnd // two concurrent operations: manifest + publish

	go func() {
		defer waitGroup.Done()
		manifestCtx, manifestCancel := context.WithTimeout(context.Background(), manifestWriteTimeout)
		defer manifestCancel()

		if manifestErr := service.manifest.AddSegment(manifestCtx, streamID, segment); manifestErr != nil {
			log.Error("failed to update manifest", zap.Error(manifestErr))
		}
	}()

	go func() {
		defer waitGroup.Done()
		publishCtx, publishCancel := context.WithTimeout(context.Background(), kafkaPublishTimeout)
		defer publishCancel()

		if publishErr := service.publisher.Publish(publishCtx, streamID, eventBytes); publishErr != nil {
			log.Error("failed to publish SegmentAvailable event", zap.Error(publishErr))
			return
		}
		log.Info("segment available event published")
	}()

	waitGroup.Wait()
}

// Handler returns an HTTP handler that serves the ConnectRPC packager service,
// gRPC server reflection (v1 and v1alpha), HLS proxy (from object store), and CORS middleware.
func (service *Service) Handler() http.Handler {
	mux := http.NewServeMux()

	connectPath, connectHandler := streamlinev1connect.NewPackagerServiceHandler(service)
	mux.Handle(connectPath, connectHandler)

	// Mount gRPC server reflection for tooling like grpcurl and buf curl.
	// Both v1 and v1alpha are needed because many tools still use v1alpha.
	reflector := grpcreflect.NewStaticReflector(streamlinev1connect.PackagerServiceName)
	reflectPathV1, reflectHandlerV1 := grpcreflect.NewHandlerV1(reflector)
	mux.Handle(reflectPathV1, reflectHandlerV1)
	reflectPathV1Alpha, reflectHandlerV1Alpha := grpcreflect.NewHandlerV1Alpha(reflector)
	mux.Handle(reflectPathV1Alpha, reflectHandlerV1Alpha)

	mux.Handle(hlsServePath, http.HandlerFunc(service.serveHLS))

	return service.withCORS(mux)
}

// serveHLS proxies HLS content from the object store. It parses the stream ID
// and filename from the URL path, reads the object, and sets Content-Type and
// Cache-Control headers based on the file extension.
func (service *Service) serveHLS(w http.ResponseWriter, request *http.Request) {
	log := service.log.With(zap.String("method", "serveHLS"))

	// Strip the "/hls/" prefix and parse "streamID/filename".
	relativePath := strings.TrimPrefix(request.URL.Path, hlsServePath)
	streamID, filename := path.Split(relativePath)
	streamID = strings.TrimSuffix(streamID, "/")

	if streamID == "" || filename == "" {
		http.Error(w, "bad request: path must be /hls/{streamID}/{filename}", http.StatusBadRequest)
		return
	}

	objectKey := streamID + "/" + filename
	extension := hlsExtension(path.Ext(filename))

	// Reject unsupported file extensions before hitting the store.
	var contentType, cacheControl string
	switch extension {
	case hlsExtensionManifest:
		contentType = contentTypeManifest
		cacheControl = cacheControlManifest
	case hlsExtensionInit:
		contentType = contentTypeMP4
		cacheControl = cacheControlInitSegment
	case hlsExtensionMedia:
		contentType = contentTypeM4S
		cacheControl = cacheControlMediaSegment
	default:
		http.Error(w, "bad request: unsupported file extension", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(request.Context(), hlsGetObjectTimeout)
	defer cancel()

	reader, err := service.store.GetObject(ctx, objectKey)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			log.Error("store request failed",
				zap.String("key", objectKey),
				zap.Error(err),
			)
			http.Error(w, "bad gateway: upstream store timeout", http.StatusBadGateway)
			return
		}
		log.Debug("object not found",
			zap.String("key", objectKey),
			zap.Error(err),
		)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)

	if _, err := io.Copy(w, reader); err != nil {
		log.Error("failed to write response body",
			zap.String("key", objectKey),
			zap.Error(err),
		)
	}
}

// withCORS wraps an HTTP handler with CORS middleware configured for ConnectRPC
// browser clients. If no AllowedOrigins are configured, the handler is returned
// unchanged.
func (service *Service) withCORS(handler http.Handler) http.Handler {
	if len(service.allowedOrigins) == 0 {
		return handler
	}
	middleware := cors.New(cors.Options{
		AllowedOrigins: service.allowedOrigins,
		AllowedMethods: connectcors.AllowedMethods(),
		AllowedHeaders: connectcors.AllowedHeaders(),
		ExposedHeaders: connectcors.ExposedHeaders(),
		MaxAge:         corsMaxAgeSeconds,
	})
	return middleware.Handler(handler)
}

// Run starts the HTTP server with h2c (HTTP/2 cleartext) support and blocks
// until the context is cancelled. It performs graceful shutdown when the
// context is done. h2c is required for gRPC clients connecting without TLS.
func (service *Service) Run(ctx context.Context, address string) error {
	log := service.log.With(zap.String("method", "Run"))

	// Enable both HTTP/1.1 and unencrypted HTTP/2 (h2c) so the server can
	// accept gRPC clients (which require HTTP/2) without TLS, as well as
	// regular HTTP/1.1 clients for HLS content and Connect protocol requests.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	server := &http.Server{
		Addr:              address,
		Handler:           service.Handler(),
		Protocols:         protocols,
		ReadHeaderTimeout: httpShutdownTimeout,
	}

	errChan := make(chan error, 1)
	go func() {
		log.Info("starting HTTP server", zap.String("address", address))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errChan <- fmt.Errorf("HTTP server error: %w", err)
		}
		close(errChan)
	}()

	<-ctx.Done()
	log.Info("shutting down HTTP server")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("HTTP server shutdown: %w", err)
	}

	// Check if the server returned an error before context cancellation.
	if err := <-errChan; err != nil {
		return err
	}

	return nil
}

// Close releases resources held by the service, including the Kafka publisher
// and the receiver's background eviction goroutine.
func (service *Service) Close() {
	service.receiver.Stop()
	service.publisher.Close()
}
