// Package archive stores blobs in an S3-compatible object store (Backblaze
// B2 in the reference deployment, SeaweedFS for local development) and
// verifies them.
//
// Objects are content-addressed: <prefix>/sha256/<aa>/<bb>/<sha256>. Every
// upload is a single PUT with Content-MD5, so the store itself rejects
// bytes corrupted in transit, and carries the SHA-256 as object metadata.
// After the PUT the object is stat'ed and its size, metadata and ETag
// checked; optionally it is downloaded again and re-hashed.
package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// shaMetaKey is the user-metadata key carrying the blob's SHA-256.
const shaMetaKey = "Sha256"

// maxSinglePut is S3's single-PUT size limit. Larger blobs fall back to a
// multipart upload (still verified afterwards by size + metadata, and by
// re-hashing when deep verification is on).
const maxSinglePut = 5 << 30

// ErrNotFound means the object doesn't exist.
var ErrNotFound = errors.New("object not found in archive")

// ErrMismatch means the stored object doesn't match the expected blob.
var ErrMismatch = errors.New("archived object does not match blob")

// Info describes a stored object.
type Info struct {
	Key    string
	Size   int64
	SHA256 string // from metadata
	ETag   string
}

// Store is the object store used for the archive.
type Store interface {
	// Put uploads size bytes from r as the blob sha (md5 is its hex MD5,
	// sent as Content-MD5).
	Put(ctx context.Context, sha, md5hex string, size int64, r io.Reader) (Info, error)
	// Stat returns the stored object's info, or ErrNotFound.
	Stat(ctx context.Context, sha string) (Info, error)
	// Get opens the stored object for reading.
	Get(ctx context.Context, sha string) (io.ReadCloser, error)
	// PutRaw writes an arbitrary (non-blob) object, e.g. a manifest.
	PutRaw(ctx context.Context, key, contentType string, data []byte) error
	// Key returns the object key for a blob.
	Key(sha string) string
}

// CheckInfo validates stat results against what we expect. ETag is only a
// plain MD5 for single-part uploads, so it is compared only when it looks
// like one.
func CheckInfo(info Info, sha, md5hex string, size int64) error {
	if info.Size != size {
		return fmt.Errorf("%w: size %d, want %d", ErrMismatch, info.Size, size)
	}
	if info.SHA256 != "" && info.SHA256 != sha {
		return fmt.Errorf("%w: sha256 metadata %s, want %s", ErrMismatch, info.SHA256, sha)
	}
	etag := strings.Trim(info.ETag, `"`)
	if md5hex != "" && len(etag) == 32 && !strings.Contains(etag, "-") && etag != md5hex {
		return fmt.Errorf("%w: etag %s, want md5 %s", ErrMismatch, etag, md5hex)
	}
	return nil
}

func blobKey(prefix, sha string) string {
	return path.Join(prefix, "sha256", sha[0:2], sha[2:4], sha)
}

// S3Config configures an S3-compatible store.
type S3Config struct {
	Endpoint  string // host[:port], no scheme
	UseSSL    bool
	Region    string
	Bucket    string
	Prefix    string
	AccessKey string
	SecretKey string
}

// S3 is a Store backed by minio-go.
type S3 struct {
	client *minio.Client
	bucket string
	prefix string
}

// NewS3 connects to an S3-compatible endpoint.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("archive endpoint and bucket are required")
	}
	ep := strings.TrimPrefix(strings.TrimPrefix(cfg.Endpoint, "https://"), "http://")
	client, err := minio.New(ep, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, err
	}
	return &S3{client: client, bucket: cfg.Bucket, prefix: strings.Trim(cfg.Prefix, "/")}, nil
}

// Key implements Store.
func (s *S3) Key(sha string) string { return blobKey(s.prefix, sha) }

