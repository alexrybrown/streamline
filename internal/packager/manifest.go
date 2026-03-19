package packager

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"go.uber.org/zap"
)

const (
	// hlsVersion is the HLS protocol version written to playlists.
	// Version 7 is required for EXT-X-MAP support (RFC 8216 Section 7).
	hlsVersion = 7

	// playlistFilename is the name of the HLS playlist file within each stream directory.
	playlistFilename = "stream.m3u8"
)

// SegmentInfo describes a segment for the playlist.
type SegmentInfo struct {
	Filename        string
	SequenceNumber  int64
	DurationSeconds float64
}

// ManifestGeneratorConfig holds configuration for the ManifestGenerator.
type ManifestGeneratorConfig struct {
	// Store is the object store used to write playlist files.
	Store segmentStore
	// TargetDuration is the EXT-X-TARGETDURATION value in seconds.
	// Must be >= the rounded-up duration of any segment.
	TargetDuration int
	// WindowSize is the maximum number of segments in the sliding window playlist.
	WindowSize int
	// Log is the parent logger. Nil defaults to a no-op logger.
	Log *zap.Logger
}

// ManifestGenerator creates and updates HLS playlists as segments arrive.
type ManifestGenerator struct {
	store          segmentStore
	targetDuration int
	windowSize     int
	log            *zap.Logger

	mu       sync.Mutex
	segments map[string][]SegmentInfo // streamID -> segments in window
}

// NewManifestGenerator creates a new ManifestGenerator with the given configuration.
// Store must not be nil. A nil Log defaults to a no-op logger.
func NewManifestGenerator(cfg ManifestGeneratorConfig) *ManifestGenerator {
	if cfg.Store == nil {
		panic("packager.ManifestGeneratorConfig: Store must not be nil")
	}
	if cfg.TargetDuration <= 0 {
		panic("packager.ManifestGeneratorConfig: TargetDuration must be positive")
	}
	if cfg.WindowSize <= 0 {
		panic("packager.ManifestGeneratorConfig: WindowSize must be positive")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	return &ManifestGenerator{
		store:          cfg.Store,
		targetDuration: cfg.TargetDuration,
		windowSize:     cfg.WindowSize,
		log:            cfg.Log.Named("manifest"),
		segments:       make(map[string][]SegmentInfo),
	}
}

// AddSegment appends a segment to the stream's playlist and regenerates the manifest
// in object storage. The sliding window removes the oldest segments when the window
// exceeds WindowSize.
func (generator *ManifestGenerator) AddSegment(ctx context.Context, streamID string, segment SegmentInfo) error {
	log := generator.log.With(
		zap.String("method", "AddSegment"),
		zap.String("streamID", streamID),
		zap.Int64("sequenceNumber", segment.SequenceNumber),
	)

	// Hold the lock through the store write to prevent concurrent AddSegment
	// calls from writing a stale playlist snapshot. The lock duration includes
	// a network round-trip, but manifest writes are small (~300 bytes) and fast.
	generator.mu.Lock()
	defer generator.mu.Unlock()

	window := append(generator.segments[streamID], segment)

	// Apply sliding window: keep only the most recent WindowSize segments.
	if len(window) > generator.windowSize {
		window = window[len(window)-generator.windowSize:]
	}
	generator.segments[streamID] = window

	log.Info("segment added to playlist",
		zap.Int("windowSegments", len(window)),
	)

	return generator.writePlaylist(ctx, streamID, window)
}

// ResetStream clears the segment window for the given stream, so the next
// AddSegment call starts a fresh playlist. This is called when a stream is
// stopped and restarted.
func (generator *ManifestGenerator) ResetStream(streamID string) {
	generator.mu.Lock()
	delete(generator.segments, streamID)
	generator.mu.Unlock()

	generator.log.Info("stream manifest state reset",
		zap.String("method", "ResetStream"),
		zap.String("streamID", streamID),
	)
}

// writePlaylist builds the M3U8 playlist and writes it to object storage.
// Called outside the mutex with a snapshot of the current segment window.
func (generator *ManifestGenerator) writePlaylist(ctx context.Context, streamID string, segments []SegmentInfo) error {
	if len(segments) == 0 {
		return nil
	}

	var buffer bytes.Buffer
	fmt.Fprintf(&buffer, "#EXTM3U\n")
	fmt.Fprintf(&buffer, "#EXT-X-VERSION:%d\n", hlsVersion)
	fmt.Fprintf(&buffer, "#EXT-X-TARGETDURATION:%d\n", generator.targetDuration)
	fmt.Fprintf(&buffer, "#EXT-X-MEDIA-SEQUENCE:%d\n", segments[0].SequenceNumber)
	fmt.Fprintf(&buffer, "#EXT-X-MAP:URI=%q\n", initSegmentFilename)
	fmt.Fprintf(&buffer, "\n")

	for _, segment := range segments {
		fmt.Fprintf(&buffer, "#EXTINF:%.3f,\n%s\n", segment.DurationSeconds, segment.Filename)
	}

	key := streamID + "/" + playlistFilename

	if err := generator.store.PutObject(ctx, key, &buffer, int64(buffer.Len())); err != nil {
		return fmt.Errorf("write playlist to store: %w", err)
	}

	return nil
}
