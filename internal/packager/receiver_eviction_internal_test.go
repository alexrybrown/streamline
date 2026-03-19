package packager

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestEvictExpired(t *testing.T) {
	tests := []struct {
		name          string
		entries       map[string]time.Time
		ttl           time.Duration
		now           time.Time
		wantRemaining []string
	}{
		{
			name: "evicts entries older than TTL",
			entries: map[string]time.Time{
				"stream-1/0": time.Unix(100, 0),
				"stream-1/1": time.Unix(200, 0),
			},
			ttl:           50 * time.Second,
			now:           time.Unix(210, 0),
			wantRemaining: []string{"stream-1/1"},
		},
		{
			name: "keeps entries within TTL",
			entries: map[string]time.Time{
				"stream-1/0": time.Unix(200, 0),
				"stream-1/1": time.Unix(200, 0),
			},
			ttl:           50 * time.Second,
			now:           time.Unix(210, 0),
			wantRemaining: []string{"stream-1/0", "stream-1/1"},
		},
		{
			name: "evicts all expired entries",
			entries: map[string]time.Time{
				"stream-1/0": time.Unix(100, 0),
				"stream-2/0": time.Unix(100, 0),
			},
			ttl:           50 * time.Second,
			now:           time.Unix(200, 0),
			wantRemaining: []string{},
		},
		{
			name:          "handles empty map",
			entries:       map[string]time.Time{},
			ttl:           50 * time.Second,
			now:           time.Unix(200, 0),
			wantRemaining: []string{},
		},
		{
			name: "entry exactly at TTL boundary is evicted",
			entries: map[string]time.Time{
				"stream-1/0": time.Unix(100, 0),
			},
			ttl:           100 * time.Second,
			now:           time.Unix(200, 0),
			wantRemaining: []string{},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			receiver := &Receiver{
				log:      zap.NewNop(),
				dedupTTL: testCase.ttl,
				dedup:    make(map[string]time.Time),
				stopChan: make(chan struct{}),
			}
			for key, insertedAt := range testCase.entries {
				receiver.dedup[key] = insertedAt
			}

			receiver.evictExpired(testCase.now)

			if len(receiver.dedup) != len(testCase.wantRemaining) {
				t.Errorf("expected %d remaining entries, got %d", len(testCase.wantRemaining), len(receiver.dedup))
			}
			for _, key := range testCase.wantRemaining {
				if _, ok := receiver.dedup[key]; !ok {
					t.Errorf("expected key %q to remain, but it was evicted", key)
				}
			}
		})
	}
}
