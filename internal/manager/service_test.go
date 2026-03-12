package manager_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/internal/manager"
)

// fakeStore is a hand-written test double that implements manager.StreamStore
// using an in-memory map.
type fakeStore struct {
	mu        sync.Mutex
	idCounter int
	streams   map[string]*streamlinev1.Stream
}

var _ manager.StreamStore = (*fakeStore)(nil)

func newFakeStore() *fakeStore {
	return &fakeStore{
		streams: make(map[string]*streamlinev1.Stream),
	}
}

func (store *fakeStore) Create(_ context.Context, stream *streamlinev1.Stream) (*streamlinev1.Stream, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.idCounter++
	created := &streamlinev1.Stream{
		Id:              fmt.Sprintf("fake-id-%d", store.idCounter),
		SourceUri:       stream.GetSourceUri(),
		State:           streamlinev1.StreamState_STREAM_STATE_PROVISIONING,
		EncodingProfile: stream.GetEncodingProfile(),
	}

	store.streams[created.GetId()] = created

	return created, nil
}

func (store *fakeStore) Get(_ context.Context, streamID string) (*streamlinev1.Stream, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	stream, exists := store.streams[streamID]
	if !exists {
		return nil, manager.ErrStreamNotFound
	}

	return stream, nil
}

func (store *fakeStore) UpdateState(_ context.Context, streamID string, state streamlinev1.StreamState) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	stream, exists := store.streams[streamID]
	if !exists {
		return manager.ErrStreamNotFound
	}

	stream.State = state

	return nil
}

func (store *fakeStore) FindBySourceURI(_ context.Context, sourceURI string) (*streamlinev1.Stream, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	for _, stream := range store.streams {
		if stream.GetSourceUri() == sourceURI {
			return stream, nil
		}
	}

	return nil, nil
}

func TestService_StartStream(t *testing.T) {
	tests := []struct {
		name            string
		seedSourceURI   string
		requestURI      string
		expectNewStream bool
	}{
		{
			name:            "creates new stream",
			requestURI:      "rtmp://localhost:1935/live/new-stream",
			expectNewStream: true,
		},
		{
			name:          "idempotent for same source URI",
			seedSourceURI: "rtmp://localhost:1935/live/existing",
			requestURI:    "rtmp://localhost:1935/live/existing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			service := manager.NewService(manager.ServiceConfig{
				Store: store,
			})

			ctx := context.Background()

			// Seed an existing stream if specified.
			if tt.seedSourceURI != "" {
				seedRequest := connect.NewRequest(&streamlinev1.StartStreamRequest{
					SourceUri: tt.seedSourceURI,
				})
				_, err := service.StartStream(ctx, seedRequest)
				require.NoError(t, err)
			}

			request := connect.NewRequest(&streamlinev1.StartStreamRequest{
				SourceUri: tt.requestURI,
			})

			response, err := service.StartStream(ctx, request)
			require.NoError(t, err)

			stream := response.Msg.GetStream()
			assert.NotEmpty(t, stream.GetId(), "stream ID should not be empty")
			assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_PROVISIONING, stream.GetState())

			if !tt.expectNewStream {
				// For idempotent case, calling again should return the same ID.
				secondResponse, err := service.StartStream(ctx, request)
				require.NoError(t, err)
				assert.Equal(t, stream.GetId(), secondResponse.Msg.GetStream().GetId(),
					"idempotent call should return same stream ID")
			}
		})
	}
}

func TestService_StopStream(t *testing.T) {
	tests := []struct {
		name        string
		setupStream bool
		streamID    string
		expectCode  connect.Code
	}{
		{
			name:        "stops running stream",
			setupStream: true,
		},
		{
			name:       "not found",
			streamID:   "nonexistent-id",
			expectCode: connect.CodeNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			service := manager.NewService(manager.ServiceConfig{
				Store: store,
			})

			ctx := context.Background()

			targetID := tt.streamID
			if tt.setupStream {
				startRequest := connect.NewRequest(&streamlinev1.StartStreamRequest{
					SourceUri: "rtmp://localhost:1935/live/stop-test",
				})
				startResponse, err := service.StartStream(ctx, startRequest)
				require.NoError(t, err)
				targetID = startResponse.Msg.GetStream().GetId()
			}

			request := connect.NewRequest(&streamlinev1.StopStreamRequest{
				StreamId: targetID,
			})

			response, err := service.StopStream(ctx, request)

			if tt.expectCode != 0 {
				require.Error(t, err)
				var connectErr *connect.Error
				require.ErrorAs(t, err, &connectErr)
				assert.Equal(t, tt.expectCode, connectErr.Code())
				return
			}

			require.NoError(t, err)
			assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_STOPPED, response.Msg.GetStream().GetState())
		})
	}
}

