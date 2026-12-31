// Package library is local-photo's core: albums (organized in
// directories), the catalogs inside them, files, and the resumable upload
// pipeline that only reports success once a file's bytes are verified in
// both the local cache and the archive object store.
package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/catalog"
	"github.com/nathanamorin/local-photo/internal/view"
)

// Errors returned by the library; the API maps them to HTTP statuses.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid request")
)

func invalidf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func conflictf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, a...))
}

// Config tunes the library.
type Config struct {
	Catalogs catalog.Set
	// MaxFileBytes caps a single upload.
	MaxFileBytes int64
	// DeepVerifyArchive re-downloads and re-hashes every object right
	// after uploading it (doubles archive traffic).
	DeepVerifyArchive bool
	// FinalizeWorkers is how many uploads are finalized concurrently.
	FinalizeWorkers int
	// MaxFinalizeAttempts before an upload is marked failed (it can be
	// retried by completing it again).
	MaxFinalizeAttempts int
	// UploadExpiry: receiving sessions idle this long are expired.
	UploadExpiry time.Duration
	// CacheMaxBytes enables LRU eviction of archived, non-view blobs when
	// the cache grows past it (0 = never evict).
	CacheMaxBytes int64
	// CacheReverify / ArchiveReverify: how often each blob is re-checked.
	CacheReverify   time.Duration
	ArchiveReverify time.Duration
	// DeepScrubArchive re-downloads objects during scrubs instead of only
	// checking size/metadata.
	DeepScrubArchive bool
	// ScrubBytesPerRun bounds how much data one scrub pass re-hashes.
	ScrubBytesPerRun int64
}

func (c *Config) defaults() {
	if c.MaxFileBytes <= 0 {
		c.MaxFileBytes = 50 << 30
	}
	if c.FinalizeWorkers <= 0 {
		c.FinalizeWorkers = 4
	}
	if c.MaxFinalizeAttempts <= 0 {
		c.MaxFinalizeAttempts = 8
	}
	if c.UploadExpiry <= 0 {
		c.UploadExpiry = 48 * time.Hour
	}
	if c.CacheReverify <= 0 {
		c.CacheReverify = 30 * 24 * time.Hour
	}
	if c.ArchiveReverify <= 0 {
		c.ArchiveReverify = 30 * 24 * time.Hour
	}
	if c.ScrubBytesPerRun <= 0 {
		c.ScrubBytesPerRun = 50 << 30
	}
}

// Library ties the database, cache, archive and view together.
type Library struct {
	db      *pgxpool.Pool
	cache   *cache.Cache
	archive archive.Store
	view    *view.View
	cfg     Config

	blobLocks   keyedMutex
	uploadLocks keyedMutex

	queue    chan uuid.UUID
	inflight sync.Map // upload ID -> struct{}
	wg       sync.WaitGroup

	now func() time.Time
}

// New returns a Library. v may be nil (view disabled).
func New(db *pgxpool.Pool, c *cache.Cache, a archive.Store, v *view.View, cfg Config) *Library {
	cfg.defaults()
	return &Library{
		db: db, cache: c, archive: a, view: v, cfg: cfg,
		queue: make(chan uuid.UUID, 1024),
		now:   time.Now,
	}
}

// Catalogs returns the configured catalog set.
func (l *Library) Catalogs() catalog.Set { return l.cfg.Catalogs }

// MaxFileBytes returns the per-file upload limit.
func (l *Library) MaxFileBytes() int64 { return l.cfg.MaxFileBytes }

// Start launches the upload finalizer workers and requeues uploads that
// were mid-finalization when the process last stopped. Stop by
// cancelling ctx, then call Wait.
func (l *Library) Start(ctx context.Context) {
	for i := 0; i < l.cfg.FinalizeWorkers; i++ {
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case id := <-l.queue:
					l.finalize(ctx, id)
					l.inflight.Delete(id)
				}
			}
		}()
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.requeueFinalizing(ctx)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.requeueFinalizing(ctx)
			}
		}
	}()
}

// Wait blocks until background workers have exited.
func (l *Library) Wait() { l.wg.Wait() }

// enqueue schedules an upload for finalization unless it is already queued.
func (l *Library) enqueue(id uuid.UUID) {
	if _, loaded := l.inflight.LoadOrStore(id, struct{}{}); loaded {
		return
	}
	select {
	case l.queue <- id:
	default:
		// Queue full; the periodic requeue picks it up later.
		l.inflight.Delete(id)
	}
}

// requeueFinalizing re-enqueues finalizing uploads whose retry backoff has
// elapsed (exponential in the attempt count, capped at 10 minutes).
func (l *Library) requeueFinalizing(ctx context.Context) {
	rows, err := l.db.Query(ctx, `
		SELECT id FROM uploads
		WHERE state = 'finalizing'
		  AND (attempts = 0
		       OR updated_at < now() - make_interval(secs => LEAST(600, 5 * power(2, attempts))))
		ORDER BY updated_at LIMIT 500`)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("listing finalizing uploads", "err", err)
		}
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		slog.Error("listing finalizing uploads", "err", err)
		return
	}
	for _, id := range ids {
		l.enqueue(id)
	}
}

// keyedMutex serializes work per key (blob digest, upload ID). The server
// runs as a single replica (the cache volume is ReadWriteOnce), so an
// in-process lock is sufficient.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedEntry{}
	}
	e := k.locks[key]
	if e == nil {
		e = &keyedEntry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// recordEvent logs an integrity event (verification failure or repair).
func (l *Library) recordEvent(ctx context.Context, sha, target, kind, detail string) {
	slog.Warn("integrity event", "sha256", sha, "target", target, "kind", kind, "detail", detail)
	if _, err := l.db.Exec(ctx, `INSERT INTO integrity_events (sha256, target, kind, detail) VALUES ($1, $2, $3, $4)`,
		sha, target, kind, detail); err != nil {
		slog.Error("recording integrity event", "err", err)
	}
	integrityEvent(target, kind)
}
