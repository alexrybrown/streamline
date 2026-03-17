package storage_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/goleak"

	"github.com/alexrybrown/streamline/internal/storage"
)

const (
	testBucket    = "test-bucket"
	testAccessKey = "minioadmin"
	testSecretKey = "minioadmin"

	// containerSetupTimeout bounds the overall container creation and startup.
	// 60s covers image pull + container start on slow CI machines.
	containerSetupTimeout = 60 * time.Second

	// containerCleanupTimeout bounds container termination to avoid hanging tests.
	containerCleanupTimeout = 10 * time.Second
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func setupMinIO(t *testing.T) *storage.S3Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), containerSetupTimeout)
	defer cancel()

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "minio/minio:latest",
			ExposedPorts: []string{"9000/tcp"},
			Env: map[string]string{
				"MINIO_ROOT_USER":     testAccessKey,
				"MINIO_ROOT_PASSWORD": testSecretKey,
			},
			Cmd:        []string{"server", "/data"},
			WaitingFor: wait.ForHTTP("/minio/health/ready").WithPort("9000/tcp"),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start minio container: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), containerCleanupTimeout)
		defer cleanupCancel()
		_ = container.Terminate(cleanupCtx)
	})

	endpoint, err := container.Endpoint(ctx, "")
	if err != nil {
		t.Fatalf("get endpoint: %v", err)
	}

	// Create the test bucket.
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(testAccessKey, testSecretKey, ""),
		Secure: false,
	})
	if err != nil {
		t.Fatalf("create minio client for bucket setup: %v", err)
	}
	if err := client.MakeBucket(ctx, testBucket, minio.MakeBucketOptions{}); err != nil {
		t.Fatalf("create test bucket: %v", err)
	}

	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:        endpoint,
		AccessKeyID:     testAccessKey,
		SecretAccessKey: testSecretKey,
		Bucket:          testBucket,
		UseSSL:          false,
	})
	if err != nil {
		t.Fatalf("create S3Store: %v", err)
	}
	return store
}

func TestNewS3Store_ValidatesConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     storage.S3Config
		wantErr bool
	}{
		{
			name:    "empty config",
			cfg:     storage.S3Config{},
			wantErr: true,
		},
		{
			name: "missing AccessKeyID",
			cfg: storage.S3Config{
				Endpoint: "localhost:9000",
			},
			wantErr: true,
		},
		{
			name: "missing SecretAccessKey",
			cfg: storage.S3Config{
				Endpoint:    "localhost:9000",
				AccessKeyID: "key",
			},
			wantErr: true,
		},
		{
			name: "missing Bucket",
			cfg: storage.S3Config{
				Endpoint:        "localhost:9000",
				AccessKeyID:     "key",
				SecretAccessKey: "secret",
			},
			wantErr: true,
		},
		{
			name: "valid config",
			cfg: storage.S3Config{
				Endpoint:        "localhost:9000",
				AccessKeyID:     "key",
				SecretAccessKey: "secret",
				Bucket:          "bucket",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := storage.NewS3Store(tt.cfg)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestS3Store_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	store := setupMinIO(t)
	ctx := context.Background()

	t.Run("round-trip put then get", func(t *testing.T) {
		data := []byte("hello world segment data")
		key := "stream-1/segment_00001.m4s"

		if err := store.PutObject(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatalf("PutObject: %v", err)
		}

		reader, err := store.GetObject(ctx, key)
		if err != nil {
			t.Fatalf("GetObject: %v", err)
		}
		defer reader.Close()

		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("data mismatch: got %q, want %q", got, data)
		}
	})

	t.Run("overwrite is idempotent", func(t *testing.T) {
		key := "stream-1/overwrite.m4s"
		original := []byte("original data")
		updated := []byte("updated data")

		if err := store.PutObject(ctx, key, bytes.NewReader(original), int64(len(original))); err != nil {
			t.Fatalf("first PutObject: %v", err)
		}
		if err := store.PutObject(ctx, key, bytes.NewReader(updated), int64(len(updated))); err != nil {
			t.Fatalf("second PutObject: %v", err)
		}

		reader, err := store.GetObject(ctx, key)
		if err != nil {
			t.Fatalf("GetObject after overwrite: %v", err)
		}
		defer reader.Close()

		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, updated) {
			t.Errorf("expected updated data %q, got %q", updated, got)
		}
	})

	t.Run("get nonexistent key returns error", func(t *testing.T) {
		_, err := store.GetObject(ctx, "nonexistent/key.m4s")
		if err == nil {
			t.Fatal("expected error for nonexistent key, got nil")
		}
	})
}