func TestService_RestartStream(t *testing.T) {
	tests := []struct {
		name        string
		setupStream bool
		streamID    string
		expectCode  connect.Code
	}{
		{
			name:        "restarts existing stream",
			setupStream: true,
		},
		{
			name:       "not found",
			streamID:   "nonexistent-id",
			expectCode: connect.CodeNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			service := manager.NewService(manager.ServiceConfig{
				Store: store,
			})

			ctx := context.Background()

			targetID := tt.streamID
			if tt.setupStream {
				startRequest := connect.NewRequest(&streamlinev1.StartStreamRequest{
					SourceUri: "rtmp://localhost:1935/live/restart-test",
				})
				startResponse, err := service.StartStream(ctx, startRequest)
				require.NoError(t, err)
				targetID = startResponse.Msg.GetStream().GetId()
			}

			request := connect.NewRequest(&streamlinev1.RestartStreamRequest{
				StreamId: targetID,
			})

			response, err := service.RestartStream(ctx, request)

			if tt.expectCode != 0 {
				require.Error(t, err)
				var connectErr *connect.Error
				require.ErrorAs(t, err, &connectErr)
				assert.Equal(t, tt.expectCode, connectErr.Code())
				return
			}

			require.NoError(t, err)
			assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_PROVISIONING, response.Msg.GetStream().GetState())
		})
	}
}

// fakePipeline is a test double that records Start/Stop calls.
type fakePipeline struct {
	started  map[string]bool
	stopped  map[string]bool
	startErr error
	stopErr  error
}

var _ manager.Pipeline = (*fakePipeline)(nil)

func newFakePipeline() *fakePipeline {
	return &fakePipeline{
		started: make(map[string]bool),
		stopped: make(map[string]bool),
	}
}

func (pipeline *fakePipeline) Start(_ context.Context, streamID string, _ *streamlinev1.EncodingProfile) error {
	if pipeline.startErr != nil {
		return pipeline.startErr
	}
	pipeline.started[streamID] = true
	return nil
}

func (pipeline *fakePipeline) Stop(streamID string) error {
	if pipeline.stopErr != nil {
		return pipeline.stopErr
	}
	pipeline.stopped[streamID] = true
	return nil
}

func TestService_StartStream_Pipeline(t *testing.T) {
	tests := []struct {
		name          string
		startErr      error
		expectState   streamlinev1.StreamState
		expectCode    connect.Code
		expectStarted bool
	}{
		{
			name:          "starts pipeline and transitions to ACTIVE",
			expectState:   streamlinev1.StreamState_STREAM_STATE_ACTIVE,
			expectStarted: true,
		},
		{
			name:       "pipeline start failure returns internal error",
			startErr:   errors.New("ffmpeg not found"),
			expectCode: connect.CodeInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			pipeline := newFakePipeline()
			pipeline.startErr = tt.startErr

			service := manager.NewService(manager.ServiceConfig{
				Store:    store,
				Pipeline: pipeline,
			})

			ctx := context.Background()
			request := connect.NewRequest(&streamlinev1.StartStreamRequest{
				SourceUri: "rtmp://localhost:1935/live/pipeline-test",
				EncodingProfile: &streamlinev1.EncodingProfile{
					Codec:            "libx264",
					Width:            1920,
					Height:           1080,
					BitrateKbps:      4000,
					Framerate:        30,
					SegmentDurationS: 6,
				},
			})

			response, err := service.StartStream(ctx, request)

			if tt.expectCode != 0 {
				require.Error(t, err)
				assert.Equal(t, tt.expectCode, connect.CodeOf(err))
				return
			}

			require.NoError(t, err)
			stream := response.Msg.GetStream()
			assert.Equal(t, tt.expectState, stream.GetState())
			assert.True(t, pipeline.started[stream.GetId()], "pipeline.Start should have been called")
		})
	}
}

