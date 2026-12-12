package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Attachments (screenshots, files agents post) live in an object store,
// not in SQLite. The database keeps an index: which bucket and key hold each
// attachment, plus its name, type, size, and checksum (see the attachments
// table). Every attachment records its own bucket, so moving new uploads to
// another bucket, or another S3 provider, never strands old ones.
//
// In production the hub talks S3 to a local S3-compatible server on its own
// VM (versitygw, see deploy/). Anything that speaks S3 works: point
// HUB_S3_ENDPOINT at AWS, R2, B2, MinIO, Garage, ...

// BlobStore is the minimal object-store API the hub needs.
type BlobStore interface {
	Put(ctx context.Context, bucket, key, contentType string, body io.ReadSeeker, size int64) error
	Get(ctx context.Context, bucket, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, bucket, key string) error
}

var ErrBlobNotFound = errors.New("blob not found")

// Blobs pairs a store with the placement policy for new uploads.
type Blobs struct {
	store     BlobStore
	bucket    string // where new attachments go
	maxUpload int64
	// Retention for new uploads; 0 keeps them forever. Recorded per
	// attachment as expires_at so a future sweeper (or the bucket's own
	// lifecycle rules) can act on it. Nothing deletes blobs yet.
	retention time.Duration
}

// Placement is where one upload goes.
type Placement struct {
	Bucket    string
	Key       string
	ExpiresAt *int64
}

// place chooses the bucket and key for a new attachment. Keys are grouped
// by thread so a thread's files can be listed or expired together.
func (b *Blobs) place(threadID int64, name string) Placement {
	r := make([]byte, 8)
	rand.Read(r)
	p := Placement{
		Bucket: b.bucket,
		Key:    fmt.Sprintf("threads/%d/%s-%s", threadID, hex.EncodeToString(r), safeName(name)),
	}
	if b.retention > 0 {
		exp := time.Now().Add(b.retention).UnixMilli()
		p.ExpiresAt = &exp
	}
	return p
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(name string) string {
	name = unsafeChars.ReplaceAllString(path.Base(strings.ReplaceAll(name, `\`, "/")), "_")
	name = strings.Trim(name, "._")
	if name == "" {
		name = "file"
	}
	if len(name) > 80 {
		name = name[len(name)-80:]
	}
	return name
}

// loadBlobs configures attachment storage from the environment:
//
//	HUB_S3_ENDPOINT    S3 endpoint, e.g. http://127.0.0.1:7070 (empty: AWS)
//	HUB_S3_BUCKET      bucket for new attachments (required to enable S3)
//	HUB_S3_REGION      default us-east-1
//	HUB_S3_ACCESS_KEY, HUB_S3_SECRET_KEY  (or HUB_S3_SECRET_KEY_FILE)
//	HUB_S3_PATH_STYLE  "false" for virtual-hosted buckets (default true with a custom endpoint)
//	HUB_BLOB_DIR       store blobs in a local directory instead (development)
//	HUB_MAX_UPLOAD     max attachment size in bytes (default 25 MiB)
//	HUB_BLOB_RETENTION e.g. 720h; recorded as each attachment's expiry
//
// With none of these set, attachments are disabled.
func loadBlobs(ctx context.Context) (*Blobs, error) {
	b := &Blobs{maxUpload: 25 << 20}
	if v := os.Getenv("HUB_MAX_UPLOAD"); v != "" {
		if _, err := fmt.Sscan(v, &b.maxUpload); err != nil || b.maxUpload <= 0 {
			return nil, fmt.Errorf("HUB_MAX_UPLOAD: bad size %q", v)
		}
	}
	if v := os.Getenv("HUB_BLOB_RETENTION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("HUB_BLOB_RETENTION: %w", err)
		}
		b.retention = d
	}
	switch {
	case os.Getenv("HUB_S3_BUCKET") != "":
		secret := os.Getenv("HUB_S3_SECRET_KEY")
		if f := os.Getenv("HUB_S3_SECRET_KEY_FILE"); f != "" {
			raw, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("HUB_S3_SECRET_KEY_FILE: %w", err)
			}
			secret = strings.TrimSpace(string(raw))
		}
		endpoint := os.Getenv("HUB_S3_ENDPOINT")
		s, err := newS3Store(s3Config{
			Endpoint:  endpoint,
			Region:    env("HUB_S3_REGION", "us-east-1"),
			AccessKey: os.Getenv("HUB_S3_ACCESS_KEY"),
			SecretKey: secret,
			PathStyle: env("HUB_S3_PATH_STYLE", fmt.Sprint(endpoint != "")) == "true",
		})
		if err != nil {
			return nil, err
		}
		b.store, b.bucket = s, os.Getenv("HUB_S3_BUCKET")
		if err := s.ensureBucket(ctx, b.bucket); err != nil {
			return nil, fmt.Errorf("S3 bucket %s: %w", b.bucket, err)
		}
	case os.Getenv("HUB_BLOB_DIR") != "":
		b.store, b.bucket = &dirStore{root: os.Getenv("HUB_BLOB_DIR")}, "local"
	default:
		return nil, nil
	}
	return b, nil
}

// ---------- S3 ----------

type s3Config struct {
	Endpoint, Region, AccessKey, SecretKey string
	PathStyle                              bool
}

type s3Store struct{ c *s3.Client }

func newS3Store(cfg s3Config) (*s3Store, error) {
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3: HUB_S3_ACCESS_KEY and HUB_S3_SECRET_KEY are required")
	}
	c := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		// Only send checksums when an operation requires them: many
		// S3-compatible servers reject the SDK's newer default checksums.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	})
	return &s3Store{c: c}, nil
}

func (s *s3Store) ensureBucket(ctx context.Context, bucket string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := s.c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &bucket}); err == nil {
		return nil
	}
	_, err := s.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket})
	var owned *types.BucketAlreadyOwnedByYou
	var exists *types.BucketAlreadyExists
	if errors.As(err, &owned) || errors.As(err, &exists) {
		return nil
	}
	return err
}

func (s *s3Store) Put(ctx context.Context, bucket, key, contentType string, body io.ReadSeeker, size int64) error {
	_, err := s.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &bucket, Key: &key, Body: body,
		ContentType: &contentType, ContentLength: &size,
	})
	return err
}

func (s *s3Store) Get(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, ErrBlobNotFound
		}
		return nil, err
	}
	return out.Body, nil
}

func (s *s3Store) Delete(ctx context.Context, bucket, key string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key})
	return err
}

// ---------- local directory (development and tests) ----------

type dirStore struct{ root string }

func (d *dirStore) path(bucket, key string) (string, error) {
	p := filepath.Join(d.root, bucket, filepath.FromSlash(key))
	if !strings.HasPrefix(p, filepath.Clean(d.root)+string(filepath.Separator)) {
		return "", fmt.Errorf("bad key %q", key)
	}
	return p, nil
}

func (d *dirStore) Put(_ context.Context, bucket, key, _ string, body io.ReadSeeker, _ int64) error {
	p, err := d.path(bucket, key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (d *dirStore) Get(_ context.Context, bucket, key string) (io.ReadCloser, error) {
	p, err := d.path(bucket, key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	return f, err
}

func (d *dirStore) Delete(_ context.Context, bucket, key string) error {
	p, err := d.path(bucket, key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
