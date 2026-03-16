package api_test

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/internal/api"
	"github.com/alexrybrown/streamline/internal/manager"
)

// fakeStore is a hand-written test double implementing api.StreamReader.
type fakeStore struct {
	streams map[string]*streamlinev1.Stream
	order   []string // insertion order for stable List results
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		streams: make(map[string]*streamlinev1.Stream),
	}
}

func (store *fakeStore) seed(stream *streamlinev1.Stream) {
	store.streams[stream.GetId()] = stream
	store.order = append(store.order, stream.GetId())
}

func (store *fakeStore) Get(_ context.Context, streamID string) (*streamlinev1.Stream, error) {
	stream, ok := store.streams[streamID]
	if !ok {
		return nil, manager.ErrStreamNotFound
	}
	return stream, nil
}

// List implements a simple cursor-based pagination over the ordered slice.
// pageToken is the ID of the last item returned by the previous page; an empty
// string starts from the beginning. pageSize <= 0 returns all results.
func (store *fakeStore) List(_ context.Context, pageSize int32, pageToken string) ([]*streamlinev1.Stream, string, error) {
	startIndex := 0
	if pageToken != "" {
		for index, id := range store.order {
			if id == pageToken {
				startIndex = index + 1
				break
			}
		}
	}

	slice := store.order[startIndex:]

	// Apply page size limit when set.
	var nextPageToken string
	if pageSize > 0 && int32(len(slice)) > pageSize {
		slice = slice[:pageSize]
		nextPageToken = slice[len(slice)-1]
	}

	streams := make([]*streamlinev1.Stream, len(slice))
	for index, id := range slice {
		streams[index] = store.streams[id]
	}

	return streams, nextPageToken, nil
}

// Compile-time assertion that fakeStore satisfies the api.StreamReader interface.
var _ api.StreamReader = (*fakeStore)(nil)

func TestNewService_PanicsOnNilStore(t *testing.T) {
	assert.Panics(t, func() {
		api.NewService(api.ServiceConfig{Store: nil})
	})
}

func TestService_GetStream(t *testing.T) {
	existingStream := &streamlinev1.Stream{
		Id:        "stream-abc",
		SourceUri: "rtmp://example.com/live/key",
		State:     streamlinev1.StreamState_STREAM_STATE_ACTIVE,
	}

	tests := []struct {
		name         string
		seedStreams  []*streamlinev1.Stream
		requestID    string
		wantCode     connect.Code
		wantStreamID string
	}{
		{
			name:         "returns existing stream",
			seedStreams:  []*streamlinev1.Stream{existingStream},
			requestID:    "stream-abc",
			wantStreamID: "stream-abc",
		},
		{
			name:        "not found returns CodeNotFound",
			seedStreams: nil,
			requestID:   "unknown-id",
			wantCode:    connect.CodeNotFound,
		},
		{
			name:      "empty stream_id returns CodeInvalidArgument",
			requestID: "",
			wantCode:  connect.CodeInvalidArgument,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			store := newFakeStore()
			for _, stream := range testCase.seedStreams {
				store.seed(stream)
			}
			service := api.NewService(api.ServiceConfig{Store: store})

			request := connect.NewRequest(&streamlinev1.GetStreamRequest{
				StreamId: testCase.requestID,
			})
			response, err := service.GetStream(context.Background(), request)

			if testCase.wantCode != 0 {
				require.Error(t, err)
				var connectErr *connect.Error
				require.ErrorAs(t, err, &connectErr)
				assert.Equal(t, testCase.wantCode, connectErr.Code())
				return
			}

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Equal(t, testCase.wantStreamID, response.Msg.GetStream().GetId())
		})
	}
}

func TestService_ListStreams(t *testing.T) {
	streamOne := &streamlinev1.Stream{Id: "stream-1", SourceUri: "rtmp://example.com/live/one"}
	streamTwo := &streamlinev1.Stream{Id: "stream-2", SourceUri: "rtmp://example.com/live/two"}
	streamThree := &streamlinev1.Stream{Id: "stream-3", SourceUri: "rtmp://example.com/live/three"}

	tests := []struct {
		name              string
		seedStreams       []*streamlinev1.Stream
		pageSize          int32
		pageToken         string
		wantCount         int
		wantNextPageToken string
	}{
		{
			name:        "returns all streams",
			seedStreams: []*streamlinev1.Stream{streamOne, streamTwo, streamThree},
			pageSize:    10,
			wantCount:   3,
		},
		{
			name:        "returns empty list when no streams",
			seedStreams: nil,
			pageSize:    10,
			wantCount:   0,
		},
		{
			name:              "paginates with page_token — first page",
			seedStreams:       []*streamlinev1.Stream{streamOne, streamTwo, streamThree},
			pageSize:          2,
			wantCount:         2,
			wantNextPageToken: "stream-2",
		},
		{
			name:              "paginates with page_token — second page",
			seedStreams:       []*streamlinev1.Stream{streamOne, streamTwo, streamThree},
			pageSize:          2,
			pageToken:         "stream-2",
			wantCount:         1,
			wantNextPageToken: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			store := newFakeStore()
			for _, stream := range testCase.seedStreams {
				store.seed(stream)
			}
			service := api.NewService(api.ServiceConfig{Store: store})

			request := connect.NewRequest(&streamlinev1.ListStreamsRequest{
				PageSize:  testCase.pageSize,
				PageToken: testCase.pageToken,
			})
			response, err := service.ListStreams(context.Background(), request)

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Len(t, response.Msg.GetStreams(), testCase.wantCount)
			assert.Equal(t, testCase.wantNextPageToken, response.Msg.GetNextPageToken())
		})
	}
}

// errorStore is a test double that returns errors for specified methods,
// exercising the internal error paths in the service layer.
type errorStore struct {
	fakeStore
	getErr  error
	listErr error
}

func (store *errorStore) Get(ctx context.Context, streamID string) (*streamlinev1.Stream, error) {
	if store.getErr != nil {
		return nil, store.getErr
	}
	return store.fakeStore.Get(ctx, streamID)
}

func (store *errorStore) List(ctx context.Context, pageSize int32, pageToken string) ([]*streamlinev1.Stream, string, error) {
	if store.listErr != nil {
		return nil, "", store.listErr
	}
	return store.fakeStore.List(ctx, pageSize, pageToken)
}

func TestService_GetStream_InternalError(t *testing.T) {
	store := &errorStore{
		fakeStore: *newFakeStore(),
		getErr:    errors.New("db connection lost"),
	}
	service := api.NewService(api.ServiceConfig{Store: store})

	request := connect.NewRequest(&streamlinev1.GetStreamRequest{StreamId: "some-id"})
	_, err := service.GetStream(context.Background(), request)

	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestService_ListStreams_InternalError(t *testing.T) {
	store := &errorStore{
		fakeStore: *newFakeStore(),
		listErr:   errors.New("db connection lost"),
	}
	service := api.NewService(api.ServiceConfig{Store: store})

	request := connect.NewRequest(&streamlinev1.ListStreamsRequest{PageSize: 10})
	_, err := service.ListStreams(context.Background(), request)

	require.Error(t, err)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}
