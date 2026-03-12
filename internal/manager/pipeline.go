package manager

import (
	"context"
	"fmt"
	"os"
	"sync"

	"go.uber.org/zap"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/internal/encoder"
	"github.com/alexrybrown/streamline/internal/source"
)

// pipeline manages source + encoder subprocess lifecycles per stream.
type pipeline interface {
	Start(ctx context.Context, streamID string, profile *streamlinev1.EncodingProfile) error
	Stop(streamID string) error
}

// runnable abstracts a long-running process (source or encoder) that blocks
// until its context is cancelled.
type runnable interface {
	Run(ctx context.Context) error
}

// sourceConfig holds the parameters needed to create a source runnable.
type sourceConfig struct {
	InputPath string
	RTMPURL   string
	Log       *zap.Logger
}

// encoderConfig holds the parameters needed to create an encoder runnable.
type encoderConfig struct {
	WorkerID     string
	StreamID     string
	KafkaBrokers []string
	PackagerURL  string
	Profile      *streamlinev1.EncodingProfile
	RTMPURL      string
	OutputDir    string
	Log          *zap.Logger
}

// sourceFactory creates a source runnable from config.
type sourceFactory func(sourceConfig) (runnable, error)

// encoderFactory creates an encoder runnable from config.
type encoderFactory func(encoderConfig) (runnable, error)

const (
	// defaultAudioCodec is the audio codec used for HLS output. AAC is the
	// universally supported codec across all HLS clients and devices.
	defaultAudioCodec = "aac"

	// tempDirPrefix is the prefix for temporary encoder output directories.
	tempDirPrefix = "streamline-encode-"
)

// sourceAdapter adapts source.Source (which has Start) to the runnable
// interface (which has Run).
type sourceAdapter struct {
	source *source.Source
}

func (adapter *sourceAdapter) Run(ctx context.Context) error {
	return adapter.source.Start(ctx)
}

// encoderAdapter adapts encoder.Worker to the runnable interface, ensuring
// Close is called to release Kafka resources when the encoder exits.
type encoderAdapter struct {
	worker *encoder.Worker
}

func (adapter *encoderAdapter) Run(ctx context.Context) error {
	defer adapter.worker.Close()
	return adapter.worker.Run(ctx)
}

// LocalPipelineConfig holds public configuration for the pipeline orchestrator.
type LocalPipelineConfig struct {
	InputPath    string
	RTMPBaseURL  string
	PackagerURL  string
	KafkaBrokers []string
	Log          *zap.Logger
}

// NewLocalPipeline creates a local pipeline with real source and encoder factories.
func NewLocalPipeline(cfg LocalPipelineConfig) *localPipeline {
	return newLocalPipeline(localPipelineConfig{
		LocalPipelineConfig: cfg,
		sourceFactory: func(sc sourceConfig) (runnable, error) {
			src, err := source.NewSource(source.Config{
				InputPath: sc.InputPath,
				RTMPURL:   sc.RTMPURL,
				Log:       sc.Log,
			})
			if err != nil {
				return nil, err
			}
			return &sourceAdapter{source: src}, nil
		},
		encoderFactory: func(ec encoderConfig) (runnable, error) {
			worker, err := encoder.NewWorker(encoder.WorkerConfig{
				WorkerID:     ec.WorkerID,
				StreamID:     ec.StreamID,
				KafkaBrokers: ec.KafkaBrokers,
				PackagerURL:  ec.PackagerURL,
				FFmpeg: encoder.FFmpegConfig{
					InputArgs:        []string{"-i", ec.RTMPURL},
					OutputDir:        ec.OutputDir,
					Codec:            ec.Profile.GetCodec(),
					AudioCodec:       defaultAudioCodec,
					Width:            int(ec.Profile.GetWidth()),
					Height:           int(ec.Profile.GetHeight()),
					BitrateKbps:      int(ec.Profile.GetBitrateKbps()),
					Framerate:        int(ec.Profile.GetFramerate()),
					SegmentDurationS: int(ec.Profile.GetSegmentDurationS()),
					Log:              ec.Log,
				},
				Log: ec.Log,
			})
			if err != nil {
				return nil, err
			}
			return &encoderAdapter{worker: worker}, nil
		},
	})
}

// localPipelineConfig embeds the public config and adds test-injectable factories.
type localPipelineConfig struct {
	LocalPipelineConfig

	sourceFactory  sourceFactory
	encoderFactory encoderFactory
}

// runningPipeline tracks the goroutines and resources for a single active stream.
type runningPipeline struct {
	encoderCancel context.CancelFunc
	sourceCancel  context.CancelFunc
	encoderDone   chan struct{}
	sourceDone    chan struct{}
	tempDir       string
}

// localPipeline orchestrates source + encoder goroutines per stream on the
// local machine. In production, these would be separate K8s pods.
type localPipeline struct {
	cfg     localPipelineConfig
	log     *zap.Logger
	mu      sync.Mutex
	streams map[string]*runningPipeline
}

// newLocalPipeline creates a local pipeline orchestrator. It panics if required
// config fields are missing.
func newLocalPipeline(cfg localPipelineConfig) *localPipeline {
	if cfg.sourceFactory == nil {
		panic("manager.newLocalPipeline: sourceFactory is required")
	}
	if cfg.encoderFactory == nil {
		panic("manager.newLocalPipeline: encoderFactory is required")
	}

	log := cfg.Log
	if log == nil {
		log = zap.NewNop()
	}
	log = log.Named("pipeline")

	return &localPipeline{
		cfg:     cfg,
		log:     log,
		streams: make(map[string]*runningPipeline),
	}
}

