package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/catalog"
	"github.com/nathanamorin/local-photo/internal/testdb"
	"github.com/nathanamorin/local-photo/internal/view"
)

type env struct {
	lib   *Library
	mem   *archive.Memory
	cache *cache.Cache
	view  *view.View
	dir   string
}

func newEnv(t *testing.T, mutate ...func(*Config)) *env {
	t.Helper()
	pool := testdb.New(t)
	dir := t.TempDir()
	c, err := cache.New(filepath.Join(dir, "cache"), filepath.Join(dir, "staging"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := view.New(filepath.Join(dir, "view"), c.Path)
	if err != nil {
		t.Fatal(err)
	}
	cats, _ := catalog.Parse("", "processed")
	cfg := Config{Catalogs: cats, MaxFinalizeAttempts: 3}
	for _, m := range mutate {
		m(&cfg)
	}
	mem := archive.NewMemory()
	return &env{lib: New(pool, c, mem, v, cfg), mem: mem, cache: c, view: v, dir: dir}
}

func digest(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

// upload runs the whole client protocol synchronously: create, send in
// two chunks, complete, finalize.
func (e *env) upload(t *testing.T, album, cat, path, content string, overwrite bool) Upload {
	t.Helper()
	ctx := context.Background()
	u, err := e.lib.CreateUpload(ctx, UploadRequest{
		Album: album, Catalog: cat, Path: path, SHA256: digest(content), Size: int64(len(content)),
		CreateAlbum: true, Overwrite: overwrite,
	}, "alice")
	if err != nil {
		t.Fatalf("create upload: %v", err)
	}
	if u.State == StateCommitted {
		return u
	}
	half := len(content) / 2
	if _, err := e.lib.WriteChunk(ctx, u.ID, 0, strings.NewReader(content[:half])); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.WriteChunk(ctx, u.ID, int64(half), strings.NewReader(content[half:])); err != nil {
		t.Fatal(err)
	}
	return e.finish(t, u.ID)
}

func (e *env) finish(t *testing.T, id uuid.UUID) Upload {
	t.Helper()
	ctx := context.Background()
	if _, err := e.lib.Complete(ctx, id); err != nil {
		t.Fatalf("complete: %v", err)
	}
	e.lib.inflight.Delete(id)
	e.lib.finalize(ctx, id)
	u, err := e.lib.GetUpload(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (e *env) viewRead(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.view.Root(), rel))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func TestUploadCommitsOnlyWhenCachedAndArchived(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	raw := e.upload(t, "family/2026/july-4", "raw", "IMG_0001.CR3", "raw bytes 0001", false)
	if raw.State != StateCommitted || raw.FileID == nil || raw.Deduplicated {
		t.Fatalf("raw upload = %+v", raw)
	}
	jpg := e.upload(t, "family/2026/july-4", "processed", "day1/IMG_0001.jpg", "processed bytes 0001", false)
	if jpg.State != StateCommitted {
		t.Fatalf("processed upload = %+v", jpg)
	}

	// In the cache, verified, read-only.
	if _, err := e.cache.Verify(digest("raw bytes 0001"), 14); err != nil {
		t.Fatalf("cache: %v", err)
	}
	// In the archive.
	if info, err := e.mem.Stat(ctx, digest("raw bytes 0001")); err != nil || info.Size != 14 {
		t.Fatalf("archive: %+v %v", info, err)
	}
	// Only the processed catalog is in the view.
	if got := e.viewRead("family/2026/july-4/day1/IMG_0001.jpg"); got != "processed bytes 0001" {
		t.Fatalf("view = %q", got)
	}
	if got := e.viewRead("family/2026/july-4/IMG_0001.CR3"); got != "<missing>" {
		t.Fatal("raw files must not be in the view")
	}

	album, err := e.lib.GetAlbumByPath(ctx, "family/2026/july-4")
	if err != nil {
		t.Fatal(err)
	}
	if album.Catalogs["raw"].Files != 1 || album.Catalogs["processed"].Files != 1 {
		t.Fatalf("catalog stats = %+v", album.Catalogs)
	}
	files, err := e.lib.ListFiles(ctx, album.ID, "processed", "")
	if err != nil || len(files) != 1 || files[0].CacheState != "present" || files[0].ArchiveState != "present" {
		t.Fatalf("files = %+v, %v", files, err)
	}

	// Re-uploading the same file is a no-op success.
	again := e.upload(t, "family/2026/july-4", "raw", "IMG_0001.CR3", "raw bytes 0001", false)
	if again.State != StateCommitted || !again.Deduplicated || *again.FileID != *raw.FileID {
		t.Fatalf("re-upload = %+v", again)
	}
	// Same bytes at a new path: committed without sending bytes.
	dup, err := e.lib.CreateUpload(ctx, UploadRequest{Album: "family/2026/other", Catalog: "raw", Path: "copy.CR3",
		SHA256: digest("raw bytes 0001"), Size: 14, CreateAlbum: true}, "bob")
	if err != nil || dup.State != StateCommitted || !dup.Deduplicated {
		t.Fatalf("dedup upload = %+v, %v", dup, err)
	}
	if hits, _ := e.lib.FindByHash(ctx, digest("raw bytes 0001")); len(hits) != 2 {
		t.Fatalf("FindByHash = %d files", len(hits))
	}
}

func TestUploadArchiveOutageRetriesThenCommits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mem.FailPuts = 1
	content := "photo during outage"
	u, err := e.lib.CreateUpload(ctx, UploadRequest{Album: "a", Catalog: "processed", Path: "x.jpg",
		SHA256: digest(content), Size: int64(len(content)), CreateAlbum: true}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.WriteChunk(ctx, u.ID, 0, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	got := e.finish(t, u.ID)
	if got.State != StateFinalizing || got.Attempts != 1 || got.Error == "" {
		t.Fatalf("after outage = %+v", got)
	}
	// Not visible as a file yet: it isn't archived.
	album, _ := e.lib.GetAlbumByPath(ctx, "a")
	if files, _ := e.lib.ListFiles(ctx, album.ID, "", ""); len(files) != 0 {
		t.Fatal("file must not exist before it is archived")
	}
	if got := e.viewRead("a/x.jpg"); got != "<missing>" {
		t.Fatal("view must not link an unarchived file")
	}
	// Retry succeeds.
	e.lib.finalize(ctx, u.ID)
	got, _ = e.lib.GetUpload(ctx, u.ID)
	if got.State != StateCommitted {
		t.Fatalf("after retry = %+v", got)
	}

	// Persistent outage: fails after MaxFinalizeAttempts, retryable.
	e.mem.FailPuts = 100
	content2 := "second photo"
	u2, _ := e.lib.CreateUpload(ctx, UploadRequest{Album: "a", Catalog: "processed", Path: "y.jpg",
		SHA256: digest(content2), Size: int64(len(content2))}, "alice")
	_, _ = e.lib.WriteChunk(ctx, u2.ID, 0, strings.NewReader(content2))
	e.finish(t, u2.ID)
	e.lib.finalize(ctx, u2.ID)
	e.lib.finalize(ctx, u2.ID)
	got, _ = e.lib.GetUpload(ctx, u2.ID)
	if got.State != StateFailed {
		t.Fatalf("after exhausting attempts = %+v", got)
	}
	e.mem.FailPuts = 0
	if got := e.finish(t, u2.ID); got.State != StateCommitted {
		t.Fatalf("retry of failed upload = %+v", got)
	}
}

func TestUploadRejectsBadBytesAndOffsets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u, err := e.lib.CreateUpload(ctx, UploadRequest{Album: "a", Catalog: "raw", Path: "x.CR3",
		SHA256: digest("expected"), Size: 8, CreateAlbum: true}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.WriteChunk(ctx, u.ID, 3, strings.NewReader("x")); !errors.Is(err, ErrOffset) {
		t.Fatalf("wrong offset: %v", err)
	}
	if _, err := e.lib.WriteChunk(ctx, u.ID, 0, strings.NewReader("too many bytes")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized chunk: %v", err)
	}
	cur, _ := e.lib.GetUpload(ctx, u.ID)
	if cur.Received != 8 {
		t.Fatalf("received = %d", cur.Received)
	}
	if _, err := e.lib.Complete(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	e.lib.inflight.Delete(u.ID)
	e.lib.finalize(ctx, u.ID)
	got, _ := e.lib.GetUpload(ctx, u.ID)
	if got.State != StateFailed || !strings.Contains(got.Error, "hash") {
		t.Fatalf("corrupted upload = %+v", got)
	}
	if _, ok := e.mem.Raw(e.mem.Key(digest("expected"))); ok {
		t.Fatal("bad bytes must never reach the archive")
	}

	// Validation.
	bad := []UploadRequest{
		{Album: "a", Catalog: "exports", Path: "x", SHA256: digest("x"), Size: 1},
		{Album: "a", Catalog: "raw", Path: "../x", SHA256: digest("x"), Size: 1},
		{Album: "a", Catalog: "raw", Path: "x", SHA256: "abc", Size: 1},
		{Album: "missing", Catalog: "raw", Path: "x", SHA256: digest("x"), Size: 1},
	}
	for _, r := range bad {
		if _, err := e.lib.CreateUpload(ctx, r, "alice"); err == nil {
			t.Errorf("expected error for %+v", r)
		}
	}
}

func TestOverwriteAndDelete(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.upload(t, "a", "processed", "x.jpg", "version one", false)
	if _, err := e.lib.CreateUpload(ctx, UploadRequest{Album: "a", Catalog: "processed", Path: "x.jpg",
		SHA256: digest("version two"), Size: 11}, "alice"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	u := e.upload(t, "a", "processed", "x.jpg", "version two", true)
	if u.State != StateCommitted {
		t.Fatalf("overwrite = %+v", u)
	}
	if got := e.viewRead("a/x.jpg"); got != "version two" {
		t.Fatalf("view after overwrite = %q", got)
	}
	// Old version's bytes stay archived.
	if _, err := e.mem.Stat(ctx, digest("version one")); err != nil {
		t.Fatal("old version must stay archived")
	}
	if _, err := e.lib.DeleteFile(ctx, *u.FileID, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := e.viewRead("a/x.jpg"); got != "<missing>" {
		t.Fatal("deleted file must leave the view")
	}
	album, _ := e.lib.GetAlbumByPath(ctx, "a")
	if err := e.lib.DeleteAlbum(ctx, album.ID); err != nil {
		t.Fatalf("delete empty album: %v", err)
	}
}

func TestAlbumTreeAndMove(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, p := range []string{"family/2026/july-4", "family/2026/xmas", "family/2025/beach", "work/headshots"} {
		if _, created, err := e.lib.CreateAlbum(ctx, p, "", "alice"); err != nil || !created {
			t.Fatalf("create %s: %v", p, err)
		}
	}
	if _, created, err := e.lib.CreateAlbum(ctx, "family/2026/july-4", "", "alice"); err != nil || created {
		t.Fatal("creating an existing album should return it")
	}
	if _, _, err := e.lib.CreateAlbum(ctx, "family/2026/july-4/day1", "", "alice"); !errors.Is(err, ErrConflict) {
		t.Fatalf("album inside album: %v", err)
	}
	if _, _, err := e.lib.CreateAlbum(ctx, "family", "", "alice"); !errors.Is(err, ErrConflict) {
		t.Fatalf("album over a directory: %v", err)
	}

	root, err := e.lib.ListTree(ctx, "")
	if err != nil || len(root.Directories) != 2 || len(root.Albums) != 0 {
		t.Fatalf("root tree = %+v, %v", root, err)
	}
	fam, _ := e.lib.ListTree(ctx, "family")
	if len(fam.Directories) != 2 || fam.Directories[0].Path != "family/2025" || fam.Directories[1].Albums != 2 {
		t.Fatalf("family tree = %+v", fam)
	}
	y, _ := e.lib.ListTree(ctx, "family/2026")
	if len(y.Albums) != 2 || y.Albums[0].Name != "july-4" {
		t.Fatalf("2026 tree = %+v", y)
	}
	if _, err := e.lib.ListTree(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing dir: %v", err)
	}

	e.upload(t, "family/2026/july-4", "processed", "a.jpg", "fireworks", false)
	res, err := e.lib.Move(ctx, "family/2026", "archive/2026")
	if err != nil || len(res.Moved) != 2 {
		t.Fatalf("move = %+v, %v", res, err)
	}
	if got := e.viewRead("archive/2026/july-4/a.jpg"); got != "fireworks" {
		t.Fatalf("view after move = %q", got)
	}
	if got := e.viewRead("family/2026/july-4/a.jpg"); got != "<missing>" {
		t.Fatal("old view path should be gone")
	}
	if _, err := e.lib.Move(ctx, "archive/2026/xmas", "work/headshots/xmas"); !errors.Is(err, ErrConflict) {
		t.Fatalf("move into album: %v", err)
	}
	if _, err := e.lib.Move(ctx, "work", "work/sub"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("move into itself: %v", err)
	}
}

func TestCheckBlobRepairsEachSide(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := "precious photo"
	sha := digest(content)
	e.upload(t, "a", "processed", "p.jpg", content, false)

	// Corrupt the cache copy: repaired from the archive.
	p := e.cache.Path(sha)
	_ = os.Chmod(p, 0o600)
	_ = os.WriteFile(p, []byte("precious ph0to"), 0o600)
	res, err := e.lib.CheckBlob(ctx, sha, true)
	if err != nil || res.Cache != "repaired" || res.Archive != "ok" || !res.OK() {
		t.Fatalf("cache repair = %+v, %v", res, err)
	}
	if got := e.viewRead("a/p.jpg"); got != content {
		t.Fatalf("view after cache repair = %q", got)
	}

	// Lose the archive copy: re-uploaded from the cache.
	e.mem.Delete(sha)
	res, err = e.lib.CheckBlob(ctx, sha, false)
	if err != nil || res.Archive != "repaired" || !res.OK() {
		t.Fatalf("archive repair = %+v, %v", res, err)
	}
	// Corrupt archive bytes (deep check catches it).
	e.mem.Corrupt(sha, []byte("precious ph0to"))
	res, _ = e.lib.CheckBlob(ctx, sha, true)
	if res.Archive != "repaired" {
		t.Fatalf("deep archive check = %+v", res)
	}

	album, _ := e.lib.GetAlbumByPath(ctx, "a")
	var checks []FileCheck
	if err := e.lib.VerifyAlbum(ctx, album.ID, "", true, func(c FileCheck) error { checks = append(checks, c); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(checks) != 1 || !checks[0].OK {
		t.Fatalf("verify album = %+v", checks)
	}
	st, err := e.lib.GetStatus(ctx)
	if err != nil || len(st.RecentProblems) == 0 || st.Files["processed"] != 1 {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

func TestEvictionKeepsViewCatalogAndRestoresOnRead(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CacheMaxBytes = 30 })
	ctx := context.Background()
	rawContent := strings.Repeat("r", 25)
	e.upload(t, "a", "raw", "big.CR3", rawContent, false)
	e.upload(t, "a", "processed", "big.jpg", strings.Repeat("p", 20), false)

	n, freed, err := e.lib.Evict(ctx)
	if err != nil || n != 1 || freed != 25 {
		t.Fatalf("evict = %d, %d, %v", n, freed, err)
	}
	if e.cache.Exists(digest(rawContent), 25) {
		t.Fatal("raw blob should be evicted")
	}
	if got := e.viewRead("a/big.jpg"); got != strings.Repeat("p", 20) {
		t.Fatal("view catalog blobs must never be evicted")
	}
	album, _ := e.lib.GetAlbumByPath(ctx, "a")
	f, err := e.lib.GetFileByPath(ctx, album.ID, "raw", "big.CR3")
	if err != nil || f.CacheState != "evicted" {
		t.Fatalf("file = %+v, %v", f, err)
	}
	r, err := e.lib.Open(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	r.Close()
	if string(b) != rawContent {
		t.Fatal("restored content mismatch")
	}
	f, _ = e.lib.GetFile(ctx, f.ID)
	if f.CacheState != "present" {
		t.Fatalf("cache state after restore = %s", f.CacheState)
	}
}

func TestManifestAndReconcile(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.upload(t, "a/b", "processed", "x.jpg", "x", false)
	e.upload(t, "a/b", "raw", "x.CR3", "xr", false)
	n, err := e.lib.ExportManifest(ctx)
	if err != nil || n != 2 {
		t.Fatalf("manifest = %d, %v", n, err)
	}
	raw, ok := e.mem.Raw("manifests/latest.jsonl.gz")
	if !ok {
		t.Fatal("latest manifest missing")
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(zr)
	if !strings.Contains(string(body), `"path":"x.CR3"`) || strings.Count(string(body), "\n") != 2 {
		t.Fatalf("manifest body = %s", body)
	}

	// Wipe the view and rebuild it.
	_ = os.RemoveAll(e.view.Root())
	_ = os.MkdirAll(e.view.Root(), 0o755)
	res, err := e.lib.ReconcileView(ctx)
	if err != nil || res.Linked != 1 {
		t.Fatalf("reconcile = %+v, %v", res, err)
	}
	if got := e.viewRead("a/b/x.jpg"); got != "x" {
		t.Fatalf("view after reconcile = %q", got)
	}
}

func TestScrubAndExpire(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := "scrub me"
	sha := digest(content)
	e.upload(t, "a", "raw", "s.CR3", content, false)

	// Fresh blobs aren't due for a re-check.
	if checked, _, err := e.lib.Scrub(ctx); err != nil || checked != 0 {
		t.Fatalf("fresh scrub = %d, %v", checked, err)
	}
	// Age the checks and corrupt the cache copy: the scrub finds and repairs it.
	if _, err := e.lib.db.Exec(ctx, `UPDATE blobs SET cache_verified_at = now() - interval '90 days',
		archive_verified_at = now() - interval '90 days'`); err != nil {
		t.Fatal(err)
	}
	p := e.cache.Path(sha)
	_ = os.Chmod(p, 0o600)
	_ = os.WriteFile(p, []byte("scrub mE"), 0o600)
	checked, bad, err := e.lib.Scrub(ctx)
	if err != nil || checked != 1 || bad != 0 {
		t.Fatalf("scrub = checked %d bad %d, %v", checked, bad, err)
	}
	if _, err := e.cache.Verify(sha, int64(len(content))); err != nil {
		t.Fatalf("cache not repaired: %v", err)
	}

	// Idle receiving sessions expire and lose their staged bytes.
	u, err := e.lib.CreateUpload(ctx, UploadRequest{Album: "a", Catalog: "raw", Path: "idle.CR3",
		SHA256: digest("idle bytes"), Size: 10}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.lib.WriteChunk(ctx, u.ID, 0, strings.NewReader("idle"))
	_, _ = e.lib.db.Exec(ctx, `UPDATE uploads SET updated_at = now() - interval '72 hours' WHERE id = $1`, u.ID)
	if n, err := e.lib.ExpireUploads(ctx); err != nil || n != 1 {
		t.Fatalf("expire = %d, %v", n, err)
	}
	if _, err := os.Stat(e.cache.StagingPath(u.ID.String())); !os.IsNotExist(err) {
		t.Fatal("expired upload's staging file should be removed")
	}
	got, _ := e.lib.GetUpload(ctx, u.ID)
	if got.State != StateExpired {
		t.Fatalf("state = %s", got.State)
	}
}
