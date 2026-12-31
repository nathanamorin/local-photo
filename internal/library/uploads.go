package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"os"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/metrics"
	"github.com/nathanamorin/local-photo/internal/paths"
	"github.com/nathanamorin/local-photo/internal/view"
)

// Upload states.
const (
	StateReceiving  = "receiving"  // accepting bytes
	StateFinalizing = "finalizing" // verifying, caching and archiving
	StateCommitted  = "committed"  // verified in cache and archive; the file exists
	StateFailed     = "failed"     // see Error; complete again to retry if Retryable
	StateExpired    = "expired"
	StateAborted    = "aborted"
)

// Upload is a resumable upload session.
type Upload struct {
	ID           uuid.UUID  `json:"id"`
	AlbumID      uuid.UUID  `json:"album_id"`
	AlbumPath    string     `json:"album_path"`
	Catalog      string     `json:"catalog"`
	Path         string     `json:"path"`
	SHA256       string     `json:"sha256"`
	Size         int64      `json:"size"`
	ContentType  string     `json:"content_type"`
	ModifiedAt   *time.Time `json:"modified_at,omitempty"`
	Overwrite    bool       `json:"overwrite"`
	Received     int64      `json:"received"`
	State        string     `json:"state"`
	Error        string     `json:"error,omitempty"`
	Attempts     int        `json:"attempts"`
	Deduplicated bool       `json:"deduplicated"`
	FileID       *uuid.UUID `json:"file_id,omitempty"`
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// Final reports whether the session is finished (successfully or not).
func (u Upload) Final() bool {
	switch u.State {
	case StateCommitted, StateFailed, StateExpired, StateAborted:
		return true
	}
	return false
}

const uploadSelect = `
	SELECT u.id, u.album_id, a.path, u.catalog, u.rel_path, u.sha256, u.size, u.content_type, u.modified_at,
	       u.overwrite, u.received, u.state, u.error, u.attempts, u.deduplicated, u.file_id,
	       u.created_by, u.created_at, u.updated_at
	FROM uploads u JOIN albums a ON a.id = u.album_id`

func scanUpload(row pgx.Row) (Upload, error) {
	var u Upload
	err := row.Scan(&u.ID, &u.AlbumID, &u.AlbumPath, &u.Catalog, &u.Path, &u.SHA256, &u.Size, &u.ContentType, &u.ModifiedAt,
		&u.Overwrite, &u.Received, &u.State, &u.Error, &u.Attempts, &u.Deduplicated, &u.FileID,
		&u.CreatedBy, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// GetUpload returns an upload session.
func (l *Library) GetUpload(ctx context.Context, id uuid.UUID) (Upload, error) {
	return scanUpload(l.db.QueryRow(ctx, uploadSelect+` WHERE u.id = $1`, id))
}

// UploadRequest starts an upload.
type UploadRequest struct {
	Album       string     `json:"album"`
	Catalog     string     `json:"catalog"`
	Path        string     `json:"path"`
	SHA256      string     `json:"sha256"`
	Size        int64      `json:"size"`
	ContentType string     `json:"content_type,omitempty"`
	ModifiedAt  *time.Time `json:"modified_at,omitempty"`
	// Overwrite replaces a different file already at this path (the old
	// version is kept as a deleted file and stays archived).
	Overwrite bool `json:"overwrite,omitempty"`
	// CreateAlbum creates the album if it doesn't exist.
	CreateAlbum bool `json:"create_album,omitempty"`
}

// CreateUpload validates the request and opens an upload session. If the
// exact file is already at that path, or its bytes are already verified
// in the cache and archive, the session is committed immediately
// (State committed, Deduplicated true) and no bytes need to be sent.
func (l *Library) CreateUpload(ctx context.Context, req UploadRequest, user string) (Upload, error) {
	if !l.cfg.Catalogs.Has(req.Catalog) {
		return Upload{}, invalidf("unknown catalog %q (configured: %v)", req.Catalog, l.cfg.Catalogs.Names)
	}
	rel, err := paths.Clean(req.Path)
	if err != nil {
		return Upload{}, invalidf("path: %v", err)
	}
	req.SHA256 = strings.ToLower(strings.TrimSpace(req.SHA256))
	if !cache.ValidSHA256(req.SHA256) {
		return Upload{}, invalidf("sha256 must be 64 hex characters")
	}
	if req.Size < 0 {
		return Upload{}, invalidf("size must be >= 0")
	}
	if req.Size > l.cfg.MaxFileBytes {
		return Upload{}, invalidf("file is %d bytes; the limit is %d", req.Size, l.cfg.MaxFileBytes)
	}
	ct := strings.TrimSpace(req.ContentType)
	if ct == "" {
		ct = mime.TypeByExtension(strings.ToLower(path.Ext(rel)))
	}
	if ct == "" {
		ct = "application/octet-stream"
	}

	var album Album
	if req.CreateAlbum {
		album, _, err = l.CreateAlbum(ctx, req.Album, "", user)
	} else {
		album, err = l.GetAlbumByPath(ctx, req.Album)
		if errors.Is(err, ErrNotFound) {
			err = fmt.Errorf("%w: album %q does not exist (create it first, or set create_album)", ErrNotFound, req.Album)
		}
	}
	if err != nil {
		return Upload{}, err
	}

	// Already there? Same bytes: done. Different bytes: conflict unless
	// overwriting.
	existing, err := l.GetFileByPath(ctx, album.ID, req.Catalog, rel)
	switch {
	case err == nil && existing.SHA256 == req.SHA256:
		return l.insertUpload(ctx, album, req, rel, ct, user, StateCommitted, true, &existing.ID)
	case err == nil && !req.Overwrite:
		return Upload{}, conflictf("%s/%s/%s already exists with different content (sha256 %s); set overwrite to replace it",
			album.Path, req.Catalog, rel, existing.SHA256)
	case err != nil && !errors.Is(err, ErrNotFound):
		return Upload{}, err
	}

	// Bytes already safe in both places? Commit without a transfer.
	if b, err := l.getBlob(ctx, req.SHA256); err == nil && b.Size == req.Size &&
		b.CacheState == "present" && b.ArchiveState == "present" && l.cache.Exists(req.SHA256, req.Size) {
		u, err := l.insertUpload(ctx, album, req, rel, ct, user, StateFinalizing, true, nil)
		if err != nil {
			return u, err
		}
		if err := l.commitFile(ctx, u.ID); err != nil {
			return Upload{}, err
		}
		return l.GetUpload(ctx, u.ID)
	}

	return l.insertUpload(ctx, album, req, rel, ct, user, StateReceiving, false, nil)
}

func (l *Library) insertUpload(ctx context.Context, album Album, req UploadRequest, rel, ct, user, state string,
	dedup bool, fileID *uuid.UUID) (Upload, error) {
	received := int64(0)
	if dedup {
		received = req.Size
	}
	id := uuid.New()
	_, err := l.db.Exec(ctx, `
		INSERT INTO uploads (id, album_id, catalog, rel_path, sha256, size, content_type, modified_at, overwrite,
		                     received, state, deduplicated, file_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		id, album.ID, req.Catalog, rel, req.SHA256, req.Size, ct, req.ModifiedAt, req.Overwrite,
		received, state, dedup, fileID, user)
	if err != nil {
		return Upload{}, err
	}
	if state == StateCommitted {
		metrics.Uploads.WithLabelValues("deduplicated").Inc()
	}
	return l.GetUpload(ctx, id)
}

// ErrOffset is returned when a chunk doesn't start where the session
// left off; the current Upload is returned alongside it so the client can
// resume from Received.
var ErrOffset = errors.New("upload offset mismatch")

// WriteChunk appends bytes at offset (which must equal Received). Bytes
// that arrive before a client disconnect are kept, so the client can
// resume from the returned Received.
func (l *Library) WriteChunk(ctx context.Context, id uuid.UUID, offset int64, body io.Reader) (Upload, error) {
	unlock := l.uploadLocks.Lock(id.String())
	defer unlock()
	u, err := l.GetUpload(ctx, id)
	if err != nil {
		return u, err
	}
	if u.State != StateReceiving {
		return u, conflictf("upload is %s, not receiving", u.State)
	}
	if offset != u.Received {
		return u, fmt.Errorf("%w: offset %d, expected %d", ErrOffset, offset, u.Received)
	}
	f, err := os.OpenFile(l.cache.StagingPath(id.String()), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return u, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return u, err
	}
	remaining := u.Size - offset
	n, copyErr := io.Copy(f, io.LimitReader(body, remaining+1))
	tooLarge := n > remaining
	if tooLarge {
		n = remaining
	}
	if err := f.Truncate(offset + n); err != nil {
		return u, err
	}
	if n > 0 {
		metrics.UploadedBytes.Add(float64(n))
		if _, err := l.db.Exec(ctx, `UPDATE uploads SET received = $2, updated_at = now() WHERE id = $1`, id, offset+n); err != nil {
			return u, err
		}
		u.Received = offset + n
	}
	if tooLarge {
		return u, invalidf("chunk runs past the declared size of %d bytes", u.Size)
	}
	if copyErr != nil {
		return u, fmt.Errorf("receiving chunk: %w", copyErr)
	}
	return u, nil
}

// Complete asks the server to verify, cache and archive a fully received
// upload. It returns immediately with state finalizing; poll GetUpload
// until the state is final. Completing a failed upload retries it.
func (l *Library) Complete(ctx context.Context, id uuid.UUID) (Upload, error) {
	unlock := l.uploadLocks.Lock(id.String())
	defer unlock()
	u, err := l.GetUpload(ctx, id)
	if err != nil {
		return u, err
	}
	switch u.State {
	case StateFinalizing:
		l.enqueue(id)
		return u, nil
	case StateCommitted:
		return u, nil
	case StateReceiving:
		if u.Received != u.Size {
			return u, conflictf("only %d of %d bytes received", u.Received, u.Size)
		}
		if u.Size == 0 { // nothing was written; make sure the staging file exists
			if f, err := os.OpenFile(l.cache.StagingPath(id.String()), os.O_WRONLY|os.O_CREATE, 0o600); err == nil {
				f.Close()
			}
		}
	case StateFailed:
		if !l.canRetry(u) {
			return u, conflictf("upload can't be retried: %s; start a new upload", u.Error)
		}
	default:
		return u, conflictf("upload is %s", u.State)
	}
	if _, err := l.db.Exec(ctx, `UPDATE uploads SET state = 'finalizing', attempts = 0, error = '', updated_at = now() WHERE id = $1`, id); err != nil {
		return u, err
	}
	l.enqueue(id)
	return l.GetUpload(ctx, id)
}

// canRetry reports whether a failed upload still has its bytes somewhere.
func (l *Library) canRetry(u Upload) bool {
	if _, err := os.Stat(l.cache.StagingPath(u.ID.String())); err == nil {
		return true
	}
	return l.cache.Exists(u.SHA256, u.Size)
}

// Abort cancels an upload and discards its staged bytes.
func (l *Library) Abort(ctx context.Context, id uuid.UUID) (Upload, error) {
	unlock := l.uploadLocks.Lock(id.String())
	defer unlock()
	u, err := l.GetUpload(ctx, id)
	if err != nil {
		return u, err
	}
	if u.State == StateCommitted || u.State == StateFinalizing {
		return u, conflictf("upload is already %s", u.State)
	}
	if _, err := l.db.Exec(ctx, `UPDATE uploads SET state = 'aborted', updated_at = now() WHERE id = $1`, id); err != nil {
		return u, err
	}
	_ = os.Remove(l.cache.StagingPath(id.String()))
	return l.GetUpload(ctx, id)
}

// permanentError marks finalization failures that retrying won't fix.
type permanentError struct{ error }

func (l *Library) failUpload(ctx context.Context, id uuid.UUID, err error) {
	slog.Warn("upload failed", "upload", id, "err", err)
	metrics.Uploads.WithLabelValues("failed").Inc()
	if _, dbErr := l.db.Exec(ctx, `UPDATE uploads SET state = 'failed', error = $2, updated_at = now() WHERE id = $1`, id, err.Error()); dbErr != nil {
		slog.Error("marking upload failed", "upload", id, "err", dbErr)
	}
}

// finalize runs one finalization attempt for an upload:
//
//  1. hash the staged bytes and compare with the declared SHA-256/size
//  2. move them into the content-addressed cache (atomic rename + fsync)
//  3. upload to the archive with Content-MD5 and verify the stored object
//  4. in one transaction, create the file row and mark the upload committed
//  5. link it into the symlinked view (if it's in the view catalog)
//
// Transient failures (archive outage) are retried with backoff;
// permanent ones fail the upload with an explanation.
func (l *Library) finalize(ctx context.Context, id uuid.UUID) {
	unlock := l.uploadLocks.Lock(id.String())
	defer unlock()
	u, err := l.GetUpload(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			slog.Error("loading upload", "upload", id, "err", err)
		}
		return
	}
	if u.State != StateFinalizing {
		return
	}
	err = l.finalizeSteps(ctx, u)
	if err == nil {
		metrics.Uploads.WithLabelValues("committed").Inc()
		return
	}
	if ctx.Err() != nil {
		return // shutting down; resumes on restart
	}
	var perm permanentError
	if errors.As(err, &perm) || errors.Is(err, ErrConflict) {
		l.failUpload(ctx, id, err)
		return
	}
	attempts := u.Attempts + 1
	if attempts >= l.cfg.MaxFinalizeAttempts {
		l.failUpload(ctx, id, fmt.Errorf("gave up after %d attempts: %w", attempts, err))
		return
	}
	slog.Warn("upload finalization failed; will retry", "upload", id, "attempt", attempts, "err", err)
	if _, dbErr := l.db.Exec(ctx, `UPDATE uploads SET attempts = $2, error = $3, updated_at = now() WHERE id = $1`,
		id, attempts, err.Error()); dbErr != nil {
		slog.Error("recording upload retry", "upload", id, "err", dbErr)
	}
}

func (l *Library) finalizeSteps(ctx context.Context, u Upload) error {
	if err := l.ingestStaged(ctx, u); err != nil {
		return err
	}
	if err := l.ensureArchived(ctx, u.SHA256); err != nil {
		return err
	}
	return l.commitFile(ctx, u.ID)
}

// ingestStaged verifies the staged bytes and moves them into the cache.
func (l *Library) ingestStaged(ctx context.Context, u Upload) error {
	staging := l.cache.StagingPath(u.ID.String())
	unlock := l.blobLocks.Lock(u.SHA256)
	defer unlock()

	if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
		// A previous attempt already moved the bytes into the cache.
		if _, verr := l.cache.Verify(u.SHA256, u.Size); verr != nil {
			return permanentError{fmt.Errorf("staged upload data is gone and the cache has no valid copy (%v); upload again", verr)}
		}
		return l.upsertBlobCached(ctx, u.SHA256, u.Size, "")
	}
	d, err := cache.HashFile(staging)
	if err != nil {
		return err
	}
	if d.SHA256 != u.SHA256 || d.Size != u.Size {
		_ = os.Remove(staging)
		return permanentError{fmt.Errorf("received bytes hash to sha256 %s (%d bytes) but the client declared %s (%d bytes); upload again",
			d.SHA256, d.Size, u.SHA256, u.Size)}
	}
	if err := l.cache.Commit(staging, u.SHA256, u.Size); err != nil {
		return fmt.Errorf("writing to cache: %w", err)
	}
	return l.upsertBlobCached(ctx, u.SHA256, u.Size, d.MD5)
}

func (l *Library) upsertBlobCached(ctx context.Context, sha string, size int64, md5hex string) error {
	if md5hex == "" {
		d, err := cache.HashFile(l.cache.Path(sha))
		if err != nil {
			return err
		}
		md5hex = d.MD5
	}
	_, err := l.db.Exec(ctx, `
		INSERT INTO blobs (sha256, size, md5, cache_state, cache_verified_at)
		VALUES ($1, $2, $3, 'present', now())
		ON CONFLICT (sha256) DO UPDATE SET cache_state = 'present', cache_verified_at = now()`,
		sha, size, md5hex)
	return err
}

type blob struct {
	SHA256            string
	Size              int64
	MD5               string
	CacheState        string
	CacheVerifiedAt   *time.Time
	ArchiveState      string
	ArchiveVerifiedAt *time.Time
}

func (l *Library) getBlob(ctx context.Context, sha string) (blob, error) {
	var b blob
	err := l.db.QueryRow(ctx, `SELECT sha256, size, md5, cache_state, cache_verified_at, archive_state, archive_verified_at
		FROM blobs WHERE sha256 = $1`, sha).Scan(&b.SHA256, &b.Size, &b.MD5, &b.CacheState, &b.CacheVerifiedAt,
		&b.ArchiveState, &b.ArchiveVerifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

func (l *Library) setCacheState(ctx context.Context, sha, state string) error {
	var err error
	if state == "present" {
		_, err = l.db.Exec(ctx, `UPDATE blobs SET cache_state = 'present', cache_verified_at = now() WHERE sha256 = $1`, sha)
	} else {
		_, err = l.db.Exec(ctx, `UPDATE blobs SET cache_state = $2 WHERE sha256 = $1`, sha, state)
	}
	return err
}

// ensureArchived uploads a cached blob to the archive unless it's already
// there and verified, then verifies the stored object.
func (l *Library) ensureArchived(ctx context.Context, sha string) error {
	unlock := l.blobLocks.Lock(sha)
	defer unlock()
	b, err := l.getBlob(ctx, sha)
	if err != nil {
		return err
	}
	if b.ArchiveState == "present" {
		return nil
	}
	// It may already be there (e.g. a previous attempt's PUT succeeded but
	// the database update didn't): verify instead of re-uploading.
	if info, err := l.archive.Stat(ctx, sha); err == nil {
		if archive.CheckInfo(info, sha, b.MD5, b.Size) == nil && (!l.cfg.DeepVerifyArchive || l.deepVerifyArchive(ctx, b) == nil) {
			return l.markArchived(ctx, sha, info.Key)
		}
	}
	f, err := l.cache.Open(sha)
	if err != nil {
		return fmt.Errorf("opening cached blob for archiving: %w", err)
	}
	defer f.Close()
	info, err := l.archive.Put(ctx, sha, b.MD5, b.Size, f)
	archiveOp("put", err)
	if err != nil {
		return fmt.Errorf("uploading to archive: %w", err)
	}
	stat, err := l.archive.Stat(ctx, sha)
	archiveOp("stat", err)
	if err != nil {
		return fmt.Errorf("verifying archived object: %w", err)
	}
	if stat.ETag == "" {
		stat.ETag = info.ETag
	}
	if err := archive.CheckInfo(stat, sha, b.MD5, b.Size); err != nil {
		l.recordEvent(ctx, sha, "archive", "mismatch_after_put", err.Error())
		return err
	}
	if l.cfg.DeepVerifyArchive {
		if err := l.deepVerifyArchive(ctx, b); err != nil {
			l.recordEvent(ctx, sha, "archive", "mismatch_after_put", err.Error())
			return err
		}
	}
	return l.markArchived(ctx, sha, info.Key)
}

func (l *Library) markArchived(ctx context.Context, sha, key string) error {
	_, err := l.db.Exec(ctx, `UPDATE blobs SET archive_state = 'present', archive_key = $2, archive_verified_at = now()
		WHERE sha256 = $1`, sha, key)
	return err
}

// deepVerifyArchive downloads an archived object and re-hashes it.
func (l *Library) deepVerifyArchive(ctx context.Context, b blob) error {
	r, err := l.archive.Get(ctx, b.SHA256)
	archiveOp("get", err)
	if err != nil {
		return err
	}
	defer r.Close()
	d, err := cache.HashReader(r)
	if err != nil {
		return err
	}
	if d.SHA256 != b.SHA256 || d.Size != b.Size {
		return fmt.Errorf("%w: archived bytes hash to %s (%d bytes)", archive.ErrMismatch, d.SHA256, d.Size)
	}
	return nil
}

// commitFile creates the file row for a finalizing upload whose bytes are
// verified in both the cache and the archive, and marks it committed.
func (l *Library) commitFile(ctx context.Context, uploadID uuid.UUID) error {
	var u Upload
	err := pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		var err error
		u, err = scanUpload(tx.QueryRow(ctx, uploadSelect+` WHERE u.id = $1 FOR UPDATE OF u`, uploadID))
		if err != nil {
			return err
		}
		if u.State != StateFinalizing {
			return nil
		}
		var cacheState, archiveState string
		if err := tx.QueryRow(ctx, `SELECT cache_state, archive_state FROM blobs WHERE sha256 = $1 FOR SHARE`, u.SHA256).
			Scan(&cacheState, &archiveState); err != nil {
			return err
		}
		if cacheState != "present" || archiveState != "present" {
			return fmt.Errorf("blob not verified in both places yet (cache %s, archive %s)", cacheState, archiveState)
		}
		var existingID uuid.UUID
		var existingSHA string
		err = tx.QueryRow(ctx, `SELECT id, sha256 FROM files
			WHERE album_id = $1 AND catalog = $2 AND rel_path = $3 AND deleted_at IS NULL FOR UPDATE`,
			u.AlbumID, u.Catalog, u.Path).Scan(&existingID, &existingSHA)
		switch {
		case err == nil && existingSHA == u.SHA256:
			_, err = tx.Exec(ctx, `UPDATE uploads SET state = 'committed', file_id = $2, error = '', updated_at = now() WHERE id = $1`,
				u.ID, existingID)
			u.FileID = &existingID
			return err
		case err == nil && !u.Overwrite:
			return conflictf("%s/%s/%s was created with different content while this upload was in progress", u.AlbumPath, u.Catalog, u.Path)
		case err == nil:
			// Overwrite: the old version is kept as a deleted row (its bytes
			// stay archived); the view link is repointed below.
			if _, err := tx.Exec(ctx, `UPDATE files SET deleted_at = now(), deleted_by = $2 WHERE id = $1`, existingID, u.CreatedBy); err != nil {
				return err
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		fileID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO files (id, album_id, catalog, rel_path, sha256, size, content_type, modified_at, uploaded_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			fileID, u.AlbumID, u.Catalog, u.Path, u.SHA256, u.Size, u.ContentType, u.ModifiedAt, u.CreatedBy); err != nil {
			if isUniqueViolation(err) {
				return conflictf("another upload created %s/%s/%s concurrently", u.AlbumPath, u.Catalog, u.Path)
			}
			return err
		}
		u.FileID = &fileID
		_, err = tx.Exec(ctx, `UPDATE uploads SET state = 'committed', file_id = $2, error = '', updated_at = now() WHERE id = $1`,
			u.ID, fileID)
		return err
	})
	if err != nil {
		return err
	}
	if u.Catalog == l.cfg.Catalogs.View {
		logViewErr(l.view.Link(view.Entry{AlbumPath: u.AlbumPath, RelPath: u.Path, SHA256: u.SHA256}))
	}
	return nil
}

func archiveOp(op string, err error) {
	result := "ok"
	switch {
	case errors.Is(err, archive.ErrMismatch):
		result = "mismatch"
	case errors.Is(err, archive.ErrNotFound):
		result = "not_found"
	case err != nil:
		result = "error"
	}
	metrics.ArchiveOps.WithLabelValues(op, result).Inc()
}

func integrityEvent(target, kind string) {
	metrics.IntegrityEvents.WithLabelValues(target, kind).Inc()
}
