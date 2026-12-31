package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/metrics"
)

// BlobCheck is the outcome of verifying one blob in both locations.
type BlobCheck struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Cache   string `json:"cache"`   // ok, missing, corrupt, evicted, repaired, error
	Archive string `json:"archive"` // ok, missing, corrupt, repaired, error
	Detail  string `json:"detail,omitempty"`
}

// OK reports whether the blob is verified in both places (possibly after
// a repair). An evicted cache copy is fine: the archive has it.
func (c BlobCheck) OK() bool {
	cacheOK := c.Cache == "ok" || c.Cache == "repaired" || c.Cache == "evicted"
	archiveOK := c.Archive == "ok" || c.Archive == "repaired"
	return cacheOK && archiveOK
}

// CheckBlob verifies a blob in the cache (re-hash) and the archive (size,
// MD5 ETag and SHA-256 metadata; with deep, a full download and re-hash),
// records what it found, and repairs a bad copy from the good one.
func (l *Library) CheckBlob(ctx context.Context, sha string, deep bool) (BlobCheck, error) {
	// The repairs below call helpers that take this lock themselves, so it
	// is released and re-taken around them; the deferred call must use the
	// current unlock func.
	unlock := l.blobLocks.Lock(sha)
	defer func() { unlock() }()
	b, err := l.getBlob(ctx, sha)
	if err != nil {
		return BlobCheck{}, err
	}
	res := BlobCheck{SHA256: sha, Size: b.Size}

	// Cache.
	cacheGood := false
	if b.CacheState == "evicted" && !l.cache.Exists(sha, b.Size) {
		res.Cache = "evicted"
	} else if _, err := l.cache.Verify(sha, b.Size); err == nil {
		res.Cache, cacheGood = "ok", true
		_ = l.setCacheState(ctx, sha, "present")
	} else if errors.Is(err, cache.ErrNotCached) {
		res.Cache = "missing"
		if b.CacheState == "present" {
			l.recordEvent(ctx, sha, "cache", "missing", "blob file disappeared from the cache")
		}
		_ = l.setCacheState(ctx, sha, "missing")
	} else if errors.Is(err, cache.ErrCorrupt) {
		res.Cache, res.Detail = "corrupt", err.Error()
		l.recordEvent(ctx, sha, "cache", "corrupt", err.Error())
		_ = l.setCacheState(ctx, sha, "corrupt")
		_ = l.cache.Remove(sha)
	} else {
		res.Cache, res.Detail = "error", err.Error()
	}

	// Archive.
	archiveGood := false
	info, err := l.archive.Stat(ctx, sha)
	archiveOp("stat", err)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		res.Archive = "missing"
		if b.ArchiveState == "present" {
			l.recordEvent(ctx, sha, "archive", "missing", "object disappeared from the archive")
		}
		_, _ = l.db.Exec(ctx, `UPDATE blobs SET archive_state = 'missing' WHERE sha256 = $1`, sha)
	case err != nil:
		res.Archive = "error"
		res.Detail = joinDetail(res.Detail, err.Error())
	default:
		cerr := archive.CheckInfo(info, sha, b.MD5, b.Size)
		if cerr == nil && deep {
			cerr = l.deepVerifyArchive(ctx, b)
		}
		if cerr != nil {
			res.Archive = "corrupt"
			res.Detail = joinDetail(res.Detail, cerr.Error())
			l.recordEvent(ctx, sha, "archive", "corrupt", cerr.Error())
			_, _ = l.db.Exec(ctx, `UPDATE blobs SET archive_state = 'corrupt' WHERE sha256 = $1`, sha)
		} else {
			res.Archive, archiveGood = "ok", true
			_ = l.markArchived(ctx, sha, info.Key)
		}
	}

	// Repair whichever side is bad from the other.
	if !archiveGood && res.Archive != "error" && cacheGood {
		_, _ = l.db.Exec(ctx, `UPDATE blobs SET archive_state = 'missing' WHERE sha256 = $1`, sha)
		unlock() // ensureArchived takes the blob lock itself
		err := l.ensureArchived(ctx, sha)
		unlock = l.blobLocks.Lock(sha)
		if err == nil {
			res.Archive = "repaired"
			l.recordEvent(ctx, sha, "archive", "repaired", "re-uploaded from verified cache copy")
		} else {
			res.Detail = joinDetail(res.Detail, "archive repair failed: "+err.Error())
		}
	}
	if (res.Cache == "missing" || res.Cache == "corrupt") && archiveGood {
		unlock()
		err := l.restoreToCache(ctx, sha)
		unlock = l.blobLocks.Lock(sha)
		if err == nil {
			res.Cache = "repaired"
		} else {
			res.Detail = joinDetail(res.Detail, "cache repair failed: "+err.Error())
		}
	}
	if !res.OK() && !cacheGood && !archiveGood && res.Cache != "error" && res.Archive != "error" {
		l.recordEvent(ctx, sha, "archive", "unrecoverable", "no verified copy in the cache or the archive")
	}
	return res, nil
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// FileCheck is a verification result for one album file.
type FileCheck struct {
	FileID  uuid.UUID `json:"file_id"`
	Catalog string    `json:"catalog"`
	Path    string    `json:"path"`
	BlobCheck
	OK bool `json:"ok"`
}

