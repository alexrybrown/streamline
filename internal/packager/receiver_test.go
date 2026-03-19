package packager_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"go.uber.org/zap"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/gen/go/streamline/v1/streamlinev1connect"
	"github.com/alexrybrown/streamline/internal/packager"
)

// fakeStore is a hand-written fake for the segmentStore interface.
// It records all PutObject calls for assertions.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	putErr  error
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: make(map[string][]byte)}
}

func (store *fakeStore) PutObject(_ context.Context, key string, data io.Reader, _ int64) error {
	if store.putErr != nil {
		return store.putErr
	}
	content, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	store.mu.Lock()
	store.objects[key] = content
	store.mu.Unlock()
	return nil
}

func (store *fakeStore) GetObject(_ context.Context, key string) (io.ReadCloser, error) {
	store.mu.Lock()
	content, ok := store.objects[key]
	store.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("key not found: %s", key)
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func (store *fakeStore) put(key string, data []byte) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.objects[key] = data
}

func (store *fakeStore) get(key string) ([]byte, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	content, ok := store.objects[key]
	return content, ok
}

func (store *fakeStore) count() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return len(store.objects)
}

// newClientForReceiver starts an httptest server for the given Receiver and returns a client.
func newClientForReceiver(t *testing.T, receiver *packager.Receiver) streamlinev1connect.PackagerServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := streamlinev1connect.NewPackagerServiceHandler(receiver)
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(mux)
	server.Start()
	t.Cleanup(server.Close)
	return streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)
}

func newTestClient(t *testing.T, store *fakeStore) streamlinev1connect.PackagerServiceClient {
	t.Helper()
	receiver := packager.NewReceiver(packager.ReceiverConfig{
		Store: store,
		Log:   zap.NewNop(),
	})
	t.Cleanup(receiver.Stop)
	return newClientForReceiver(t, receiver)
}

func pushSegment(t *testing.T, client streamlinev1connect.PackagerServiceClient, streamID string, sequenceNumber int64, duration float64, data []byte) *connect.Response[streamlinev1.PushSegmentResponse] {
	t.Helper()
	return pushSegmentFull(t, client, streamID, sequenceNumber, duration, false, data)
}

func pushInitSegment(t *testing.T, client streamlinev1connect.PackagerServiceClient, streamID string, data []byte) *connect.Response[streamlinev1.PushSegmentResponse] {
	t.Helper()
	// Init segments use sequence number -1 and IsInitSegment=true per encoder convention.
	return pushSegmentFull(t, client, streamID, -1, 0, true, data)
}

func pushSegmentFull(t *testing.T, client streamlinev1connect.PackagerServiceClient, streamID string, sequenceNumber int64, duration float64, isInit bool, data []byte) *connect.Response[streamlinev1.PushSegmentResponse] {
	t.Helper()
	ctx := context.Background()
	stream := client.PushSegment(ctx)

	// Send metadata first.
	if err := stream.Send(&streamlinev1.PushSegmentRequest{
		Payload: &streamlinev1.PushSegmentRequest_Metadata{
			Metadata: &streamlinev1.SegmentMetadata{
				StreamId:        streamID,
				SequenceNumber:  sequenceNumber,
				DurationSeconds: duration,
				IsInitSegment:   isInit,
			},
		},
	}); err != nil {
		t.Fatalf("send metadata: %v", err)
	}

	// Send data in chunks (64KiB).
	const chunkSize = 64 * 1024
	for offset := 0; offset < len(data); offset += chunkSize {
		end := offset + chunkSize
		if end > len(data) {
			end = len(data)
		}
		if err := stream.Send(&streamlinev1.PushSegmentRequest{
			Payload: &streamlinev1.PushSegmentRequest_Chunk{
				Chunk: data[offset:end],
			},
		}); err != nil {
			t.Fatalf("send chunk at offset %d: %v", offset, err)
		}
	}

	response, err := stream.CloseAndReceive()
	if err != nil {
		t.Fatalf("close and receive: %v", err)
	}
	return response
}

