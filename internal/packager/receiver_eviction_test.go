package packager_test

import (
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/packager"
)

func TestReceiver_DedupEviction(t *testing.T) {
	tests := []struct {
		name            string
		ttl             time.Duration
		waitBeforeCheck time.Duration
		expectEvicted   bool
	}{
		{
			name:            "entry evicted after TTL expires",
			ttl:             50 * time.Millisecond,
			waitBeforeCheck: 200 * time.Millisecond,
			expectEvicted:   true,
		},
		{
			name:            "entry retained before TTL expires",
			ttl:             5 * time.Second,
			waitBeforeCheck: 50 * time.Millisecond,
			expectEvicted:   false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			store := newFakeStore()

			// Use a very short eviction interval so tests run fast.
			cfg := packager.ReceiverConfigWithEvictionInterval(packager.ReceiverConfig{
				Store:    store,
				Log:      zap.NewNop(),
				DedupTTL: testCase.ttl,
			}, 10*time.Millisecond)

			receiver := packager.NewReceiver(cfg)
			t.Cleanup(receiver.Stop)
			client := newClientForReceiver(t, receiver)

			// Push a segment to populate the dedup map.
			pushSegment(t, client, "stream-evict", 0, 6.0, []byte("data"))

			// Verify segment is initially deduped.
			if receiver.DedupLen() != 1 {
				t.Fatalf("expected 1 dedup entry after push, got %d", receiver.DedupLen())
			}

			// Wait for eviction (or not).
			time.Sleep(testCase.waitBeforeCheck)

			if testCase.expectEvicted {
				if receiver.DedupLen() != 0 {
					t.Errorf("expected dedup entry to be evicted, but %d entries remain", receiver.DedupLen())
				}

				// After eviction, the same segment should be accepted again.
				callCount := 0
				// We can't easily re-wire the callback, so verify via store overwrite:
				// push same segment again and check that it writes new data.
				pushSegment(t, client, "stream-evict", 0, 6.0, []byte("new-data"))
				_ = callCount

				content, ok := store.get("stream-evict/segment_00000.m4s")
				if !ok {
					t.Fatal("segment not found in store after eviction re-push")
				}
				if string(content) != "new-data" {
					t.Errorf("expected new data after eviction, got %q", string(content))
				}
			} else {
				if receiver.DedupLen() != 1 {
					t.Errorf("expected dedup entry to be retained, got %d entries", receiver.DedupLen())
				}
			}
		})
	}
}

func TestReceiver_EvictionGoroutineStopsCleanly(t *testing.T) {
	// goleak.VerifyTestMain in packager_test.go catches any leaked goroutines.
	// This test verifies that Stop() actually terminates the eviction goroutine.
	store := newFakeStore()

	cfg := packager.ReceiverConfigWithEvictionInterval(packager.ReceiverConfig{
		Store:    store,
		Log:      zap.NewNop(),
		DedupTTL: 50 * time.Millisecond,
	}, 10*time.Millisecond)

	receiver := packager.NewReceiver(cfg)

	// Stop immediately — the goroutine should exit without delay.
	receiver.Stop()

	// Double-stop should not panic.
	receiver.Stop()
}

func TestReceiver_ResetStreamWorksWithTTLEntries(t *testing.T) {
	store := newFakeStore()

	callCount := 0
	cfg := packager.ReceiverConfigWithEvictionInterval(packager.ReceiverConfig{
		Store:    store,
		Log:      zap.NewNop(),
		DedupTTL: 5 * time.Second,
		OnSegmentWritten: func(streamID string, segment packager.SegmentInfo) {
			callCount++
		},
	}, 10*time.Millisecond)

	receiver := packager.NewReceiver(cfg)
	t.Cleanup(receiver.Stop)
	client := newClientForReceiver(t, receiver)

	// Push a segment.
	pushSegment(t, client, "stream-reset-ttl", 0, 6.0, []byte("original"))

	if receiver.DedupLen() != 1 {
		t.Fatalf("expected 1 dedup entry, got %d", receiver.DedupLen())
	}

	// Reset stream clears dedup entries for that stream.
	receiver.ResetStream("stream-reset-ttl")

	if receiver.DedupLen() != 0 {
		t.Errorf("expected 0 dedup entries after reset, got %d", receiver.DedupLen())
	}

	// Reset callback counter.
	callCount = 0

	// Re-push same segment — should be accepted.
	pushSegment(t, client, "stream-reset-ttl", 0, 6.0, []byte("after-reset"))

	if callCount != 1 {
		t.Errorf("expected OnSegmentWritten called once after reset, got %d", callCount)
	}
}
