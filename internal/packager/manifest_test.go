package packager_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/packager"
)

// fakeStore is defined in receiver_test.go (same package packager_test).
// manifest_test.go reuses it without redeclaring it.

func TestManifestGenerator_GeneratesValidHLS(t *testing.T) {
	store := newFakeStore()
	generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
		Store:          store,
		TargetDuration: 6,
		WindowSize:     10,
		Log:            zap.NewNop(),
	})

	ctx := context.Background()

	if err := generator.AddSegment(ctx, "stream-1", packager.SegmentInfo{
		Filename:        "segment_00001.m4s",
		SequenceNumber:  1,
		DurationSeconds: 6.0,
	}); err != nil {
		t.Fatalf("AddSegment 1: %v", err)
	}

	if err := generator.AddSegment(ctx, "stream-1", packager.SegmentInfo{
		Filename:        "segment_00002.m4s",
		SequenceNumber:  2,
		DurationSeconds: 6.0,
	}); err != nil {
		t.Fatalf("AddSegment 2: %v", err)
	}

	rawContent, ok := store.get("stream-1/stream.m3u8")
	if !ok {
		t.Fatal("playlist not written to store")
	}
	content := string(rawContent)

	tests := []struct {
		name     string
		contains string
	}{
		{"EXTM3U header", "#EXTM3U"},
		{"version tag", "#EXT-X-VERSION:7"},
		{"target duration", "#EXT-X-TARGETDURATION:6"},
		{"media sequence", "#EXT-X-MEDIA-SEQUENCE:1"},
		{"init map tag", `#EXT-X-MAP:URI="init.mp4"`},
		{"segment 1", "segment_00001.m4s"},
		{"segment 2", "segment_00002.m4s"},
		{"segment 1 duration", "#EXTINF:6.000,"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(content, tt.contains) {
				t.Errorf("playlist missing %q:\n%s", tt.contains, content)
			}
		})
	}
}

func TestManifestGenerator_SlidingWindow(t *testing.T) {
	store := newFakeStore()
	generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
		Store:          store,
		TargetDuration: 2,
		WindowSize:     3,
		Log:            zap.NewNop(),
	})

	ctx := context.Background()
	for index := int64(1); index <= 5; index++ {
		if err := generator.AddSegment(ctx, "stream-1", packager.SegmentInfo{
			Filename:        fmt.Sprintf("segment_%05d.m4s", index),
			SequenceNumber:  index,
			DurationSeconds: 2.0,
		}); err != nil {
			t.Fatalf("AddSegment %d: %v", index, err)
		}
	}

	rawContent, ok := store.get("stream-1/stream.m3u8")
	if !ok {
		t.Fatal("playlist not written to store")
	}
	content := string(rawContent)

	tests := []struct {
		name    string
		segment string
		present bool
	}{
		{"segment 1 removed", "segment_00001.m4s", false},
		{"segment 2 removed", "segment_00002.m4s", false},
		{"segment 3 present", "segment_00003.m4s", true},
		{"segment 4 present", "segment_00004.m4s", true},
		{"segment 5 present", "segment_00005.m4s", true},
		{"media sequence updated", "#EXT-X-MEDIA-SEQUENCE:3", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Contains(content, tt.segment); got != tt.present {
				t.Errorf("playlist contains %q = %v, want %v:\n%s", tt.segment, got, tt.present, content)
			}
		})
	}
}

func TestManifestGenerator_MultipleStreams(t *testing.T) {
	store := newFakeStore()
	generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
		Store:          store,
		TargetDuration: 6,
		WindowSize:     10,
		Log:            zap.NewNop(),
	})

	ctx := context.Background()

	if err := generator.AddSegment(ctx, "stream-a", packager.SegmentInfo{
		Filename:        "segment_00001.m4s",
		SequenceNumber:  1,
		DurationSeconds: 6.0,
	}); err != nil {
		t.Fatalf("AddSegment stream-a: %v", err)
	}

	if err := generator.AddSegment(ctx, "stream-b", packager.SegmentInfo{
		Filename:        "segment_00001.m4s",
		SequenceNumber:  1,
		DurationSeconds: 6.0,
	}); err != nil {
		t.Fatalf("AddSegment stream-b: %v", err)
	}

	for _, streamID := range []string{"stream-a", "stream-b"} {
		t.Run("stream "+streamID, func(t *testing.T) {
			rawContent, ok := store.get(streamID + "/stream.m3u8")
			if !ok {
				t.Fatalf("playlist not written for %s", streamID)
			}
			if !strings.Contains(string(rawContent), "segment_00001.m4s") {
				t.Errorf("playlist for %s missing segment_00001.m4s", streamID)
			}
		})
	}
}

