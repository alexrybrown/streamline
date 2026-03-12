package manager

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
)

// goroutineStartTimeout is how long to wait for test goroutines to begin running.
const goroutineStartTimeout = time.Second

// goroutineStartPoll is the polling interval when waiting for goroutines to start.
const goroutineStartPoll = 10 * time.Millisecond

// crashingRunner exits immediately with an error, simulating a process crash.
type crashingRunner struct{}

func (runner *crashingRunner) Run(_ context.Context) error {
	return errors.New("process crashed")
}

// testProfile returns a standard encoding profile for pipeline tests.
func testProfile() *streamlinev1.EncodingProfile {
	return &streamlinev1.EncodingProfile{
		Codec: "libx264", Width: 1920, Height: 1080,
		BitrateKbps: 4000, Framerate: 30, SegmentDurationS: 6,
	}
}

// noopSourceFactory returns a sourceFactory that creates a blockingRunner.
func noopSourceFactory() sourceFactory {
	return func(_ sourceConfig) (runnable, error) {
		return &blockingRunner{}, nil
	}
}

// noopEncoderFactory returns an encoderFactory that creates a blockingRunner.
func noopEncoderFactory() encoderFactory {
	return func(_ encoderConfig) (runnable, error) {
		return &blockingRunner{}, nil
	}
}

// blockingRunner is a test double that blocks until its context is cancelled,
// recording whether it was started.
type blockingRunner struct {
	started atomic.Bool
	err     error
}

func (runner *blockingRunner) Run(ctx context.Context) error {
	runner.started.Store(true)
	<-ctx.Done()
	return runner.err
}

// orderTracker records the order of stop events for verifying shutdown sequencing.
type orderTracker struct {
	mu    sync.Mutex
	order []string
}

func (tracker *orderTracker) record(name string) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.order = append(tracker.order, name)
}

func (tracker *orderTracker) get() []string {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	result := make([]string, len(tracker.order))
	copy(result, tracker.order)
	return result
}

// trackingRunner records when it is cancelled for ordering assertions.
type trackingRunner struct {
	tracker *orderTracker
	name    string
	started atomic.Bool
}

func (runner *trackingRunner) Run(ctx context.Context) error {
	runner.started.Store(true)
	<-ctx.Done()
	runner.tracker.record(runner.name)
	return nil
}

func TestLocalPipeline_StartAndStop(t *testing.T) {
	goleak.VerifyNone(t)

	tests := []struct {
		name           string
		sourceFactory  sourceFactory
		encoderFactory encoderFactory
		expectStartErr string
	}{
		{
			name: "starts and stops source and encoder",
		},
		{
			name: "source factory error",
			sourceFactory: func(_ sourceConfig) (runnable, error) {
				return nil, errors.New("source creation failed")
			},
			expectStartErr: "create source",
		},
		{
			name: "encoder factory error",
			encoderFactory: func(_ encoderConfig) (runnable, error) {
				return nil, errors.New("encoder creation failed")
			},
			expectStartErr: "create encoder",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceRunner := &blockingRunner{}
			encoderRunner := &blockingRunner{}

			sfactory := tt.sourceFactory
			if sfactory == nil {
				sfactory = func(_ sourceConfig) (runnable, error) {
					return sourceRunner, nil
				}
			}

			efactory := tt.encoderFactory
			if efactory == nil {
				efactory = func(_ encoderConfig) (runnable, error) {
					return encoderRunner, nil
				}
			}

			pipeline := newLocalPipeline(localPipelineConfig{
				LocalPipelineConfig: LocalPipelineConfig{
					InputPath:    "/tmp/bbb.mp4",
					RTMPBaseURL:  "rtmp://localhost:1935/live",
					PackagerURL:  "http://localhost:8082",
					KafkaBrokers: []string{"localhost:9092"},
				},
				sourceFactory:  sfactory,
				encoderFactory: efactory,
			})

			ctx := context.Background()
			profile := testProfile()

			err := pipeline.Start(ctx, "stream-1", profile)

			if tt.expectStartErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectStartErr)
				return
			}

			require.NoError(t, err)

			// Give goroutines time to start.
			require.Eventually(t, func() bool {
				return sourceRunner.started.Load() && encoderRunner.started.Load()
			}, goroutineStartTimeout, goroutineStartPoll)

			// Stop should succeed and exit cleanly.
			err = pipeline.Stop("stream-1")
			require.NoError(t, err)
		})
	}
}

