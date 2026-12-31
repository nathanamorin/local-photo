package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/paths"
	"github.com/nathanamorin/local-photo/internal/view"
)

// File is a live file in one catalog of an album.
type File struct {
	ID          uuid.UUID  `json:"id"`
	AlbumID     uuid.UUID  `json:"album_id"`
	AlbumPath   string     `json:"album_path"`
	Catalog     string     `json:"catalog"`
	Path        string     `json:"path"`
	Name        string     `json:"name"`
	SHA256      string     `json:"sha256"`
	Size        int64      `json:"size"`
	ContentType string     `json:"content_type"`
	ModifiedAt  *time.Time `json:"modified_at,omitempty"`
	UploadedBy  string     `json:"uploaded_by"`
	CreatedAt   time.Time  `json:"created_at"`
	// Storage state of the underlying bytes.
	CacheState        string     `json:"cache_state"`
	CacheVerifiedAt   *time.Time `json:"cache_verified_at,omitempty"`
	ArchiveState      string     `json:"archive_state"`
	ArchiveVerifiedAt *time.Time `json:"archive_verified_at,omitempty"`
}

const fileSelect = `
	SELECT f.id, f.album_id, a.path, f.catalog, f.rel_path, f.sha256, f.size, f.content_type,
	       f.modified_at, f.uploaded_by, f.created_at,
	       b.cache_state, b.cache_verified_at, b.archive_state, b.archive_verified_at
	FROM files f
	JOIN albums a ON a.id = f.album_id
	JOIN blobs b ON b.sha256 = f.sha256`

