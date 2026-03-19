package encoder

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/kafkatest"
)

func TestPublishSegment_PushSucceeds_ThenPublishesKafkaEvent(t *testing.T) {
	pusher := &TestSegmentPusher{}
	segmentSpy := &kafkatest.SpyPublisher{}

	const segmentDurationSeconds = 4

	worker := NewTestWorkerWithPusher(
		WorkerConfig{
			WorkerID: "w-push",
			StreamID: "s-push",
			FFmpeg:   FFmpegConfig{SegmentDurationS: segmentDurationSeconds},
			Log:      zap.NewNop(),
		},
		&kafkatest.SpyPublisher{}, // heartbeat publisher (unused)
		segmentSpy,
		pusher,
		noopFactory,
	)

	segment := Segment{
		Path:           "/tmp/segment_00001.m4s",
		SequenceNumber: 1,
		Size:           4096,
	}

	worker.publishSegment(context.Background(), segment)

	// Verify pusher was called with correct arguments.
	if len(pusher.Calls) != 1 {
		t.Fatalf("expected 1 push call, got %d", len(pusher.Calls))
	}
	call := pusher.Calls[0]
	if call.StreamID != "s-push" {
		t.Errorf("push stream_id = %q, want %q", call.StreamID, "s-push")
	}
	if call.Segment != segment {
		t.Errorf("push segment = %+v, want %+v", call.Segment, segment)
	}
	if call.DurationSeconds != float64(segmentDurationSeconds) {
		t.Errorf("push duration_seconds = %f, want %f", call.DurationSeconds, float64(segmentDurationSeconds))
	}

	// Verify Kafka publish was also called.
	kafkaCalls := segmentSpy.Calls()
	if len(kafkaCalls) != 1 {
		t.Fatalf("expected 1 Kafka publish call, got %d", len(kafkaCalls))
	}
	if kafkaCalls[0].Key != "s-push" {
		t.Errorf("Kafka publish key = %q, want %q", kafkaCalls[0].Key, "s-push")
	}
}

func TestPublishSegment_PushFails_SkipsKafkaPublish(t *testing.T) {
	pusher := &TestSegmentPusher{
		ReturnErr: errors.New("packager unavailable"),
	}
	segmentSpy := &kafkatest.SpyPublisher{}

	worker := NewTestWorkerWithPusher(
		WorkerConfig{
			WorkerID: "w-pushfail",
			StreamID: "s-pushfail",
			FFmpeg:   FFmpegConfig{SegmentDurationS: 4},
			Log:      zap.NewNop(),
		},
		&kafkatest.SpyPublisher{},
		segmentSpy,
		pusher,
		noopFactory,
	)

	segment := Segment{
		Path:           "/tmp/segment_00002.m4s",
		SequenceNumber: 2,
		Size:           8192,
	}

	worker.publishSegment(context.Background(), segment)

	// Verify pusher was called.
	if len(pusher.Calls) != 1 {
		t.Fatalf("expected 1 push call, got %d", len(pusher.Calls))
	}

	// Verify Kafka publish was NOT called.
	kafkaCalls := segmentSpy.Calls()
	if len(kafkaCalls) != 0 {
		t.Fatalf("expected 0 Kafka publish calls after push failure, got %d", len(kafkaCalls))
	}
}

func TestPublishSegment_NilPusher_StillPublishesKafkaEvent(t *testing.T) {
	segmentSpy := &kafkatest.SpyPublisher{}

	// Use NewTestWorker (no pusher) to get a worker with nil segmentPusher.
	worker := NewTestWorker(
		WorkerConfig{
			WorkerID: "w-nopush",
			StreamID: "s-nopush",
			Log:      zap.NewNop(),
		},
		&kafkatest.SpyPublisher{},
		segmentSpy,
		noopFactory,
	)

	segment := Segment{
		Path:           "/tmp/segment_00003.m4s",
		SequenceNumber: 3,
		Size:           2048,
	}

	worker.publishSegment(context.Background(), segment)

	// Verify Kafka publish still happened despite no pusher.
	kafkaCalls := segmentSpy.Calls()
	if len(kafkaCalls) != 1 {
		t.Fatalf("expected 1 Kafka publish call, got %d", len(kafkaCalls))
	}
	if kafkaCalls[0].Key != "s-nopush" {
		t.Errorf("Kafka publish key = %q, want %q", kafkaCalls[0].Key, "s-nopush")
	}
}
