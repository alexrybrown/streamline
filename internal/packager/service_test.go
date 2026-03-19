package packager_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/gen/go/streamline/v1/streamlinev1connect"
	"github.com/alexrybrown/streamline/internal/packager"
)

// publishCall records a single call to spyPublisher.Publish.
type publishCall struct {
	Key   string
	Value []byte
}

// spyPublisher records Publish calls for test assertions.
type spyPublisher struct {
	mu    sync.Mutex
	calls []publishCall
}

func (spy *spyPublisher) Publish(_ context.Context, key string, value []byte) error {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	spy.calls = append(spy.calls, publishCall{Key: key, Value: value})
	return nil
}

func (spy *spyPublisher) Close() {}

func (spy *spyPublisher) publishCalls() []publishCall {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	result := make([]publishCall, len(spy.calls))
	copy(result, spy.calls)
	return result
}

// testServiceEnv holds the components created for a service integration test.
type testServiceEnv struct {
	Client    streamlinev1connect.PackagerServiceClient
	Service   *packager.Service
	Spy       *spyPublisher
	Store     *fakeStore
	OutputDir string
	ServerURL string
}

// newTestServiceEnv creates a Service backed by httptest.Server and returns all
// test components needed for assertions.
func newTestServiceEnv(t *testing.T) testServiceEnv {
	t.Helper()
	outputDir := t.TempDir()
	spy := &spyPublisher{}
	store := newFakeStore()

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          store,
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      spy,
	})
	t.Cleanup(service.Close)

	server := httptest.NewUnstartedServer(service.Handler())
	server.Start()
	t.Cleanup(server.Close)

	client := streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)
	return testServiceEnv{
		Client:    client,
		Service:   service,
		Spy:       spy,
		Store:     store,
		OutputDir: outputDir,
		ServerURL: server.URL,
	}
}

func TestService_SegmentPipelineUpdatesManifestAndPublishesEvent(t *testing.T) {
	env := newTestServiceEnv(t)

	segmentData := []byte("test segment content for pipeline")
	pushSegment(t, env.Client, "stream-1", 3, 6.0, segmentData)

	// Verify segment was written to object storage.
	content, ok := env.Store.get("stream-1/segment_00003.m4s")
	if !ok {
		t.Fatal("segment not found in store at expected key")
	}
	if string(content) != string(segmentData) {
		t.Errorf("segment content mismatch:\n  got:  %q\n  want: %q", string(content), string(segmentData))
	}

	// Verify manifest was written to the store.
	playlistRaw, ok := env.Store.get("stream-1/stream.m3u8")
	if !ok {
		t.Fatal("playlist not found in store")
	}
	playlist := string(playlistRaw)
	if !strings.Contains(playlist, "#EXTM3U") {
		t.Error("playlist missing #EXTM3U header")
	}
	if !strings.Contains(playlist, "segment_00003.m4s") {
		t.Error("playlist missing segment_00003.m4s entry")
	}
	if !strings.Contains(playlist, "#EXTINF:6.000,") {
		t.Errorf("playlist missing expected EXTINF entry, got:\n%s", playlist)
	}

	// Verify Kafka SegmentAvailable event was published.
	calls := env.Spy.publishCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 publish call, got %d", len(calls))
	}
	if calls[0].Key != "stream-1" {
		t.Errorf("expected publish key %q, got %q", "stream-1", calls[0].Key)
	}

	var event streamlinev1.SegmentAvailable
	if err := proto.Unmarshal(calls[0].Value, &event); err != nil {
		t.Fatalf("unmarshal SegmentAvailable: %v", err)
	}
	if event.StreamId != "stream-1" {
		t.Errorf("expected StreamId %q, got %q", "stream-1", event.StreamId)
	}
	if event.SequenceNumber != 3 {
		t.Errorf("expected SequenceNumber 3, got %d", event.SequenceNumber)
	}
	expectedPlaylistPath := "stream-1/stream.m3u8"
	if event.PlaylistPath != expectedPlaylistPath {
		t.Errorf("expected PlaylistPath %q, got %q", expectedPlaylistPath, event.PlaylistPath)
	}
	if event.Timestamp == nil {
		t.Error("expected non-nil Timestamp")
	}
}