func scanFile(row pgx.Row) (File, error) {
	var f File
	err := row.Scan(&f.ID, &f.AlbumID, &f.AlbumPath, &f.Catalog, &f.Path, &f.SHA256, &f.Size, &f.ContentType,
		&f.ModifiedAt, &f.UploadedBy, &f.CreatedAt,
		&f.CacheState, &f.CacheVerifiedAt, &f.ArchiveState, &f.ArchiveVerifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	f.Name = paths.Base(f.Path)
	return f, err
}

func collectFiles(rows pgx.Rows, err error) ([]File, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []File{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// ListFiles lists an album's live files, optionally limited to one catalog
// and to paths under prefix.
func (l *Library) ListFiles(ctx context.Context, albumID uuid.UUID, catalogName, prefix string) ([]File, error) {
	p, err := paths.CleanOptional(prefix)
	if err != nil {
		return nil, invalidf("prefix: %v", err)
	}
	if catalogName != "" && !l.cfg.Catalogs.Has(catalogName) {
		// Files may remain in a catalog that was removed from the config;
		// still let them be listed.
		var n int
		if err := l.db.QueryRow(ctx, `SELECT count(*) FROM files WHERE album_id = $1 AND catalog = $2 AND deleted_at IS NULL`,
			albumID, catalogName).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, invalidf("unknown catalog %q (configured: %v)", catalogName, l.cfg.Catalogs.Names)
		}
	}
	return collectFiles(l.db.Query(ctx, fileSelect+`
		WHERE f.album_id = $1 AND f.deleted_at IS NULL
		  AND ($2 = '' OR f.catalog = $2)
		  AND ($3 = '' OR left(f.rel_path, length($3) + 1) = $3 || '/')
		ORDER BY f.catalog, f.rel_path`, albumID, catalogName, p))
}

// GetFile returns one live file.
func (l *Library) GetFile(ctx context.Context, id uuid.UUID) (File, error) {
	return scanFile(l.db.QueryRow(ctx, fileSelect+` WHERE f.id = $1 AND f.deleted_at IS NULL`, id))
}

// GetFileByPath returns the live file at album/catalog/path.
func (l *Library) GetFileByPath(ctx context.Context, albumID uuid.UUID, catalogName, relPath string) (File, error) {
	p, err := paths.Clean(relPath)
	if err != nil {
		return File{}, invalidf("%v", err)
	}
	return scanFile(l.db.QueryRow(ctx, fileSelect+`
		WHERE f.album_id = $1 AND f.catalog = $2 AND f.rel_path = $3 AND f.deleted_at IS NULL`, albumID, catalogName, p))
}

// FindByHash lists every live file with the given content.
func (l *Library) FindByHash(ctx context.Context, sha string) ([]File, error) {
	if !cache.ValidSHA256(sha) {
		return nil, invalidf("sha256 must be 64 lowercase hex characters")
	}
	return collectFiles(l.db.Query(ctx, fileSelect+` WHERE f.sha256 = $1 AND f.deleted_at IS NULL ORDER BY a.path, f.rel_path`, sha))
}

// DeleteFile soft-deletes a file. Its bytes stay archived (and cached
// until evicted), so a delete can be undone by re-uploading.
func (l *Library) DeleteFile(ctx context.Context, id uuid.UUID, user string) (File, error) {
	f, err := l.GetFile(ctx, id)
	if err != nil {
		return f, err
	}
	tag, err := l.db.Exec(ctx, `UPDATE files SET deleted_at = now(), deleted_by = $2 WHERE id = $1 AND deleted_at IS NULL`, id, user)
	if err != nil {
		return f, err
	}
	if tag.RowsAffected() == 0 {
		return f, ErrNotFound
	}
	if f.Catalog == l.cfg.Catalogs.View {
		logViewErr(l.view.Unlink(f.AlbumPath, f.Path))
	}
	return f, nil
}

// Open returns the file's bytes, restoring them into the cache from the
// archive (and verifying them) first if they aren't cached. The caller
// closes the file.
func (l *Library) Open(ctx context.Context, f File) (*os.File, error) {
	_, _ = l.db.Exec(ctx, `UPDATE blobs SET last_accessed_at = now() WHERE sha256 = $1 AND last_accessed_at < now() - interval '1 hour'`, f.SHA256)
	if r, err := l.cache.Open(f.SHA256); err == nil {
		return r, nil
	} else if !errors.Is(err, cache.ErrNotCached) {
		return nil, err
	}
	if err := l.restoreToCache(ctx, f.SHA256); err != nil {
		return nil, err
	}
	return l.cache.Open(f.SHA256)
}

// restoreToCache downloads a blob from the archive, verifying its hash
// while writing it to the cache.
func (l *Library) restoreToCache(ctx context.Context, sha string) error {
	unlock := l.blobLocks.Lock(sha)
	defer unlock()
	b, err := l.getBlob(ctx, sha)
	if err != nil {
		return err
	}
	if l.cache.Exists(sha, b.Size) {
		if _, err := l.cache.Verify(sha, b.Size); err == nil {
			return l.setCacheState(ctx, sha, "present")
		}
	}
	if b.ArchiveState != "present" {
		return fmt.Errorf("blob %s is not in the cache and not in the archive (archive state %s)", sha, b.ArchiveState)
	}
	r, err := l.archive.Get(ctx, sha)
	if err != nil {
		archiveOp("get", err)
		return fmt.Errorf("fetching %s from archive: %w", sha, err)
	}
	defer r.Close()
	if err := l.cache.Write(sha, b.Size, r); err != nil {
		archiveOp("get", err)
		if errors.Is(err, cache.ErrCorrupt) {
			l.recordEvent(ctx, sha, "archive", "corrupt", err.Error())
			_, _ = l.db.Exec(ctx, `UPDATE blobs SET archive_state = 'corrupt' WHERE sha256 = $1`, sha)
		}
		return err
	}
	archiveOp("get", nil)
	l.recordEvent(ctx, sha, "cache", "restored", "restored from archive")
	_, err = l.db.Exec(ctx, `UPDATE blobs SET cache_state = 'present', cache_verified_at = now(),
		archive_state = 'present', archive_verified_at = now() WHERE sha256 = $1`, sha)
	return err
}

// ViewEntries returns every live file in the view catalog, for rebuilding
// the symlinked view.
func (l *Library) ViewEntries(ctx context.Context) ([]view.Entry, error) {
	if l.cfg.Catalogs.View == "" {
		return nil, nil
	}
	rows, err := l.db.Query(ctx, `
		SELECT a.path, f.rel_path, f.sha256 FROM files f JOIN albums a ON a.id = f.album_id
		WHERE f.catalog = $1 AND f.deleted_at IS NULL`, l.cfg.Catalogs.View)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []view.Entry
	for rows.Next() {
		var e view.Entry
		if err := rows.Scan(&e.AlbumPath, &e.RelPath, &e.SHA256); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReconcileView rebuilds the symlinked view from the database.
func (l *Library) ReconcileView(ctx context.Context) (view.ReconcileResult, error) {
	if l.view == nil {
		return view.ReconcileResult{}, nil
	}
	entries, err := l.ViewEntries(ctx)
	if err != nil {
		return view.ReconcileResult{}, err
	}
	return l.view.Reconcile(entries)
}

func logViewErr(err error) {
	if err != nil {
		slog.Error("updating view (the periodic reconcile will retry)", "err", err)
	}
}
