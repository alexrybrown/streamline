package source

import (
	"bytes"
	"context"
	"os/exec"

	"go.uber.org/zap"
)

const (
	// maxStderrBytes is the maximum number of stderr bytes logged on FFmpeg
	// failure. Keeps the tail where the actual error message appears.
	maxStderrBytes = 4096
)

// ffmpegRunner starts a real FFmpeg subprocess.
type ffmpegRunner struct {
	log *zap.Logger
}

// Run launches FFmpeg with the given args and blocks until it exits or ctx
// is cancelled.
func (runner *ffmpegRunner) Run(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil && ctx.Err() == nil {
		output := stderr.String()
		if len(output) > maxStderrBytes {
			output = output[len(output)-maxStderrBytes:]
		}
		runner.log.Error("ffmpeg stderr output",
			zap.String("method", "Run"),
			zap.String("stderr", output),
			zap.Error(err),
		)
	}
	return err
}