func TestService_StopStream_Pipeline(t *testing.T) {
	tests := []struct {
		name          string
		stopErr       error
		expectCode    connect.Code
		expectStopped bool
	}{
		{
			name:          "stops pipeline and transitions to STOPPED",
			expectStopped: true,
		},
		{
			name:       "pipeline stop failure returns internal error",
			stopErr:    errors.New("process already dead"),
			expectCode: connect.CodeInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			pipeline := newFakePipeline()
			pipeline.stopErr = tt.stopErr

			service := manager.NewService(manager.ServiceConfig{
				Store:    store,
				Pipeline: pipeline,
			})

			ctx := context.Background()

			// Start a stream first.
			startResponse, err := service.StartStream(ctx, connect.NewRequest(&streamlinev1.StartStreamRequest{
				SourceUri: "rtmp://localhost:1935/live/stop-pipeline-test",
				EncodingProfile: &streamlinev1.EncodingProfile{
					Codec: "libx264", Width: 1920, Height: 1080,
					BitrateKbps: 4000, Framerate: 30, SegmentDurationS: 6,
				},
			}))
			require.NoError(t, err)
			streamID := startResponse.Msg.GetStream().GetId()

			// Stop the stream.
			response, err := service.StopStream(ctx, connect.NewRequest(&streamlinev1.StopStreamRequest{
				StreamId: streamID,
			}))

			if tt.expectCode != 0 {
				require.Error(t, err)
				assert.Equal(t, tt.expectCode, connect.CodeOf(err))
				return
			}

			require.NoError(t, err)
			assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_STOPPED, response.Msg.GetStream().GetState())
			assert.True(t, pipeline.stopped[streamID], "pipeline.Stop should have been called")
		})
	}
}

// spyPublisher records messages published through it.
type spyPublisher struct {
	mu       sync.Mutex
	messages []publishedMessage
}

type publishedMessage struct {
	key   string
	value []byte
}

var _ manager.Publisher = (*spyPublisher)(nil)

func (publisher *spyPublisher) Publish(_ context.Context, key string, value []byte) error {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	publisher.messages = append(publisher.messages, publishedMessage{key: key, value: value})
	return nil
}

func (publisher *spyPublisher) Close() {}

func (publisher *spyPublisher) getMessages() []publishedMessage {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	result := make([]publishedMessage, len(publisher.messages))
	copy(result, publisher.messages)
	return result
}

func (publisher *spyPublisher) clear() {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	publisher.messages = nil
}

func TestService_StartStream_PublishesEvent(t *testing.T) {
	store := newFakeStore()
	pipeline := newFakePipeline()
	pub := &spyPublisher{}

	service := manager.NewService(manager.ServiceConfig{
		Store:     store,
		Pipeline:  pipeline,
		Publisher: pub,
	})

	ctx := context.Background()
	response, err := service.StartStream(ctx, connect.NewRequest(&streamlinev1.StartStreamRequest{
		SourceUri: "rtmp://localhost:1935/live/event-test",
		EncodingProfile: &streamlinev1.EncodingProfile{
			Codec: "libx264", Width: 1920, Height: 1080,
			BitrateKbps: 4000, Framerate: 30, SegmentDurationS: 6,
		},
	}))
	require.NoError(t, err)

	streamID := response.Msg.GetStream().GetId()
	messages := pub.getMessages()
	require.Len(t, messages, 1, "should publish one StreamStateChanged event")
	assert.Equal(t, streamID, messages[0].key)

	var event streamlinev1.StreamStateChanged
	require.NoError(t, proto.Unmarshal(messages[0].value, &event))
	assert.Equal(t, streamID, event.GetStreamId())
	assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_PROVISIONING, event.GetPreviousState())
	assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_ACTIVE, event.GetNewState())
}

