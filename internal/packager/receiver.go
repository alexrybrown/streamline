package packager

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
)

const (
	// segmentFilenameFormat is the format string for regular segment filenames.
	// Uses 5-digit zero-padded sequence numbers (e.g., segment_00003.m4s).
	segmentFilenameFormat = "segment_%05d.m4s"

	// initSegmentFilename is the fixed filename for fMP4 initialization segments.
	// All streams share this name; stream identity is encoded in the object key prefix.
	initSegmentFilename = "init.mp4"

	// putObjectTimeout is the maximum time allowed for a single PutObject call.
	// Prevents indefinite blocking if the object store is slow or unresponsive.
	putObjectTimeout = 30 * time.Second

	// defaultDedupTTL is the default time-to-live for dedup map entries.
	// After this duration, entries are evicted so that segments from a completely
	// new encoding session can be accepted. 10 minutes is chosen because live
	// streams typically use 2-6 second segments, so 10 minutes covers ~100-300
	// segments — well beyond any reasonable retry window.
	defaultDedupTTL = 10 * time.Minute
)

// SegmentWrittenFunc is called after a segment is successfully written to the store.
// It receives the stream ID and segment metadata. This enables the service
// layer to update manifests and publish events without tight coupling.
type SegmentWrittenFunc func(streamID string, segment SegmentInfo)

// ReceiverConfig holds configuration for the segment Receiver.
type ReceiverConfig struct {
	Store            segmentStore
	Log              *zap.Logger
	OnSegmentWritten SegmentWrittenFunc
	// DedupTTL is the time-to-live for dedup map entries. After this duration,
	// entries are evicted so segments from a new encoding session can be accepted.
	// Zero defaults to defaultDedupTTL (10 minutes).
	DedupTTL time.Duration

	// evictionInterval overrides the cleanup ticker interval for testing.
	// Zero defaults to DedupTTL / 2.
	evictionInterval time.Duration
}

// Receiver implements the PackagerServiceHandler interface. It receives
// streamed segment data from encoder workers and writes segments to object storage.
type Receiver struct {
	store            segmentStore
	log              *zap.Logger
	onSegmentWritten SegmentWrittenFunc
	dedupTTL         time.Duration

	// dedup tracks segments that have already been written to the store.
	// Key format: "streamID/sequenceNumber" for regular segments,
	// "streamID/init.mp4" for init segments (distinct from sequence-based keys).
	// Values are insertion timestamps for TTL-based eviction.
	dedup   map[string]time.Time
	dedupMu sync.Mutex

	// stopChan signals the eviction goroutine to stop.
	stopChan chan struct{}
}

// NewReceiver creates a new Receiver with the given configuration.
// Store must not be nil. A nil Log defaults to a no-op logger.
// The caller must call Stop() when done to stop the background eviction goroutine.
func NewReceiver(cfg ReceiverConfig) *Receiver {
	if cfg.Store == nil {
		panic("packager.ReceiverConfig: Store must not be nil")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	if cfg.DedupTTL == 0 {
		cfg.DedupTTL = defaultDedupTTL
	}

	evictionInterval := cfg.evictionInterval
	if evictionInterval == 0 {
		// Clean up at twice the TTL frequency to bound max staleness to TTL + interval.
		evictionInterval = cfg.DedupTTL / 2
	}

	receiver := &Receiver{
		store:            cfg.Store,
		log:              cfg.Log.Named("receiver"),
		onSegmentWritten: cfg.OnSegmentWritten,
		dedupTTL:         cfg.DedupTTL,
		dedup:            make(map[string]time.Time),
		stopChan:         make(chan struct{}),
	}

	go receiver.runEviction(evictionInterval)

	return receiver
}

// Stop signals the eviction goroutine to stop. It is safe to call multiple
// times but only the first call has any effect.
func (receiver *Receiver) Stop() {
	select {
	case <-receiver.stopChan:
		// Already stopped.
	default:
		close(receiver.stopChan)
	}
}

// runEviction periodically scans the dedup map and removes entries older than
// the configured TTL.
func (receiver *Receiver) runEviction(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-receiver.stopChan:
			return
		case now := <-ticker.C:
			receiver.evictExpired(now)
		}
	}
}

// evictExpired removes all dedup entries whose insertion time is older than
// the configured TTL relative to the given current time.
func (receiver *Receiver) evictExpired(now time.Time) {
	receiver.dedupMu.Lock()
	for key, insertedAt := range receiver.dedup {
		if now.Sub(insertedAt) >= receiver.dedupTTL {
			delete(receiver.dedup, key)
		}
	}
	receiver.dedupMu.Unlock()
}