// Start launches source and encoder goroutines for the given stream.
func (pipeline *localPipeline) Start(ctx context.Context, streamID string, profile *streamlinev1.EncodingProfile) error {
	log := pipeline.log.With(
		zap.String("method", "Start"),
		zap.String("streamID", streamID),
	)

	// Reserve the stream ID in the map immediately to prevent concurrent
	// Start calls for the same stream from racing through factory creation.
	pipeline.mu.Lock()
	if _, exists := pipeline.streams[streamID]; exists {
		pipeline.mu.Unlock()
		return fmt.Errorf("stream %s already running", streamID)
	}
	// Insert a nil sentinel so concurrent callers see the stream as taken.
	pipeline.streams[streamID] = nil
	pipeline.mu.Unlock()

	// If factory creation fails, clean up the sentinel.
	success := false
	defer func() {
		if !success {
			pipeline.mu.Lock()
			delete(pipeline.streams, streamID)
			pipeline.mu.Unlock()
		}
	}()

	rtmpURL := pipeline.cfg.RTMPBaseURL + "/" + streamID

	// Create a temp directory for encoder output, cleaned up on Stop.
	tempDir, err := os.MkdirTemp("", tempDirPrefix+streamID)
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}

	// Create source.
	src, err := pipeline.cfg.sourceFactory(sourceConfig{
		InputPath: pipeline.cfg.InputPath,
		RTMPURL:   rtmpURL,
		Log:       pipeline.log,
	})
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return fmt.Errorf("create source: %w", err)
	}

	// Create encoder.
	enc, err := pipeline.cfg.encoderFactory(encoderConfig{
		WorkerID:     streamID,
		StreamID:     streamID,
		KafkaBrokers: pipeline.cfg.KafkaBrokers,
		PackagerURL:  pipeline.cfg.PackagerURL,
		Profile:      profile,
		RTMPURL:      rtmpURL,
		OutputDir:    tempDir,
		Log:          pipeline.log,
	})
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return fmt.Errorf("create encoder: %w", err)
	}

	// Use background context so goroutines outlive the HTTP request that
	// triggered Start. Cancellation is driven by Stop() via the stored
	// cancel functions, not by the caller's context.
	sourceCtx, sourceCancel := context.WithCancel(context.Background())
	encoderCtx, encoderCancel := context.WithCancel(context.Background())

	sourceDone := make(chan struct{})
	encoderDone := make(chan struct{})

	// Replace sentinel with the real runningPipeline before launching goroutines.
	pipeline.mu.Lock()
	pipeline.streams[streamID] = &runningPipeline{
		encoderCancel: encoderCancel,
		sourceCancel:  sourceCancel,
		encoderDone:   encoderDone,
		sourceDone:    sourceDone,
		tempDir:       tempDir,
	}
	pipeline.mu.Unlock()
	success = true

	// Launch source goroutine.
	go func() {
		defer close(sourceDone)
		if err := src.Run(sourceCtx); err != nil && sourceCtx.Err() == nil {
			log.Error("source exited with error", zap.Error(err))
		}
	}()

	// Launch encoder goroutine.
	go func() {
		defer close(encoderDone)
		if err := enc.Run(encoderCtx); err != nil && encoderCtx.Err() == nil {
			log.Error("encoder exited with error", zap.Error(err))
		}
	}()

	// Launch reaper goroutine: if both goroutines exit without Stop being
	// called (e.g. crash), cancel the surviving peer and clean up the map
	// entry and temp directory to prevent resource leaks.
	go pipeline.reap(streamID, sourceCancel, encoderCancel, sourceDone, encoderDone, tempDir)

	log.Info("pipeline started")
	return nil
}

// reap waits for both goroutines to exit. If Stop already removed the stream
// from the map, this is a no-op. Otherwise it cancels the surviving peer,
// removes the map entry, and cleans up the temp directory.
func (pipeline *localPipeline) reap(streamID string, sourceCancel, encoderCancel context.CancelFunc, sourceDone, encoderDone <-chan struct{}, tempDir string) {
	<-encoderDone
	<-sourceDone

	pipeline.mu.Lock()
	_, exists := pipeline.streams[streamID]
	if exists {
		delete(pipeline.streams, streamID)
	}
	pipeline.mu.Unlock()

	if !exists {
		return // Stop already cleaned up.
	}

	log := pipeline.log.With(
		zap.String("method", "reap"),
		zap.String("streamID", streamID),
	)

	// Cancel contexts in case only one goroutine crashed and the other
	// was still running when it exited.
	encoderCancel()
	sourceCancel()

	if tempDir != "" {
		if err := os.RemoveAll(tempDir); err != nil {
			log.Warn("failed to remove temp dir", zap.String("tempDir", tempDir), zap.Error(err))
		}
	}

	log.Warn("pipeline reaped — goroutines exited without Stop")
}

// Stop cancels the encoder first (so it stops consuming from RTMP), waits for
// it to exit, then cancels the source and waits for it to exit.
func (pipeline *localPipeline) Stop(streamID string) error {
	pipeline.mu.Lock()
	running, exists := pipeline.streams[streamID]
	if !exists {
		pipeline.mu.Unlock()
		return fmt.Errorf("stream %s not found", streamID)
	}
	delete(pipeline.streams, streamID)
	pipeline.mu.Unlock()

	log := pipeline.log.With(
		zap.String("method", "Stop"),
		zap.String("streamID", streamID),
	)

	// Stop encoder first, then source.
	running.encoderCancel()
	<-running.encoderDone

	running.sourceCancel()
	<-running.sourceDone

	// Clean up the temporary encoder output directory.
	if running.tempDir != "" {
		if err := os.RemoveAll(running.tempDir); err != nil {
			log.Warn("failed to remove temp dir", zap.String("tempDir", running.tempDir), zap.Error(err))
		}
	}

	log.Info("pipeline stopped")
	return nil
}
