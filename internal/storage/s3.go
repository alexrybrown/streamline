package storage

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"go.uber.org/zap"
)

// S3Config holds configuration for an S3-compatible object store.
type S3Config struct {
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	Bucket          string
	UseSSL          bool
	Log             *zap.Logger
}

// S3Store wraps an S3-compatible client for segment storage.
type S3Store struct {
	client minioClient
	bucket string
	log    *zap.Logger
}

// minioClient is a narrow interface wrapping only the minio.Client methods we use.
type minioClient interface {
	PutObject(ctx context.Context, bucketName string, objectName string, reader io.Reader, objectSize int64, opts minio.PutObjectOptions) (minio.UploadInfo, error)
	GetObject(ctx context.Context, bucketName string, objectName string, opts minio.GetObjectOptions) (*minio.Object, error)
}

// NewS3Store creates a new S3-compatible object store.
func NewS3Store(cfg S3Config) (*S3Store, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("storage: Endpoint must not be empty")
	}
	if cfg.AccessKeyID == "" {
		return nil, errors.New("storage: AccessKeyID must not be empty")
	}
	if cfg.SecretAccessKey == "" {
		return nil, errors.New("storage: SecretAccessKey must not be empty")
	}
	if cfg.Bucket == "" {
		return nil, errors.New("storage: Bucket must not be empty")
	}

	log := cfg.Log
	if log == nil {
		log = zap.NewNop()
	}

	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: create minio client: %w", err)
	}

	return &S3Store{
		client: client,
		bucket: cfg.Bucket,
		log:    log.Named("s3-store"),
	}, nil
}

// PutObject writes data to the store at the given key.
func (store *S3Store) PutObject(ctx context.Context, key string, data io.Reader, size int64) error {
	_, err := store.client.PutObject(ctx, store.bucket, key, data, size, minio.PutObjectOptions{})
	if err != nil {
		store.log.Error("failed to put object",
			zap.String("method", "PutObject"),
			zap.String("key", key),
			zap.Error(err),
		)
		return fmt.Errorf("storage: put object %q: %w", key, err)
	}
	store.log.Debug("object stored",
		zap.String("method", "PutObject"),
		zap.String("key", key),
		zap.Int64("size", size),
	)
	return nil
}

// GetObject retrieves an object by key. The caller must close the returned reader.
func (store *S3Store) GetObject(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := store.client.GetObject(ctx, store.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		store.log.Error("failed to get object",
			zap.String("method", "GetObject"),
			zap.String("key", key),
			zap.Error(err),
		)
		return nil, fmt.Errorf("storage: get object %q: %w", key, err)
	}
	// Stat the object to detect non-existent keys eagerly.
	// minio GetObject returns a lazy reader that only errors on Read().
	if _, err := object.Stat(); err != nil {
		object.Close()
		return nil, fmt.Errorf("storage: get object %q: %w", key, err)
	}
	return object, nil
}