func TestLocalPipeline_StartDuplicateStream(t *testing.T) {
	goleak.VerifyNone(t)

	pipeline := newLocalPipeline(localPipelineConfig{
		LocalPipelineConfig: LocalPipelineConfig{
			InputPath:   "/tmp/bbb.mp4",
			RTMPBaseURL: "rtmp://localhost:1935/live",
		},
		sourceFactory:  noopSourceFactory(),
		encoderFactory: noopEncoderFactory(),
	})

	ctx := context.Background()
	profile := testProfile()

	require.NoError(t, pipeline.Start(ctx, "dup-stream", profile))

	// Second Start with the same ID should fail.
	err := pipeline.Start(ctx, "dup-stream", profile)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")

	// Clean up.
	require.NoError(t, pipeline.Stop("dup-stream"))
}

func TestLocalPipeline_StopUnknownStream(t *testing.T) {
	goleak.VerifyNone(t)

	pipeline := newLocalPipeline(localPipelineConfig{
		LocalPipelineConfig: LocalPipelineConfig{
			InputPath:   "/tmp/bbb.mp4",
			RTMPBaseURL: "rtmp://localhost:1935/live",
		},
		sourceFactory:  noopSourceFactory(),
		encoderFactory: noopEncoderFactory(),
	})

	err := pipeline.Stop("nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestLocalPipeline_StopOrder(t *testing.T) {
	goleak.VerifyNone(t)

	tracker := &orderTracker{}
	sourceRunner := &trackingRunner{tracker: tracker, name: "source"}
	encoderRunner := &trackingRunner{tracker: tracker, name: "encoder"}

	pipeline := newLocalPipeline(localPipelineConfig{
		LocalPipelineConfig: LocalPipelineConfig{
			InputPath:   "/tmp/bbb.mp4",
			RTMPBaseURL: "rtmp://localhost:1935/live",
		},
		sourceFactory: func(_ sourceConfig) (runnable, error) {
			return sourceRunner, nil
		},
		encoderFactory: func(_ encoderConfig) (runnable, error) {
			return encoderRunner, nil
		},
	})

	ctx := context.Background()
	profile := testProfile()

	require.NoError(t, pipeline.Start(ctx, "stream-order", profile))

	// Wait for both to start.
	require.Eventually(t, func() bool {
		return sourceRunner.started.Load() && encoderRunner.started.Load()
	}, goroutineStartTimeout, goroutineStartPoll)

	require.NoError(t, pipeline.Stop("stream-order"))

	// Encoder should be stopped before source.
	order := tracker.get()
	require.Len(t, order, 2)
	assert.Equal(t, "encoder", order[0], "encoder should stop before source")
	assert.Equal(t, "source", order[1], "source should stop after encoder")
}

func TestLocalPipeline_ReaperCleansUpOnCrash(t *testing.T) {
	goleak.VerifyNone(t)

	pipeline := newLocalPipeline(localPipelineConfig{
		LocalPipelineConfig: LocalPipelineConfig{
			InputPath:   "/tmp/bbb.mp4",
			RTMPBaseURL: "rtmp://localhost:1935/live",
		},
		sourceFactory: func(_ sourceConfig) (runnable, error) {
			return &crashingRunner{}, nil
		},
		encoderFactory: func(_ encoderConfig) (runnable, error) {
			return &crashingRunner{}, nil
		},
	})

	ctx := context.Background()
	profile := testProfile()

	require.NoError(t, pipeline.Start(ctx, "crash-stream", profile))

	// The reaper should clean up the map entry after both goroutines exit.
	require.Eventually(t, func() bool {
		pipeline.mu.Lock()
		defer pipeline.mu.Unlock()
		_, exists := pipeline.streams["crash-stream"]
		return !exists
	}, goroutineStartTimeout, goroutineStartPoll, "reaper should remove stream from map")

	// Stop should return not-found since the reaper already cleaned up.
	err := pipeline.Stop("crash-stream")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}
