package storage

import "go.uber.org/zap"

// NewS3StoreWithClient creates an S3Store with an injected minioClient for testing.
func NewS3StoreWithClient(client minioClient, bucket string, log *zap.Logger) *S3Store {
	if log == nil {
		log = zap.NewNop()
	}
	return &S3Store{
		client: client,
		bucket: bucket,
		log:    log.Named("s3-store"),
	}
}
