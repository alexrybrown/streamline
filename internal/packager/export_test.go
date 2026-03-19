package packager

import "time"

// ReceiverConfigWithEvictionInterval returns a copy of cfg with the given
// eviction interval. This allows tests to use a very short interval without
// waiting for the default (DedupTTL / 2).
func ReceiverConfigWithEvictionInterval(cfg ReceiverConfig, interval time.Duration) ReceiverConfig {
	cfg.evictionInterval = interval
	return cfg
}

// DedupLen returns the current number of entries in the receiver's dedup map.
// Exported for testing only.
func (receiver *Receiver) DedupLen() int {
	receiver.dedupMu.Lock()
	defer receiver.dedupMu.Unlock()
	return len(receiver.dedup)
}
