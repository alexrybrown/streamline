package packager

import (
	"context"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	streamlinev1 "github.com/alexrybrown/streamline/gen/go/streamline/v1"
	"github.com/alexrybrown/streamline/internal/kafka"
)

// messageReader abstracts Kafka message consumption. The concrete
// implementation is *kafka.Consumer.
type messageReader interface {
	ReadMessage(ctx context.Context) (kafka.Message, error)
	Close()
}

// streamResetter resets stream-specific state (dedup maps, manifest windows).
// The concrete implementation is *Service.
type streamResetter interface {
	ResetStream(streamID string)
}

// ResetConsumerConfig holds dependencies for creating a ResetConsumer.
type ResetConsumerConfig struct {
	Reader   messageReader
	Resetter streamResetter
	Log      *zap.Logger
}

// ResetConsumer listens for StreamStateChanged events on Kafka and resets
// packager state when a stream transitions to STOPPED. This allows streams
// to be restarted with fresh sequence numbers and clean manifest state.
type ResetConsumer struct {
	reader   messageReader
	resetter streamResetter
	log      *zap.Logger
}

// NewResetConsumer creates a ResetConsumer. It panics if required config fields
// are missing.
func NewResetConsumer(cfg ResetConsumerConfig) *ResetConsumer {
	if cfg.Reader == nil {
		panic("packager.ResetConsumerConfig: Reader must not be nil")
	}
	if cfg.Resetter == nil {
		panic("packager.ResetConsumerConfig: Resetter must not be nil")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}

	return &ResetConsumer{
		reader:   cfg.Reader,
		resetter: cfg.Resetter,
		log:      cfg.Log.Named("reset-consumer"),
	}
}

// Run consumes StreamStateChanged events in a loop until the context is
// cancelled. It returns nil on clean shutdown (context cancellation).
func (consumer *ResetConsumer) Run(ctx context.Context) error {
	log := consumer.log.With(zap.String("method", "Run"))
	log.Info("starting reset consumer")

	for {
		message, err := consumer.reader.ReadMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				log.Info("shutting down")
				return nil
			}
			log.Error("failed to read message", zap.Error(err))
			continue
		}

		consumer.handleMessage(message)
	}
}

// handleMessage unmarshals a StreamStateChanged event and triggers a reset
// when the new state is STOPPED.
func (consumer *ResetConsumer) handleMessage(message kafka.Message) {
	log := consumer.log.With(zap.String("method", "handleMessage"))

	var event streamlinev1.StreamStateChanged
	if err := proto.Unmarshal(message.Value, &event); err != nil {
		log.Error("failed to unmarshal StreamStateChanged event",
			zap.Error(err),
			zap.ByteString("key", message.Key),
		)
		return
	}

	log.Debug("received state change",
		zap.String("streamID", event.GetStreamId()),
		zap.String("previousState", event.GetPreviousState().String()),
		zap.String("newState", event.GetNewState().String()),
	)

	if event.GetNewState() == streamlinev1.StreamState_STREAM_STATE_STOPPED {
		consumer.resetter.ResetStream(event.GetStreamId())
		log.Info("stream reset triggered",
			zap.String("streamID", event.GetStreamId()),
		)
	}
}