// VerifyAlbum checks every live file of an album (optionally one
// catalog), calling emit for each result as it completes.
func (l *Library) VerifyAlbum(ctx context.Context, albumID uuid.UUID, catalogName string, deep bool, emit func(FileCheck) error) error {
	files, err := l.ListFiles(ctx, albumID, catalogName, "")
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := l.CheckBlob(ctx, f.SHA256, deep)
		if err != nil {
			c = BlobCheck{SHA256: f.SHA256, Size: f.Size, Cache: "error", Archive: "error", Detail: err.Error()}
		}
		if err := emit(FileCheck{FileID: f.ID, Catalog: f.Catalog, Path: f.Path, BlobCheck: c, OK: c.OK()}); err != nil {
			return err
		}
	}
	return nil
}

// Scrub re-verifies blobs whose last check is older than the configured
// re-verify intervals, within a byte budget, and repairs what it can.
func (l *Library) Scrub(ctx context.Context) (checked int, bad int, err error) {
	rows, err := l.db.Query(ctx, `
		SELECT sha256, size FROM blobs
		WHERE (cache_state = 'present' AND (cache_verified_at IS NULL OR cache_verified_at < now() - $1::interval))
		   OR (archive_state = 'present' AND (archive_verified_at IS NULL OR archive_verified_at < now() - $2::interval))
		   -- Lost cache copies are only worth restoring for blobs still in use.
		   OR (cache_state IN ('missing', 'corrupt')
		       AND EXISTS (SELECT 1 FROM files f WHERE f.sha256 = blobs.sha256 AND f.deleted_at IS NULL))
		   OR archive_state IN ('missing', 'corrupt')
		ORDER BY least(coalesce(cache_verified_at, 'epoch'), coalesce(archive_verified_at, 'epoch'))
		LIMIT 10000`, l.cfg.CacheReverify.String(), l.cfg.ArchiveReverify.String())
	if err != nil {
		return 0, 0, err
	}
	type cand struct {
		sha  string
		size int64
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.sha, &c.size)
	})
	if err != nil {
		return 0, 0, err
	}
	var budget int64
	for _, c := range cands {
		if ctx.Err() != nil || budget > l.cfg.ScrubBytesPerRun {
			break
		}
		res, err := l.CheckBlob(ctx, c.sha, l.cfg.DeepScrubArchive)
		if err != nil {
			slog.Error("scrubbing blob", "sha256", c.sha, "err", err)
			continue
		}
		checked++
		budget += c.size
		if l.cfg.DeepScrubArchive {
			budget += c.size
		}
		if !res.OK() {
			bad++
		}
	}
	return checked, bad, nil
}