// CheckBucket verifies the bucket is reachable with these credentials,
// creating it when create is set (local development).
func (s *S3) CheckBucket(ctx context.Context, create bool) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return err
	}
	if !ok && create {
		return s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
	}
	if !ok {
		return fmt.Errorf("bucket %q does not exist", s.bucket)
	}
	return nil
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, sha, md5hex string, size int64, r io.Reader) (Info, error) {
	opts := minio.PutObjectOptions{
		ContentType:  "application/octet-stream",
		UserMetadata: map[string]string{shaMetaKey: sha},
	}
	// Content-MD5 on every request: the store verifies the bytes it received
	// and rejects the PUT on a mismatch. When r is an *os.File (the cache
	// always passes one) minio-go hashes it via ReadAt and seeks back, so
	// nothing is buffered in memory.
	opts.SendContentMd5 = true
	if size <= maxSinglePut {
		// One PUT, so the ETag is the object's plain MD5 and can be checked.
		opts.DisableMultipart = true
	} else {
		opts.PartSize = 256 << 20
	}
	key := s.Key(sha)
	up, err := s.client.PutObject(ctx, s.bucket, key, r, size, opts)
	if err != nil {
		return Info{}, err
	}
	return Info{Key: key, Size: up.Size, SHA256: sha, ETag: up.ETag}, nil
}

// Stat implements Store.
func (s *S3) Stat(ctx context.Context, sha string) (Info, error) {
	key := s.Key(sha)
	oi, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			return Info{}, ErrNotFound
		}
		return Info{}, err
	}
	meta := oi.UserMetadata[shaMetaKey]
	if meta == "" {
		meta = oi.Metadata.Get("X-Amz-Meta-Sha256")
	}
	return Info{Key: key, Size: oi.Size, SHA256: meta, ETag: oi.ETag}, nil
}

// Get implements Store.
func (s *S3) Get(ctx context.Context, sha string) (io.ReadCloser, error) {
	if _, err := s.Stat(ctx, sha); err != nil {
		return nil, err
	}
	return s.client.GetObject(ctx, s.bucket, s.Key(sha), minio.GetObjectOptions{})
}

// PutRaw implements Store.
func (s *S3) PutRaw(ctx context.Context, key, contentType string, data []byte) error {
	_, err := s.client.PutObject(ctx, s.bucket, path.Join(s.prefix, key), bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType, SendContentMd5: true})
	return err
}

// Memory is an in-memory Store for tests and local development.
type Memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]string
	// FailPuts makes the next N Put calls fail (for testing retries).
	FailPuts int
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{objects: map[string][]byte{}, meta: map[string]string{}}
}

// Key implements Store.
func (m *Memory) Key(sha string) string { return blobKey("mem", sha) }

// Put implements Store.
func (m *Memory) Put(_ context.Context, sha, md5hex string, size int64, r io.Reader) (Info, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Info{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailPuts > 0 {
		m.FailPuts--
		return Info{}, errors.New("simulated archive outage")
	}
	if int64(len(data)) != size {
		return Info{}, fmt.Errorf("short body: %d of %d bytes", len(data), size)
	}
	m.objects[m.Key(sha)] = data
	m.meta[m.Key(sha)] = sha
	return Info{Key: m.Key(sha), Size: size, SHA256: sha, ETag: md5hex}, nil
}

// Stat implements Store.
func (m *Memory) Stat(_ context.Context, sha string) (Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[m.Key(sha)]
	if !ok {
		return Info{}, ErrNotFound
	}
	return Info{Key: m.Key(sha), Size: int64(len(data)), SHA256: m.meta[m.Key(sha)]}, nil
}

// Get implements Store.
func (m *Memory) Get(_ context.Context, sha string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[m.Key(sha)]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

// PutRaw implements Store.
func (m *Memory) PutRaw(_ context.Context, key, _ string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
	return nil
}

// Corrupt overwrites a stored blob (for testing).
func (m *Memory) Corrupt(sha string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[m.Key(sha)] = data
}

// Delete removes a stored blob (for testing).
func (m *Memory) Delete(sha string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, m.Key(sha))
}

// Raw returns a raw object (for testing).
func (m *Memory) Raw(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.objects[key]
	return d, ok
}