// ResetStream clears all dedup entries for the given stream, allowing
// segments with previously-seen sequence numbers to be accepted again.
// This is called when a stream is stopped and restarted.
func (receiver *Receiver) ResetStream(streamID string) {
	receiver.dedupMu.Lock()
	prefix := streamID + "/"
	for key := range receiver.dedup {
		if strings.HasPrefix(key, prefix) {
			delete(receiver.dedup, key)
		}
	}
	receiver.dedupMu.Unlock()

	receiver.log.Info("stream dedup state reset",
		zap.String("method", "ResetStream"),
		zap.String("streamID", streamID),
	)
}

// PushSegment receives a client-streaming RPC containing segment metadata
// followed by one or more data chunks. The first message must contain
// SegmentMetadata; subsequent messages must contain chunk bytes.
func (receiver *Receiver) PushSegment(ctx context.Context, stream *connect.ClientStream[streamlinev1.PushSegmentRequest]) (*connect.Response[streamlinev1.PushSegmentResponse], error) {
	log := receiver.log.With(zap.String("method", "PushSegment"))

	// First message must be metadata.
	if !stream.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("empty stream: expected metadata as first message"))
	}
	metadata := stream.Msg().GetMetadata()
	if metadata == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("first message must contain segment metadata"))
	}

	streamID := metadata.GetStreamId()
	sequenceNumber := metadata.GetSequenceNumber()
	isInit := metadata.GetIsInitSegment()

	// Init segments use a dedicated dedup key derived from initSegmentFilename
	// to avoid collisions with sequence-number-based keys.
	var dedupKey string
	if isInit {
		dedupKey = streamID + "/" + initSegmentFilename
	} else {
		dedupKey = streamID + "/" + strconv.FormatInt(sequenceNumber, 10)
	}

	log = log.With(
		zap.String("streamID", streamID),
		zap.Int64("sequenceNumber", sequenceNumber),
		zap.Bool("isInit", isInit),
	)

	log.Info("receiving segment")

	// Check for duplicate segment.
	receiver.dedupMu.Lock()
	_, duplicate := receiver.dedup[dedupKey]
	if !duplicate {
		receiver.dedup[dedupKey] = time.Now()
	}
	receiver.dedupMu.Unlock()

	if duplicate {
		// Drain the stream but skip the store write.
		var bytesReceived int64
		for stream.Receive() {
			chunk := stream.Msg().GetChunk()
			bytesReceived += int64(len(chunk))
		}
		if err := stream.Err(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("stream error during dedup drain: %w", err))
		}
		log.Info("duplicate segment skipped")
		return connect.NewResponse(&streamlinev1.PushSegmentResponse{
			BytesReceived: bytesReceived,
			Timestamp:     timestamppb.New(time.Now()),
		}), nil
	}

	// Collect all chunks into a buffer so we can provide the exact size to PutObject.
	// S3 PUTs are atomic, so no temp-file/rename is needed.
	var buffer bytes.Buffer
	for stream.Receive() {
		chunk := stream.Msg().GetChunk()
		if _, err := buffer.Write(chunk); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("buffer chunk: %w", err))
		}
	}
	if err := stream.Err(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("stream error: %w", err))
	}

	bytesReceived := int64(buffer.Len())

	var segmentFilename string
	if isInit {
		segmentFilename = initSegmentFilename
	} else {
		segmentFilename = fmt.Sprintf(segmentFilenameFormat, sequenceNumber)
	}
	objectKey := streamID + "/" + segmentFilename

	putCtx, cancel := context.WithTimeout(ctx, putObjectTimeout)
	defer cancel()

	if err := receiver.store.PutObject(putCtx, objectKey, &buffer, bytesReceived); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("put object %q: %w", objectKey, err))
	}

	// Init segments are referenced by EXT-X-MAP in the manifest header, not as
	// EXTINF entries, and don't need SegmentAvailable events. Skip the callback.
	if receiver.onSegmentWritten != nil && !isInit {
		receiver.onSegmentWritten(streamID, SegmentInfo{
			Filename:        segmentFilename,
			SequenceNumber:  sequenceNumber,
			DurationSeconds: metadata.GetDurationSeconds(),
		})
	}

	log.Info("segment written",
		zap.Int64("bytesReceived", bytesReceived),
		zap.String("objectKey", objectKey),
	)

	return connect.NewResponse(&streamlinev1.PushSegmentResponse{
		BytesReceived: bytesReceived,
		Timestamp:     timestamppb.New(time.Now()),
	}), nil
}