func TestReceiver_AcceptsSegment(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	segmentData := []byte("fake fMP4 segment data for testing")
	response := pushSegment(t, client, "stream-1", 3, 6.0, segmentData)

	if response.Msg.BytesReceived != int64(len(segmentData)) {
		t.Errorf("expected %d bytes received, got %d", len(segmentData), response.Msg.BytesReceived)
	}

	content, ok := store.get("stream-1/segment_00003.m4s")
	if !ok {
		t.Fatal("segment not found in store at expected key")
	}
	if !bytes.Equal(content, segmentData) {
		t.Errorf("unexpected segment content: got %q, want %q", content, segmentData)
	}
}

func TestReceiver_InitSegmentWrittenToCorrectKey(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	initData := []byte("fake fMP4 init segment data")
	response := pushInitSegment(t, client, "stream-1", initData)

	if response.Msg.BytesReceived != int64(len(initData)) {
		t.Errorf("expected %d bytes received, got %d", len(initData), response.Msg.BytesReceived)
	}

	content, ok := store.get("stream-1/init.mp4")
	if !ok {
		t.Fatal("init segment not found in store at key stream-1/init.mp4")
	}
	if !bytes.Equal(content, initData) {
		t.Errorf("unexpected init segment content: got %q, want %q", content, initData)
	}
}

func TestReceiver_DeduplicatesSegment(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	segmentData := []byte("fake segment data")

	// Push same segment twice.
	pushSegment(t, client, "stream-1", 3, 6.0, segmentData)
	pushSegment(t, client, "stream-1", 3, 6.0, segmentData)

	// Only one object should exist in the store.
	if store.count() != 1 {
		t.Errorf("expected 1 object in store after dedup, got %d", store.count())
	}
}

func TestReceiver_DeduplicatesInitSegment(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	initData := []byte("init segment data")

	// Push same init segment twice.
	pushInitSegment(t, client, "stream-1", initData)
	pushInitSegment(t, client, "stream-1", initData)

	if store.count() != 1 {
		t.Errorf("expected 1 object in store after init dedup, got %d", store.count())
	}
}

func TestReceiver_RejectsMissingMetadata(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	// Send chunk without metadata first.
	stream := client.PushSegment(context.Background())
	err := stream.Send(&streamlinev1.PushSegmentRequest{
		Payload: &streamlinev1.PushSegmentRequest_Chunk{
			Chunk: []byte("data without metadata"),
		},
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	_, err = stream.CloseAndReceive()
	if err == nil {
		t.Fatal("expected error for missing metadata, got nil")
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("expected InvalidArgument, got %v", connect.CodeOf(err))
	}
}

func TestNewReceiver_PanicsOnNilStore(t *testing.T) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("expected panic for nil Store, but none occurred")
		}
		message, ok := recovered.(string)
		if !ok {
			t.Fatalf("expected string panic, got %T: %v", recovered, recovered)
		}
		const expectedMessage = "packager.ReceiverConfig: Store must not be nil"
		if message != expectedMessage {
			t.Errorf("unexpected panic message:\n  got:  %s\n  want: %s", message, expectedMessage)
		}
	}()

	packager.NewReceiver(packager.ReceiverConfig{
		Store: nil,
		Log:   zap.NewNop(),
	})
}

func TestNewReceiver_NilLogDefaultsToNop(t *testing.T) {
	store := newFakeStore()

	// Create a receiver with nil Log to exercise the default nop-logger path.
	receiver := packager.NewReceiver(packager.ReceiverConfig{
		Store: store,
		Log:   nil,
	})
	t.Cleanup(receiver.Stop)

	mux := http.NewServeMux()
	path, handler := streamlinev1connect.NewPackagerServiceHandler(receiver)
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(mux)
	server.Start()
	t.Cleanup(server.Close)
	client := streamlinev1connect.NewPackagerServiceClient(server.Client(), server.URL)

	// Verify the receiver works without a logger by pushing a segment.
	segmentData := []byte("data with nil log")
	response := pushSegment(t, client, "stream-nil-log", 1, 6.0, segmentData)

	if response.Msg.BytesReceived != int64(len(segmentData)) {
		t.Errorf("expected %d bytes received, got %d", len(segmentData), response.Msg.BytesReceived)
	}
}

func TestReceiver_EmptyStreamReturnsInvalidArgument(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	// Open the stream, send nothing, and close immediately.
	stream := client.PushSegment(context.Background())
	_, err := stream.CloseAndReceive()

	if err == nil {
		t.Fatal("expected error for empty stream, got nil")
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("expected CodeInvalidArgument, got %v", connect.CodeOf(err))
	}
}

