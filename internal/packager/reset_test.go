package packager_test

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/packager"
)

func TestReceiver_ResetStream(t *testing.T) {
	tests := []struct {
		name           string
		resetStreamID  string
		verifyStreamID string
		expectDeduped  bool
	}{
		{
			name:           "clears dedup for target stream",
			resetStreamID:  "stream-a",
			verifyStreamID: "stream-a",
			expectDeduped:  false,
		},
		{
			name:           "does not affect other streams",
			resetStreamID:  "stream-a",
			verifyStreamID: "stream-b",
			expectDeduped:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()

			callCount := 0
			receiver := packager.NewReceiver(packager.ReceiverConfig{
				Store: store,
				Log:   zap.NewNop(),
				OnSegmentWritten: func(streamID string, segment packager.SegmentInfo) {
					callCount++
				},
			})
			t.Cleanup(receiver.Stop)
			client := newClientForReceiver(t, receiver)

			// Push segment 0 for both streams.
			pushSegment(t, client, "stream-a", 0, 6.0, []byte("a-seg-0"))
			pushSegment(t, client, "stream-b", 0, 6.0, []byte("b-seg-0"))

			// Reset only the target stream.
			receiver.ResetStream(tt.resetStreamID)

			// Reset callback counter after setup.
			callCount = 0

			// Re-push segment 0 for the stream under verification.
			newData := []byte("new-data")
			pushSegment(t, client, tt.verifyStreamID, 0, 6.0, newData)

			if tt.expectDeduped && callCount != 0 {
				t.Errorf("expected segment to remain deduped, but OnSegmentWritten was called %d times", callCount)
			}
			if !tt.expectDeduped && callCount != 1 {
				t.Errorf("expected segment to be accepted after reset, but OnSegmentWritten was called %d times", callCount)
			}

			if !tt.expectDeduped {
				// Verify the new data was written to object storage.
				key := tt.verifyStreamID + "/segment_00000.m4s"
				content, ok := store.get(key)
				if !ok {
					t.Fatalf("segment not found in store at key %q after reset", key)
				}
				if string(content) != string(newData) {
					t.Errorf("expected new data after reset, got %q", string(content))
				}
			}
		})
	}
}

func TestManifestGenerator_ResetStream(t *testing.T) {
	tests := []struct {
		name           string
		resetStreamID  string
		verifyStreamID string
		expectCleared  bool
	}{
		{
			name:           "clears segment window for target stream",
			resetStreamID:  "stream-a",
			verifyStreamID: "stream-a",
			expectCleared:  true,
		},
		{
			name:           "does not affect other streams",
			resetStreamID:  "stream-a",
			verifyStreamID: "stream-b",
			expectCleared:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
				Store:          store,
				TargetDuration: 6,
				WindowSize:     10,
				Log:            zap.NewNop(),
			})

			ctx := context.Background()

			// Add segment 1 to both streams.
			for _, streamID := range []string{"stream-a", "stream-b"} {
				if err := generator.AddSegment(ctx, streamID, packager.SegmentInfo{
					Filename: "segment_00001.m4s", SequenceNumber: 1, DurationSeconds: 6.0,
				}); err != nil {
					t.Fatalf("AddSegment %s: %v", streamID, err)
				}
			}

			// Reset only the target stream.
			generator.ResetStream(tt.resetStreamID)

			if tt.expectCleared {
				// Add a fresh segment 0 after reset; playlist should start fresh.
				if err := generator.AddSegment(ctx, tt.verifyStreamID, packager.SegmentInfo{
					Filename: "segment_00000.m4s", SequenceNumber: 0, DurationSeconds: 6.0,
				}); err != nil {
					t.Fatalf("AddSegment after reset: %v", err)
				}

				rawContent, ok := store.get(tt.verifyStreamID + "/stream.m3u8")
				if !ok {
					t.Fatal("playlist not found in store after reset")
				}
				content := string(rawContent)

				if !strings.Contains(content, "#EXT-X-MEDIA-SEQUENCE:0") {
					t.Errorf("expected media sequence 0 after reset, got:\n%s", content)
				}
				if strings.Contains(content, "segment_00001.m4s") {
					t.Errorf("expected old segment cleared after reset, got:\n%s", content)
				}
			} else {
				// Verify the un-reset stream still has its segment.
				rawContent, ok := store.get(tt.verifyStreamID + "/stream.m3u8")
				if !ok {
					t.Fatal("playlist not found in store")
				}
				if !strings.Contains(string(rawContent), "segment_00001.m4s") {
					t.Errorf("expected segment_00001.m4s to remain after resetting a different stream")
				}
			}
		})
	}
}

func TestService_ResetStream_ClearsDedupAndManifest(t *testing.T) {
	env := newTestServiceEnv(t)

	// Push a segment.
	pushSegment(t, env.Client, "stream-reset", 0, 6.0, []byte("original"))

	// Reset via service.
	env.Service.ResetStream("stream-reset")

	// Re-push same sequence number with new data — should not be deduped.
	newData := []byte("after-reset")
	pushSegment(t, env.Client, "stream-reset", 0, 6.0, newData)

	// Verify new segment data was stored in object storage.
	content, ok := env.Store.get("stream-reset/segment_00000.m4s")
	if !ok {
		t.Fatal("segment not found in store after reset")
	}
	if string(content) != string(newData) {
		t.Errorf("expected new data after reset, got %q", string(content))
	}

	// Verify manifest has fresh media sequence.
	playlistContent, ok := env.Store.get("stream-reset/stream.m3u8")
	if !ok {
		t.Fatal("playlist not found in store after reset")
	}
	if !strings.Contains(string(playlistContent), "#EXT-X-MEDIA-SEQUENCE:0") {
		t.Errorf("expected fresh media sequence 0 after reset, got:\n%s", string(playlistContent))
	}
}
