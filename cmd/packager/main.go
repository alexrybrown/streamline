package main

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"go.uber.org/zap"

	"github.com/alexrybrown/streamline/internal/config"
	"github.com/alexrybrown/streamline/internal/kafka"
	"github.com/alexrybrown/streamline/internal/logging"
	"github.com/alexrybrown/streamline/internal/packager"
	"github.com/alexrybrown/streamline/internal/storage"
)

const (
	// defaultPort is the default HTTP listen port for the packager service.
	// Chosen to avoid conflicts with the API gateway (8080) and encoder (8081).
	defaultPort = "8082"

	// defaultOutputDir is the default directory for HLS segment files and playlists.
	// Uses a temp directory to avoid requiring volume mounts in development.
	defaultOutputDir = "/tmp/packager"

	// defaultTargetDuration is the default HLS EXT-X-TARGETDURATION in seconds.
	// 6 seconds is a common HLS segment length that balances latency with encoding efficiency.
	defaultTargetDuration = 6

	// defaultWindowSize is the default number of segments in the sliding window playlist.
	// 10 segments at 6s each gives a ~60s playback buffer, sufficient for live DVR scrubbing.
	defaultWindowSize = 10

	// resetConsumerGroupID is the Kafka consumer group for the packager reset consumer.
	// Ensures all packager instances share offset tracking for state-change events.
	resetConsumerGroupID = "packager-reset"

	// defaultMinIOEndpoint is the default MinIO API address for local development.
	// Matches the docker-compose port mapping for MinIO.
	defaultMinIOEndpoint = "localhost:9000"

	// defaultMinIOAccessKey is the default MinIO access key for local development.
	// Matches the default MinIO root user credentials.
	defaultMinIOAccessKey = "minioadmin"

	// defaultMinIOSecretKey is the default MinIO secret key for local development.
	// Matches the default MinIO root user credentials.
	defaultMinIOSecretKey = "minioadmin"

	// defaultMinIOBucket is the default bucket name for segment storage.
	// Named after the primary object type stored.
	defaultMinIOBucket = "segments"

	// defaultMinIOUseSSL controls whether TLS is used for MinIO connections.
	// Disabled by default for local development without certificate setup.
	defaultMinIOUseSSL = false
)

func main() {
	log := logging.New("packager")
	cfg := config.Load()

	port := envOrDefault("PACKAGER_PORT", defaultPort)
	outputDir := envOrDefault("OUTPUT_DIR", defaultOutputDir)
	targetDuration := envOrDefaultInt(log, "TARGET_DURATION", defaultTargetDuration)
	windowSize := envOrDefaultInt(log, "WINDOW_SIZE", defaultWindowSize)

	brokers := strings.Split(cfg.KafkaBrokers, ",")

	producer, err := kafka.NewProducer(kafka.ProducerConfig{
		Brokers: brokers,
		Topic:   kafka.TopicSegments,
		Log:     log,
	})
	if err != nil {
		log.Fatal("failed to create kafka producer", zap.Error(err))
	}

	minioEndpoint := envOrDefault("MINIO_ENDPOINT", defaultMinIOEndpoint)
	minioAccessKey := envOrDefault("MINIO_ACCESS_KEY", defaultMinIOAccessKey)
	minioSecretKey := envOrDefault("MINIO_SECRET_KEY", defaultMinIOSecretKey)
	minioBucket := envOrDefault("MINIO_BUCKET", defaultMinIOBucket)
	minioUseSSL := envOrDefaultBool(log, "MINIO_USE_SSL", defaultMinIOUseSSL)

	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:        minioEndpoint,
		AccessKeyID:     minioAccessKey,
		SecretAccessKey: minioSecretKey,
		Bucket:          minioBucket,
		UseSSL:          minioUseSSL,
		Log:             log,
	})
	if err != nil {
		log.Fatal("failed to create S3 store", zap.Error(err))
	}

	log.Info("connected to MinIO",
		zap.String("endpoint", minioEndpoint),
		zap.String("bucket", minioBucket),
		zap.Bool("use_ssl", minioUseSSL),
	)

	var allowedOrigins []string
	if origins := os.Getenv("ALLOWED_ORIGINS"); origins != "" {
		allowedOrigins = strings.Split(origins, ",")
	}

	service := packager.NewService(packager.ServiceConfig{
		OutputDir:      outputDir,
		TargetDuration: targetDuration,
		WindowSize:     windowSize,
		Log:            log,
		Publisher:      producer,
		AllowedOrigins: allowedOrigins,
		Store:          store,
	})
	defer service.Close()

	resetKafkaConsumer, err := kafka.NewConsumer(kafka.ConsumerConfig{
		Brokers: brokers,
		Topic:   kafka.TopicStateChanges,
		GroupID: resetConsumerGroupID,
		Log:     log,
	})
	if err != nil {
		log.Fatal("failed to create reset kafka consumer", zap.Error(err))
	}
	defer resetKafkaConsumer.Close()

	resetConsumer := packager.NewResetConsumer(packager.ResetConsumerConfig{
		Reader:   resetKafkaConsumer,
		Resetter: service,
		Log:      log,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		log.Info("shutting down")
		cancel()
	}()

	go func() {
		if err := resetConsumer.Run(ctx); err != nil {
			log.Error("reset consumer exited with error", zap.Error(err))
		}
	}()

	address := ":" + port
	log.Info("starting packager",
		zap.String("address", address),
		zap.String("output_dir", outputDir),
		zap.Int("target_duration", targetDuration),
		zap.Int("window_size", windowSize),
	)
	if err := service.Run(ctx, address); err != nil {
		log.Fatal("packager exited with error", zap.Error(err))
	}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envOrDefaultBool(log *zap.Logger, key string, fallback bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		log.Warn("invalid boolean env var, using default",
			zap.String("key", key),
			zap.String("value", value),
			zap.Bool("default", fallback),
		)
		return fallback
	}
	return parsed
}

func envOrDefaultInt(log *zap.Logger, key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		log.Warn("invalid integer env var, using default",
			zap.String("key", key),
			zap.String("value", value),
			zap.Int("default", fallback),
		)
		return fallback
	}
	return parsed
}
