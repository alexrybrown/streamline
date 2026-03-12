package packager_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/internal/kafka"
	"github.com/alexrybrown/streamline/internal/packager"
)

// fakeMessageReader delivers a fixed sequence of messages, then blocks until
// the context is cancelled (simulating an idle consumer).
type fakeMessageReader struct {
	messages []kafka.Message
	index    int
	mu       sync.Mutex
}

func (f *fakeMessageReader) ReadMessage(ctx context.Context) (kafka.Message, error) {
	f.mu.Lock()
	if f.index < len(f.messages) {
		message := f.messages[f.index]
		f.index++
		f.mu.Unlock()
		return message, nil
	}
	f.mu.Unlock()

	// No more messages — block until context is cancelled.
	<-ctx.Done()
	return kafka.Message{}, ctx.Err()
}

func (f *fakeMessageReader) Close() {}

// spyResetter records every stream ID passed to ResetStream.
type spyResetter struct {
	mu       sync.Mutex
	resetIDs []string
}

func (s *spyResetter) ResetStream(streamID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetIDs = append(s.resetIDs, streamID)
}

func (s *spyResetter) getResetIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.resetIDs) == 0 {
		return nil
	}
	copied := make([]string, len(s.resetIDs))
	copy(copied, s.resetIDs)
	return copied
}

func mustMarshalStateChanged(t *testing.T, event *streamlinev1.StreamStateChanged) []byte {
	t.Helper()
	data, err := proto.Marshal(event)
	require.NoError(t, err)
	return data
}

func TestResetConsumer_Run(t *testing.T) {
	tests := []struct {
		name          string
		messages      []kafka.Message
		wantResetIDs  []string
		wantLogErrors int
	}{
		{
			name: "stopped state triggers ResetStream",
			messages: []kafka.Message{
				{
					Key: []byte("stream-1"),
					Value: mustMarshalStateChanged(t, &streamlinev1.StreamStateChanged{
						StreamId:      "stream-1",
						PreviousState: streamlinev1.StreamState_STREAM_STATE_ACTIVE,
						NewState:      streamlinev1.StreamState_STREAM_STATE_STOPPED,
					}),
				},
			},
			wantResetIDs:  []string{"stream-1"},
			wantLogErrors: 0,
		},
		{
			name: "active state does not trigger ResetStream",
			messages: []kafka.Message{
				{
					Key: []byte("stream-2"),
					Value: mustMarshalStateChanged(t, &streamlinev1.StreamStateChanged{
						StreamId:      "stream-2",
						PreviousState: streamlinev1.StreamState_STREAM_STATE_PROVISIONING,
						NewState:      streamlinev1.StreamState_STREAM_STATE_ACTIVE,
					}),
				},
			},
			wantResetIDs:  nil,
			wantLogErrors: 0,
		},
		{
			name: "malformed message logs error and continues",
			messages: []kafka.Message{
				{
					Key:   []byte("stream-3"),
					Value: []byte("not-a-protobuf"),
				},
			},
			wantResetIDs:  nil,
			wantLogErrors: 1,
		},
		{
			name:          "context cancellation with no messages exits cleanly",
			messages:      nil,
			wantResetIDs:  nil,
			wantLogErrors: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &fakeMessageReader{messages: tt.messages}
			resetter := &spyResetter{}

			core, logs := observer.New(zap.DebugLevel)
			logger := zap.New(core)

			consumer := packager.NewResetConsumer(packager.ResetConsumerConfig{
				Reader:   reader,
				Resetter: resetter,
				Log:      logger,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- consumer.Run(ctx)
			}()

			// Cancel context — the consumer should process all buffered
			// messages before the reader blocks, then exit on cancellation.
			cancel()

			err := <-done
			require.NoError(t, err)

			assert.Equal(t, tt.wantResetIDs, resetter.getResetIDs())

			errorLogs := logs.FilterLevelExact(zap.ErrorLevel).All()
			assert.Len(t, errorLogs, tt.wantLogErrors)
		})
	}
}