func TestService_SegmentAndManifestWrittenToStore(t *testing.T) {
	// Verifies that after a successful PushSegment, both the segment data and
	// the updated HLS playlist are available in the object store at the expected keys.
	// HLS serving via HTTP is covered by Story 5.5 (S3 proxy handler).
	env := newTestServiceEnv(t)

	segmentData := []byte("hls content test segment")
	pushSegment(t, env.Client, "stream-1", 1, 6.0, segmentData)

	// Verify segment in store.
	segmentContent, ok := env.Store.get("stream-1/segment_00001.m4s")
	if !ok {
		t.Fatal("segment not found in store")
	}
	if string(segmentContent) != string(segmentData) {
		t.Errorf("segment content mismatch:\n  got:  %q\n  want: %q", string(segmentContent), string(segmentData))
	}

	// Verify playlist in store.
	playlistRaw, ok := env.Store.get("stream-1/stream.m3u8")
	if !ok {
		t.Fatal("playlist not found in store")
	}
	if !strings.Contains(string(playlistRaw), "#EXTM3U") {
		t.Errorf("expected HLS playlist content, got:\n%s", string(playlistRaw))
	}
	if !strings.Contains(string(playlistRaw), "segment_00001.m4s") {
		t.Errorf("expected segment entry in playlist, got:\n%s", string(playlistRaw))
	}
}

// failingPublisher returns a configured error from Publish. It records calls
// so tests can verify the method was actually invoked.
type failingPublisher struct {
	mu        sync.Mutex
	calls     []publishCall
	publishFn func(ctx context.Context, key string, value []byte) error
}

func newFailingPublisher(err error) *failingPublisher {
	return &failingPublisher{
		publishFn: func(_ context.Context, _ string, _ []byte) error {
			return err
		},
	}
}

func (publisher *failingPublisher) Publish(ctx context.Context, key string, value []byte) error {
	publisher.mu.Lock()
	publisher.calls = append(publisher.calls, publishCall{Key: key, Value: value})
	publisher.mu.Unlock()
	return publisher.publishFn(ctx, key, value)
}

func (publisher *failingPublisher) Close() {}

func (publisher *failingPublisher) publishCalls() []publishCall {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	result := make([]publishCall, len(publisher.calls))
	copy(result, publisher.calls)
	return result
}

// failOnPlaylistStore is a fakeStore that succeeds for segment writes but
// returns an error when asked to write a playlist (.m3u8) key.
type failOnPlaylistStore struct {
	*fakeStore
}

func (store *failOnPlaylistStore) PutObject(ctx context.Context, key string, data io.Reader, size int64) error {
	if strings.HasSuffix(key, ".m3u8") {
		return errors.New("injected playlist write failure")
	}
	return store.fakeStore.PutObject(ctx, key, data, size)
}

func TestService_OnSegmentWritten_ManifestFailureSkipsPublish(t *testing.T) {
	outputDir := t.TempDir()
	spy := &spyPublisher{}
	store := &failOnPlaylistStore{fakeStore: newFakeStore()}

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          store,
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      spy,
	})
	t.Cleanup(service.Close)

	server := httptest.NewUnstartedServer(service.Handler())
	server.Start()
	t.Cleanup(server.Close)

	client := streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)

	// Push a segment. The receiver writes to the store, then onSegmentWritten fires.
	// The manifest generator tries to write the playlist but the store returns an error.
	pushSegment(t, client, "stream-manifest-fail", 1, 6.0, []byte("segment"))

	// Verify no Kafka event was published because manifest update failed.
	calls := spy.publishCalls()
	if len(calls) != 0 {
		t.Errorf("expected 0 publish calls after manifest failure, got %d", len(calls))
	}
}