// Evict removes the least recently used blobs from the cache when it is
// over CacheMaxBytes, down to 90% of it. Only blobs verified in the
// archive are evicted, and never ones in the view catalog (the symlinks
// point at them).
func (l *Library) Evict(ctx context.Context) (evicted int, freed int64, err error) {
	if l.cfg.CacheMaxBytes <= 0 {
		return 0, 0, nil
	}
	var used int64
	if err := l.db.QueryRow(ctx, `SELECT coalesce(sum(size), 0) FROM blobs WHERE cache_state = 'present'`).Scan(&used); err != nil {
		return 0, 0, err
	}
	target := l.cfg.CacheMaxBytes / 10 * 9
	if used <= l.cfg.CacheMaxBytes {
		return 0, 0, nil
	}
	rows, err := l.db.Query(ctx, `
		SELECT b.sha256, b.size FROM blobs b
		WHERE b.cache_state = 'present' AND b.archive_state = 'present' AND b.archive_verified_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM files f WHERE f.sha256 = b.sha256 AND f.deleted_at IS NULL AND f.catalog = $1)
		  AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.sha256 = b.sha256 AND u.state IN ('receiving', 'finalizing'))
		ORDER BY b.last_accessed_at LIMIT 5000`, l.cfg.Catalogs.View)
	if err != nil {
		return 0, 0, err
	}
	type cand struct {
		sha  string
		size int64
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.sha, &c.size)
	})
	if err != nil {
		return 0, 0, err
	}
	for _, c := range cands {
		if used <= target || ctx.Err() != nil {
			break
		}
		unlock := l.blobLocks.Lock(c.sha)
		err := l.cache.Remove(c.sha)
		if err == nil {
			err = l.setCacheState(ctx, c.sha, "evicted")
		}
		unlock()
		if err != nil {
			slog.Error("evicting blob", "sha256", c.sha, "err", err)
			continue
		}
		used -= c.size
		freed += c.size
		evicted++
	}
	return evicted, freed, nil
}

// ExpireUploads marks idle receiving sessions expired and deletes their
// staged bytes.
func (l *Library) ExpireUploads(ctx context.Context) (int, error) {
	rows, err := l.db.Query(ctx, `UPDATE uploads SET state = 'expired', updated_at = now()
		WHERE state = 'receiving' AND updated_at < now() - $1::interval RETURNING id`, l.cfg.UploadExpiry.String())
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		_ = os.Remove(l.cache.StagingPath(id.String()))
		metrics.Uploads.WithLabelValues("expired").Inc()
	}
	// Failed uploads keep their staged bytes for a retry; drop them after
	// the same expiry.
	rows, err = l.db.Query(ctx, `SELECT id FROM uploads WHERE state IN ('failed', 'aborted', 'expired')
		AND updated_at < now() - $1::interval AND updated_at > now() - $1::interval * 4`, l.cfg.UploadExpiry.String())
	if err == nil {
		stale, _ := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		for _, id := range stale {
			_ = os.Remove(l.cache.StagingPath(id.String()))
		}
	}
	return len(ids), nil
}

// ManifestEntry is one line of the library manifest.
type ManifestEntry struct {
	Album      string     `json:"album"`
	Catalog    string     `json:"catalog"`
	Path       string     `json:"path"`
	SHA256     string     `json:"sha256"`
	Size       int64      `json:"size"`
	Key        string     `json:"archive_key"`
	ModifiedAt *time.Time `json:"modified_at,omitempty"`
	UploadedBy string     `json:"uploaded_by"`
	CreatedAt  time.Time  `json:"created_at"`
}

