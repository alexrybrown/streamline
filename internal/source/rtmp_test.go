package source_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/goleak"
	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/source"
)

func TestNewSource_ValidatesConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     source.Config
		wantErr bool
	}{
		{
			name:    "empty config",
			cfg:     source.Config{},
			wantErr: true,
		},
		{
			name: "missing RTMPURL",
			cfg: source.Config{
				InputPath: "/path/to/bbb.mp4",
			},
			wantErr: true,
		},
		{
			name: "missing InputPath",
			cfg: source.Config{
				RTMPURL: "rtmp://localhost:1935/live/stream-1",
			},
			wantErr: true,
		},
		{
			name: "valid config",
			cfg: source.Config{
				InputPath: "/path/to/bbb.mp4",
				RTMPURL:   "rtmp://localhost:1935/live/stream-1",
			},
			wantErr: false,
		},
		{
			name: "valid config with logger",
			cfg: source.Config{
				InputPath: "/path/to/bbb.mp4",
				RTMPURL:   "rtmp://localhost:1935/live/stream-1",
				Log:       zap.NewNop(),
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := source.NewSource(tt.cfg)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSource_Start_SpawnsFFmpegWithExpectedArgs(t *testing.T) {
	goleak.VerifyNone(t)

	runner := &source.SpyRunner{}
	src, err := source.NewSource(source.ConfigWithRunner(source.Config{
		InputPath: "/data/bbb.mp4",
		RTMPURL:   "rtmp://localhost:1935/live/stream-1",
	}, runner))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = src.Start(ctx)

	if !runner.Started {
		t.Fatal("expected runner to be started")
	}

	wantArgs := []string{
		"-loglevel", "error",
		"-re", "-stream_loop", "-1",
		"-i", "/data/bbb.mp4",
		"-c", "copy",
		"-f", "flv",
		"rtmp://localhost:1935/live/stream-1",
	}

	if len(runner.Args) != len(wantArgs) {
		t.Fatalf("args length mismatch: got %d, want %d\ngot:  %v\nwant: %v", len(runner.Args), len(wantArgs), runner.Args, wantArgs)
	}
	for i, arg := range wantArgs {
		if runner.Args[i] != arg {
			t.Errorf("arg[%d] = %q, want %q", i, runner.Args[i], arg)
		}
	}
}

func TestSource_Start_RespectsContextCancellation(t *testing.T) {
	goleak.VerifyNone(t)

	runner := &source.SpyRunner{BlockUntilCancelled: true}
	src, err := source.NewSource(source.ConfigWithRunner(source.Config{
		InputPath: "/data/bbb.mp4",
		RTMPURL:   "rtmp://localhost:1935/live/stream-1",
	}, runner))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- src.Start(ctx)
	}()

	// Give the goroutine time to start
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil && ctx.Err() == nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Start to return after cancellation")
	}
}

func TestSource_Start_ReturnsRunnerError(t *testing.T) {
	goleak.VerifyNone(t)

	runnerErr := errors.New("ffmpeg: connection refused")
	runner := &source.SpyRunner{ReturnErr: runnerErr}
	src, err := source.NewSource(source.ConfigWithRunner(source.Config{
		InputPath: "/data/bbb.mp4",
		RTMPURL:   "rtmp://localhost:1935/live/stream-1",
	}, runner))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	err = src.Start(ctx)
	if !errors.Is(err, runnerErr) {
		t.Fatalf("expected runner error, got: %v", err)
	}
}

func TestSource_Stop_CancelsRunningProcess(t *testing.T) {
	goleak.VerifyNone(t)

	runner := &source.SpyRunner{BlockUntilCancelled: true}
	src, err := source.NewSource(source.ConfigWithRunner(source.Config{
		InputPath: "/data/bbb.mp4",
		RTMPURL:   "rtmp://localhost:1935/live/stream-1",
	}, runner))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	errCh := make(chan error, 1)
	go func() {
		errCh <- src.Start(ctx)
	}()

	// Give the goroutine time to start
	time.Sleep(50 * time.Millisecond)
	src.Stop()

	select {
	case <-errCh:
		// Success — Start returned after Stop
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Start to return after Stop")
	}
}