func TestService_OnSegmentWritten_PublishFailureStillWritesSegmentAndManifest(t *testing.T) {
	outputDir := t.TempDir()
	publisher := newFailingPublisher(errors.New("kafka broker unavailable"))
	store := newFakeStore()

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          store,
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      publisher,
	})
	t.Cleanup(service.Close)

	server := httptest.NewUnstartedServer(service.Handler())
	server.Start()
	t.Cleanup(server.Close)

	client := streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)

	segmentData := []byte("segment with publish failure")
	pushSegment(t, client, "stream-pub-fail", 1, 6.0, segmentData)

	// Verify the segment was still written to object storage.
	content, ok := store.get("stream-pub-fail/segment_00001.m4s")
	if !ok {
		t.Fatal("segment not found in store")
	}
	if string(content) != string(segmentData) {
		t.Errorf("segment content mismatch:\n  got:  %q\n  want: %q", string(content), string(segmentData))
	}

	// Verify the manifest was still updated in the store (manifest write happens before publish).
	playlistRaw, ok := store.get("stream-pub-fail/stream.m3u8")
	if !ok {
		t.Fatal("playlist not found in store")
	}
	if !strings.Contains(string(playlistRaw), "segment_00001.m4s") {
		t.Errorf("playlist missing segment entry, got:\n%s", string(playlistRaw))
	}

	// Verify Publish was called (even though it failed).
	calls := publisher.publishCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 publish call, got %d", len(calls))
	}
}

func TestService_WithCORS_PreflightReturnsHeaders(t *testing.T) {
	outputDir := t.TempDir()
	spy := &spyPublisher{}

	allowedOrigin := "http://localhost:3000"
	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          newFakeStore(),
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      spy,
		AllowedOrigins: []string{allowedOrigin},
	})
	t.Cleanup(service.Close)

	server := httptest.NewUnstartedServer(service.Handler())
	server.Start()
	t.Cleanup(server.Close)

	// Send a CORS preflight OPTIONS request to the ConnectRPC endpoint.
	connectEndpoint := server.URL + "/streamline.v1.PackagerService/PushSegment"
	request, err := http.NewRequest(http.MethodOptions, connectEndpoint, nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	request.Header.Set("Origin", allowedOrigin)
	request.Header.Set("Access-Control-Request-Method", "POST")
	// The Fetch standard guarantees that browsers send header names lowercased
	// and sorted lexicographically in CORS preflight requests.
	request.Header.Set("Access-Control-Request-Headers", "connect-protocol-version,content-type")

	// Use a plain http.Client rather than server.Client() to avoid any
	// transport-level header stripping.
	httpClient := &http.Client{}
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatalf("send preflight: %v", err)
	}
	defer func() { _ = response.Body.Close() }()

	// Verify CORS headers are present in the response.
	accessControlOrigin := response.Header.Get("Access-Control-Allow-Origin")
	if accessControlOrigin != allowedOrigin {
		t.Errorf("expected Access-Control-Allow-Origin %q, got %q", allowedOrigin, accessControlOrigin)
	}

	accessControlMethods := response.Header.Get("Access-Control-Allow-Methods")
	if accessControlMethods == "" {
		t.Error("expected non-empty Access-Control-Allow-Methods header")
	}

	accessControlHeaders := response.Header.Get("Access-Control-Allow-Headers")
	if accessControlHeaders == "" {
		t.Error("expected non-empty Access-Control-Allow-Headers header")
	}
}

func TestNewService_NilLogDefaultsToNop(t *testing.T) {
	outputDir := t.TempDir()
	spy := &spyPublisher{}

	// NewService with nil Log should not panic and should work normally.
	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          newFakeStore(),
		TargetDuration: 6,
		WindowSize:     5,
		Log:            nil,
		Publisher:      spy,
	})
	t.Cleanup(service.Close)

	server := httptest.NewUnstartedServer(service.Handler())
	server.Start()
	t.Cleanup(server.Close)

	client := streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)

	segmentData := []byte("nil log test")
	pushSegment(t, client, "stream-nil-log", 1, 6.0, segmentData)

	calls := spy.publishCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 publish call, got %d", len(calls))
	}
}

