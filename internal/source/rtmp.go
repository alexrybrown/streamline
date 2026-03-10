package source

import (
	"context"
	"errors"
	"sync"

	"go.uber.org/zap"
)

// processRunner abstracts an FFmpeg-like subprocess for dependency injection.
type processRunner interface {
	Run(ctx context.Context, args []string) error
}

// Config holds configuration for a live source.
type Config struct {
	// InputPath is the path to the media file (e.g., BBB mp4).
	InputPath string

	// RTMPURL is the RTMP endpoint to push to
	// (e.g., rtmp://localhost:1935/live/stream-1).
	RTMPURL string

	Log *zap.Logger

	runner processRunner
}

// Source manages an FFmpeg subprocess that streams a media file to an RTMP
// endpoint. It loops the input indefinitely at native framerate to simulate
// a live source.
type Source struct {
	cfg    Config
	log    *zap.Logger
	mu     sync.Mutex
	cancel context.CancelFunc
}

// NewSource creates a new Source. Returns an error if required config fields
// are missing.
func NewSource(cfg Config) (*Source, error) {
	if cfg.InputPath == "" {
		return nil, errors.New("source: InputPath must not be empty")
	}
	if cfg.RTMPURL == "" {
		return nil, errors.New("source: RTMPURL must not be empty")
	}
	log := cfg.Log
	if log == nil {
		log = zap.NewNop()
	}
	if cfg.runner == nil {
		cfg.runner = &ffmpegRunner{log: log}
	}
	return &Source{
		cfg: cfg,
		log: log.Named("source").With(
			zap.String("input_path", cfg.InputPath),
			zap.String("rtmp_url", cfg.RTMPURL),
		),
	}, nil
}

// Start launches the FFmpeg process and blocks until it exits or the context
// is cancelled. The process remuxes the input file to FLV and pushes it to
// the configured RTMP URL, looping indefinitely at native framerate.
func (source *Source) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	source.mu.Lock()
	source.cancel = cancel
	source.mu.Unlock()

	args := []string{
		"-loglevel", "error",
		"-re", "-stream_loop", "-1",
		"-i", source.cfg.InputPath,
		"-c", "copy",
		"-f", "flv",
		source.cfg.RTMPURL,
	}

	source.log.Info("starting RTMP source",
		zap.String("method", "Start"),
	)

	err := source.cfg.runner.Run(ctx, args)
	if err != nil && ctx.Err() == nil {
		source.log.Error("RTMP source exited with error",
			zap.String("method", "Start"),
			zap.Error(err),
		)
	}
	return err
}

// Stop cancels the running FFmpeg process. Safe to call multiple times.
func (source *Source) Stop() {
	source.mu.Lock()
	cancel := source.cancel
	source.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