// ExportManifest writes a gzipped JSON-lines listing of every live file
// (album, catalog, path -> sha256 and archive key) to the archive, so the
// library's structure can be rebuilt from the archive alone even if the
// database and its backups were lost. It writes a dated copy and
// manifests/latest.jsonl.gz.
func (l *Library) ExportManifest(ctx context.Context) (int, error) {
	rows, err := l.db.Query(ctx, `
		SELECT a.path, f.catalog, f.rel_path, f.sha256, f.size, b.archive_key, f.modified_at, f.uploaded_by, f.created_at
		FROM files f JOIN albums a ON a.id = f.album_id JOIN blobs b ON b.sha256 = f.sha256
		WHERE f.deleted_at IS NULL ORDER BY a.path, f.catalog, f.rel_path`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	enc := json.NewEncoder(gz)
	n := 0
	for rows.Next() {
		var e ManifestEntry
		if err := rows.Scan(&e.Album, &e.Catalog, &e.Path, &e.SHA256, &e.Size, &e.Key, &e.ModifiedAt, &e.UploadedBy, &e.CreatedAt); err != nil {
			return 0, err
		}
		if e.Key == "" {
			e.Key = l.archive.Key(e.SHA256)
		}
		if err := enc.Encode(e); err != nil {
			return 0, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	now := l.now().UTC()
	dated := fmt.Sprintf("manifests/%s/manifest-%s.jsonl.gz", now.Format("2006/01"), now.Format("20060102T150405Z"))
	for _, key := range []string{dated, "manifests/latest.jsonl.gz"} {
		if err := l.archive.PutRaw(ctx, key, "application/gzip", buf.Bytes()); err != nil {
			return 0, fmt.Errorf("writing %s: %w", key, err)
		}
	}
	metrics.LastManifestExport.Set(float64(now.Unix()))
	return n, nil
}

// Status summarizes storage health.
type Status struct {
	Albums         int                   `json:"albums"`
	Files          map[string]int        `json:"files"` // by catalog
	Blobs          int                   `json:"blobs"`
	Bytes          int64                 `json:"bytes"`
	Cache          map[string]StateCount `json:"cache"`   // by state
	Archive        map[string]StateCount `json:"archive"` // by state
	Uploads        map[string]int        `json:"uploads"` // non-final states
	RecentProblems []IntegrityEvent      `json:"recent_problems"`
	Catalogs       []string              `json:"catalogs"`
	ViewCatalog    string                `json:"view_catalog"`
}

// StateCount is a blob count and total size.
type StateCount struct {
	Blobs int   `json:"blobs"`
	Bytes int64 `json:"bytes"`
}

// IntegrityEvent is one logged verification failure or repair.
type IntegrityEvent struct {
	At     time.Time `json:"at"`
	SHA256 string    `json:"sha256"`
	Target string    `json:"target"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail"`
}

// GetStatus returns storage counts and recent integrity events, and
// refreshes the Prometheus gauges.
func (l *Library) GetStatus(ctx context.Context) (Status, error) {
	s := Status{
		Files: map[string]int{}, Cache: map[string]StateCount{}, Archive: map[string]StateCount{},
		Uploads: map[string]int{}, RecentProblems: []IntegrityEvent{},
		Catalogs: l.cfg.Catalogs.Names, ViewCatalog: l.cfg.Catalogs.View,
	}
	if err := l.db.QueryRow(ctx, `SELECT count(*) FROM albums`).Scan(&s.Albums); err != nil {
		return s, err
	}
	for _, c := range l.cfg.Catalogs.Names {
		s.Files[c] = 0
	}
	if err := scanCounts(ctx, l, `SELECT catalog, count(*) FROM files WHERE deleted_at IS NULL GROUP BY catalog`, s.Files); err != nil {
		return s, err
	}
	if err := scanCounts(ctx, l, `SELECT state, count(*) FROM uploads WHERE state IN ('receiving', 'finalizing') GROUP BY state`, s.Uploads); err != nil {
		return s, err
	}
	for _, q := range []struct {
		col string
		m   map[string]StateCount
	}{{"cache_state", s.Cache}, {"archive_state", s.Archive}} {
		rows, err := l.db.Query(ctx, `SELECT `+q.col+`, count(*), coalesce(sum(size), 0) FROM blobs GROUP BY 1`)
		if err != nil {
			return s, err
		}
		for rows.Next() {
			var st string
			var c StateCount
			if err := rows.Scan(&st, &c.Blobs, &c.Bytes); err != nil {
				rows.Close()
				return s, err
			}
			q.m[st] = c
		}
		rows.Close()
	}
	for _, c := range s.Cache {
		s.Blobs += c.Blobs
		s.Bytes += c.Bytes
	}
	rows, err := l.db.Query(ctx, `SELECT at, sha256, target, kind, detail FROM integrity_events
		WHERE at > now() - interval '7 days' ORDER BY at DESC LIMIT 50`)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var e IntegrityEvent
		if err := rows.Scan(&e.At, &e.SHA256, &e.Target, &e.Kind, &e.Detail); err != nil {
			rows.Close()
			return s, err
		}
		s.RecentProblems = append(s.RecentProblems, e)
	}
	rows.Close()

	metrics.Blobs.Reset()
	metrics.BlobBytes.Reset()
	for st, c := range s.Cache {
		metrics.Blobs.WithLabelValues("cache", st).Set(float64(c.Blobs))
		metrics.BlobBytes.WithLabelValues("cache", st).Set(float64(c.Bytes))
	}
	for st, c := range s.Archive {
		metrics.Blobs.WithLabelValues("archive", st).Set(float64(c.Blobs))
		metrics.BlobBytes.WithLabelValues("archive", st).Set(float64(c.Bytes))
	}
	for _, st := range []string{StateReceiving, StateFinalizing} {
		metrics.PendingUploads.WithLabelValues(st).Set(float64(s.Uploads[st]))
	}
	for c, n := range s.Files {
		metrics.Files.WithLabelValues(c).Set(float64(n))
	}
	return s, nil
}

func scanCounts(ctx context.Context, l *Library, q string, into map[string]int) error {
	rows, err := l.db.Query(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return err
		}
		into[k] = n
	}
	return rows.Err()
}

// RunMaintenance runs the periodic background tasks until ctx is done:
// status/metrics refresh (1m), upload expiry (1h), scrub+repair and
// eviction (scrubEvery), view reconcile and manifest export (daily).
func (l *Library) RunMaintenance(ctx context.Context, scrubEvery time.Duration) {
	if scrubEvery <= 0 {
		scrubEvery = time.Hour
	}
	run := func(task string, f func() error) {
		start := time.Now()
		if err := f(); err != nil {
			if ctx.Err() == nil {
				slog.Error("maintenance task failed", "task", task, "err", err)
				metrics.MaintenanceRuns.WithLabelValues(task, "error").Inc()
			}
			return
		}
		metrics.MaintenanceRuns.WithLabelValues(task, "ok").Inc()
		if d := time.Since(start); d > 5*time.Second {
			slog.Info("maintenance task finished", "task", task, "duration", d.String())
		}
	}
	status := func() error { _, err := l.GetStatus(ctx); return err }
	expire := func() error {
		n, err := l.ExpireUploads(ctx)
		if n > 0 {
			slog.Info("expired idle uploads", "count", n)
		}
		return err
	}
	scrub := func() error {
		checked, bad, err := l.Scrub(ctx)
		if checked > 0 {
			slog.Info("scrub pass", "checked", checked, "problems", bad)
		}
		if err != nil {
			return err
		}
		n, freed, err := l.Evict(ctx)
		if n > 0 {
			slog.Info("evicted cached blobs", "count", n, "bytes", freed)
		}
		return err
	}
	reconcile := func() error {
		res, err := l.ReconcileView(ctx)
		if res.Linked > 0 || res.Removed > 0 {
			slog.Info("reconciled view", "linked", res.Linked, "removed", res.Removed)
		}
		return err
	}
	manifest := func() error {
		n, err := l.ExportManifest(ctx)
		if err == nil {
			slog.Info("exported manifest", "files", n)
		}
		return err
	}

	run("status", status)
	run("reconcile_view", reconcile)
	statusT, expireT := time.NewTicker(time.Minute), time.NewTicker(time.Hour)
	scrubT, dailyT := time.NewTicker(scrubEvery), time.NewTicker(24*time.Hour)
	defer statusT.Stop()
	defer expireT.Stop()
	defer scrubT.Stop()
	defer dailyT.Stop()
	// First scrub and manifest shortly after startup, not immediately, so
	// a crash-looping pod doesn't hammer the archive.
	first := time.NewTimer(5 * time.Minute)
	defer first.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-statusT.C:
			run("status", status)
		case <-expireT.C:
			run("expire_uploads", expire)
		case <-first.C:
			run("scrub", scrub)
			run("manifest", manifest)
		case <-scrubT.C:
			run("scrub", scrub)
		case <-dailyT.C:
			run("reconcile_view", reconcile)
			run("manifest", manifest)
		}
	}
}