func TestService_Run_GracefulShutdown(t *testing.T) {
	outputDir := t.TempDir()
	spy := &spyPublisher{}

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          newFakeStore(),
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      spy,
	})
	t.Cleanup(service.Close)

	ctx, cancel := context.WithCancel(context.Background())

	// Run in a goroutine since it blocks until context cancellation.
	errChan := make(chan error, 1)
	go func() {
		errChan <- service.Run(ctx, "127.0.0.1:0")
	}()

	// Give the server a moment to start, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errChan:
		if err != nil {
			t.Errorf("expected nil error from graceful shutdown, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return within 5 seconds after context cancellation")
	}
}

func TestService_Run_ServerErrorReturned(t *testing.T) {
	outputDir := t.TempDir()
	spy := &spyPublisher{}

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		Store:          newFakeStore(),
		TargetDuration: 6,
		WindowSize:     5,
		Log:            zap.NewNop(),
		Publisher:      spy,
	})
	t.Cleanup(service.Close)

	// Bind a listener to grab a port, then try to Run on the same port.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind listener: %v", err)
	}
	address := listener.Addr().String()
	defer func() { _ = listener.Close() }()

	// Run blocks on <-ctx.Done() even when the server fails to bind,
	// so cancel the context shortly after to unblock it.
	ctx, cancel := context.WithCancel(context.Background())

	errChan := make(chan error, 1)
	go func() {
		errChan <- service.Run(ctx, address)
	}()

	// Give the server goroutine time to fail, then cancel the context.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-errChan:
		if err == nil {
			t.Fatal("expected error for address already in use, got nil")
		}
		if !strings.Contains(err.Error(), "HTTP server error") {
			t.Errorf("unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return within 5 seconds")
	}
}

func TestNewService_PanicsOnInvalidConfig(t *testing.T) {
	tests := []struct {
		name            string
		config          packager.ServiceConfig
		expectedMessage string
	}{
		{
			name: "empty OutputDir",
			config: packager.ServiceConfig{
				OutputDir:      "",
				Store:          newFakeStore(),
				TargetDuration: 6,
				WindowSize:     5,
				Publisher:      &spyPublisher{},
			},
			expectedMessage: "packager.ServiceConfig: OutputDir must not be empty",
		},
		{
			name: "nil Store",
			config: packager.ServiceConfig{
				OutputDir:      "/tmp/test",
				Store:          nil,
				TargetDuration: 6,
				WindowSize:     5,
				Publisher:      &spyPublisher{},
			},
			expectedMessage: "packager.ServiceConfig: Store must not be nil",
		},
		{
			name: "nil Publisher",
			config: packager.ServiceConfig{
				OutputDir:      "/tmp/test",
				Store:          newFakeStore(),
				TargetDuration: 6,
				WindowSize:     5,
				Publisher:      nil,
			},
			expectedMessage: "packager.ServiceConfig: Publisher must not be nil",
		},
		{
			name: "zero TargetDuration",
			config: packager.ServiceConfig{
				OutputDir:      "/tmp/test",
				Store:          newFakeStore(),
				TargetDuration: 0,
				WindowSize:     5,
				Publisher:      &spyPublisher{},
			},
			expectedMessage: "packager.ServiceConfig: TargetDuration must be positive",
		},
		{
			name: "zero WindowSize",
			config: packager.ServiceConfig{
				OutputDir:      "/tmp/test",
				Store:          newFakeStore(),
				TargetDuration: 6,
				WindowSize:     0,
				Publisher:      &spyPublisher{},
			},
			expectedMessage: "packager.ServiceConfig: WindowSize must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				recovered := recover()
				if recovered == nil {
					t.Fatal("expected panic, but none occurred")
				}
				message, ok := recovered.(string)
				if !ok {
					t.Fatalf("expected string panic, got %T: %v", recovered, recovered)
				}
				if message != tt.expectedMessage {
					t.Errorf("unexpected panic message:\n  got:  %s\n  want: %s", message, tt.expectedMessage)
				}
			}()

			packager.NewService(tt.config)
		})
	}
}
