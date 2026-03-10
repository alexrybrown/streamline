package source

import "context"

// SpyRunner is a test double that records FFmpeg arguments and optionally
// blocks until the context is cancelled, simulating a long-running process.
type SpyRunner struct {
	Args                []string
	Started             bool
	BlockUntilCancelled bool
	ReturnErr           error
}

// Run records the args and optionally blocks until ctx is done.
func (runner *SpyRunner) Run(ctx context.Context, args []string) error {
	runner.Args = args
	runner.Started = true
	if runner.BlockUntilCancelled {
		<-ctx.Done()
	}
	return runner.ReturnErr
}

// ConfigWithRunner returns a copy of cfg with the given runner injected.
func ConfigWithRunner(cfg Config, runner processRunner) Config {
	cfg.runner = runner
	return cfg
}