func TestReceiver_CallsOnSegmentWritten(t *testing.T) {
	store := newFakeStore()

	var calledStreamID string
	var calledSegment packager.SegmentInfo
	callCount := 0

	receiver := packager.NewReceiver(packager.ReceiverConfig{
		Store: store,
		Log:   zap.NewNop(),
		OnSegmentWritten: func(streamID string, segment packager.SegmentInfo) {
			callCount++
			calledStreamID = streamID
			calledSegment = segment
		},
	})
	t.Cleanup(receiver.Stop)
	client := newClientForReceiver(t, receiver)

	segmentData := []byte("callback test data")
	pushSegment(t, client, "stream-cb", 7, 5.5, segmentData)

	if callCount != 1 {
		t.Fatalf("expected OnSegmentWritten called once, got %d", callCount)
	}
	if calledStreamID != "stream-cb" {
		t.Errorf("expected streamID %q, got %q", "stream-cb", calledStreamID)
	}
	if calledSegment.SequenceNumber != 7 {
		t.Errorf("expected sequence 7, got %d", calledSegment.SequenceNumber)
	}
	if calledSegment.DurationSeconds != 5.5 {
		t.Errorf("expected duration 5.5, got %f", calledSegment.DurationSeconds)
	}
	if calledSegment.Filename != "segment_00007.m4s" {
		t.Errorf("expected filename %q, got %q", "segment_00007.m4s", calledSegment.Filename)
	}
}

func TestReceiver_InitSegmentSkipsCallback(t *testing.T) {
	store := newFakeStore()
	callCount := 0

	receiver := packager.NewReceiver(packager.ReceiverConfig{
		Store: store,
		Log:   zap.NewNop(),
		OnSegmentWritten: func(_ string, _ packager.SegmentInfo) {
			callCount++
		},
	})
	t.Cleanup(receiver.Stop)
	client := newClientForReceiver(t, receiver)

	// Init segments should be written to the store but not trigger the callback.
	pushInitSegment(t, client, "stream-init-cb", []byte("init data"))

	if callCount != 0 {
		t.Errorf("expected OnSegmentWritten not called for init segment, got %d calls", callCount)
	}

	// Verify the init segment was still written to the store.
	_, ok := store.get("stream-init-cb/init.mp4")
	if !ok {
		t.Error("init segment not found in store despite callback skip")
	}
}

func TestReceiver_OnSegmentWrittenNotCalledForDuplicate(t *testing.T) {
	store := newFakeStore()

	callCount := 0
	receiver := packager.NewReceiver(packager.ReceiverConfig{
		Store: store,
		Log:   zap.NewNop(),
		OnSegmentWritten: func(streamID string, segment packager.SegmentInfo) {
			callCount++
		},
	})
	t.Cleanup(receiver.Stop)
	client := newClientForReceiver(t, receiver)

	segmentData := []byte("dedup callback test")

	// Push same segment twice.
	pushSegment(t, client, "stream-dedup", 1, 6.0, segmentData)
	pushSegment(t, client, "stream-dedup", 1, 6.0, segmentData)

	if callCount != 1 {
		t.Errorf("expected OnSegmentWritten called once (not for duplicate), got %d", callCount)
	}
}

func TestReceiver_LargeSegmentChunked(t *testing.T) {
	store := newFakeStore()
	client := newTestClient(t, store)

	// Create a segment larger than one chunk (64KiB).
	segmentData := make([]byte, 200*1024) // 200KiB
	for i := range segmentData {
		segmentData[i] = byte(i % 256)
	}

	response := pushSegment(t, client, "stream-1", 1, 6.0, segmentData)

	if response.Msg.BytesReceived != int64(len(segmentData)) {
		t.Errorf("expected %d bytes received, got %d", len(segmentData), response.Msg.BytesReceived)
	}

	content, ok := store.get("stream-1/segment_00001.m4s")
	if !ok {
		t.Fatal("segment not found in store")
	}
	if !bytes.Equal(content, segmentData) {
		t.Fatalf("segment content mismatch: expected %d bytes, got %d bytes", len(segmentData), len(content))
	}
}