func TestNewManifestGenerator_PanicsOnInvalidConfig(t *testing.T) {
	store := newFakeStore()

	tests := []struct {
		name            string
		config          packager.ManifestGeneratorConfig
		expectedMessage string
	}{
		{
			name: "nil Store",
			config: packager.ManifestGeneratorConfig{
				Store:          nil,
				TargetDuration: 6,
				WindowSize:     10,
				Log:            zap.NewNop(),
			},
			expectedMessage: "packager.ManifestGeneratorConfig: Store must not be nil",
		},
		{
			name: "zero TargetDuration",
			config: packager.ManifestGeneratorConfig{
				Store:          store,
				TargetDuration: 0,
				WindowSize:     10,
				Log:            zap.NewNop(),
			},
			expectedMessage: "packager.ManifestGeneratorConfig: TargetDuration must be positive",
		},
		{
			name: "negative WindowSize",
			config: packager.ManifestGeneratorConfig{
				Store:          store,
				TargetDuration: 6,
				WindowSize:     -1,
				Log:            zap.NewNop(),
			},
			expectedMessage: "packager.ManifestGeneratorConfig: WindowSize must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				recovered := recover()
				if recovered == nil {
					t.Fatal("expected panic, but none occurred")
				}
				message, ok := recovered.(string)
				if !ok {
					t.Fatalf("expected string panic, got %T: %v", recovered, recovered)
				}
				if message != tt.expectedMessage {
					t.Errorf("unexpected panic message:\n  got:  %s\n  want: %s", message, tt.expectedMessage)
				}
			}()

			packager.NewManifestGenerator(tt.config)
		})
	}
}

func TestManifestGenerator_StoreErrorPropagates(t *testing.T) {
	store := newFakeStore()
	store.putErr = fmt.Errorf("storage unavailable")

	generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
		Store:          store,
		TargetDuration: 6,
		WindowSize:     10,
		Log:            zap.NewNop(),
	})

	err := generator.AddSegment(context.Background(), "stream-1", packager.SegmentInfo{
		Filename:        "segment_00001.m4s",
		SequenceNumber:  1,
		DurationSeconds: 6.0,
	})
	if err == nil {
		t.Fatal("expected error when store returns error")
	}
	if !strings.Contains(err.Error(), "storage unavailable") {
		t.Errorf("error should contain store message, got: %v", err)
	}
}

func TestNewManifestGenerator_NilLogDefaultsToNop(t *testing.T) {
	store := newFakeStore()

	// Should not panic with nil Log.
	generator := packager.NewManifestGenerator(packager.ManifestGeneratorConfig{
		Store:          store,
		TargetDuration: 6,
		WindowSize:     10,
		Log:            nil,
	})

	if err := generator.AddSegment(context.Background(), "stream-1", packager.SegmentInfo{
		Filename:        "segment_00001.m4s",
		SequenceNumber:  1,
		DurationSeconds: 6.0,
	}); err != nil {
		t.Fatalf("AddSegment: %v", err)
	}

	if _, ok := store.get("stream-1/stream.m3u8"); !ok {
		t.Fatal("playlist not written to store")
	}
}

func TestManifestGenerator_PlaylistWrittenAtCorrectKey(t *testing.T) {
	tests := []struct {
		name        string
		streamID    string
		expectedKey string
	}{
		{"simple stream ID", "stream-1", "stream-1/stream.m3u8"},
		{"alphanumeric stream ID", "abc123", "abc123/stream.m3u8"},
		{"stream with dashes", "live-stream-xyz", "live-stream-xyz/stream.m3u8"},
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

			if err := generator.AddSegment(context.Background(), tt.streamID, packager.SegmentInfo{
				Filename:        "segment_00001.m4s",
				SequenceNumber:  1,
				DurationSeconds: 6.0,
			}); err != nil {
				t.Fatalf("AddSegment: %v", err)
			}

			if _, ok := store.get(tt.expectedKey); !ok {
				t.Errorf("playlist not found at key %q", tt.expectedKey)
			}
		})
	}
}