func TestService_StopStream_PublishesEvent(t *testing.T) {
	store := newFakeStore()
	pipeline := newFakePipeline()
	pub := &spyPublisher{}

	service := manager.NewService(manager.ServiceConfig{
		Store:     store,
		Pipeline:  pipeline,
		Publisher: pub,
	})

	ctx := context.Background()

	// Start a stream first.
	startResponse, err := service.StartStream(ctx, connect.NewRequest(&streamlinev1.StartStreamRequest{
		SourceUri: "rtmp://localhost:1935/live/stop-event-test",
		EncodingProfile: &streamlinev1.EncodingProfile{
			Codec: "libx264", Width: 1920, Height: 1080,
			BitrateKbps: 4000, Framerate: 30, SegmentDurationS: 6,
		},
	}))
	require.NoError(t, err)
	streamID := startResponse.Msg.GetStream().GetId()

	// Clear the start event.
	pub.clear()

	// Stop the stream.
	_, err = service.StopStream(ctx, connect.NewRequest(&streamlinev1.StopStreamRequest{
		StreamId: streamID,
	}))
	require.NoError(t, err)

	messages := pub.getMessages()
	require.Len(t, messages, 1, "should publish one StreamStateChanged event on stop")
	assert.Equal(t, streamID, messages[0].key)

	var event streamlinev1.StreamStateChanged
	require.NoError(t, proto.Unmarshal(messages[0].value, &event))
	assert.Equal(t, streamID, event.GetStreamId())
	assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_ACTIVE, event.GetPreviousState())
	assert.Equal(t, streamlinev1.StreamState_STREAM_STATE_STOPPED, event.GetNewState())
}

// errorStore is a test double that returns errors for specified methods,
// exercising the internal error paths in the service layer.
type errorStore struct {
	fakeStore
	findBySourceURIErr error
	createErr          error
	updateStateErr     error
	getErr             error
}

func (store *errorStore) FindBySourceURI(ctx context.Context, sourceURI string) (*streamlinev1.Stream, error) {
	if store.findBySourceURIErr != nil {
		return nil, store.findBySourceURIErr
	}
	return store.fakeStore.FindBySourceURI(ctx, sourceURI)
}

func (store *errorStore) Create(ctx context.Context, stream *streamlinev1.Stream) (*streamlinev1.Stream, error) {
	if store.createErr != nil {
		return nil, store.createErr
	}
	return store.fakeStore.Create(ctx, stream)
}

func (store *errorStore) UpdateState(ctx context.Context, streamID string, state streamlinev1.StreamState) error {
	if store.updateStateErr != nil {
		return store.updateStateErr
	}
	return store.fakeStore.UpdateState(ctx, streamID, state)
}

func (store *errorStore) Get(ctx context.Context, streamID string) (*streamlinev1.Stream, error) {
	if store.getErr != nil {
		return nil, store.getErr
	}
	return store.fakeStore.Get(ctx, streamID)
}

func TestService_StartStream_StoreErrors(t *testing.T) {
	tests := []struct {
		name       string
		store      *errorStore
		expectCode connect.Code
	}{
		{
			name: "FindBySourceURI error returns internal",
			store: &errorStore{
				fakeStore:          *newFakeStore(),
				findBySourceURIErr: errors.New("db connection lost"),
			},
			expectCode: connect.CodeInternal,
		},
		{
			name: "Create error returns internal",
			store: &errorStore{
				fakeStore: *newFakeStore(),
				createErr: errors.New("insert failed"),
			},
			expectCode: connect.CodeInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := manager.NewService(manager.ServiceConfig{Store: tt.store})
			_, err := service.StartStream(context.Background(), connect.NewRequest(&streamlinev1.StartStreamRequest{
				SourceUri: "rtmp://localhost/live/error-test",
			}))
			require.Error(t, err)
			assert.Equal(t, tt.expectCode, connect.CodeOf(err))
		})
	}
}

func TestService_StopStream_InternalError(t *testing.T) {
	store := &errorStore{
		fakeStore: *newFakeStore(),
	}
	// Create a stream so Get succeeds, then set UpdateState to fail.
	service := manager.NewService(manager.ServiceConfig{Store: store})
	ctx := context.Background()
	startResponse, err := service.StartStream(ctx, connect.NewRequest(&streamlinev1.StartStreamRequest{
		SourceUri: "rtmp://localhost/live/error-test",
	}))
	require.NoError(t, err)
	streamID := startResponse.Msg.GetStream().GetId()

	store.updateStateErr = errors.New("db timeout")

	_, err = service.StopStream(ctx, connect.NewRequest(&streamlinev1.StopStreamRequest{
		StreamId: streamID,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestNewService_PanicsOnNilStore(t *testing.T) {
	assert.Panics(t, func() {
		manager.NewService(manager.ServiceConfig{})
	})
}
