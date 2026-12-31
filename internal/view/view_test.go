package view

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkUnlinkReconcile(t *testing.T) {
	dir := t.TempDir()
	blobs := filepath.Join(dir, "cache")
	blobPath := func(sha string) string { return filepath.Join(blobs, "sha256", sha[:2], sha) }
	write := func(sha, content string) {
		p := blobPath(sha)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shaA, shaB := "aa11", "bb22"
	write(shaA, "photo A")
	write(shaB, "photo B")

	v, err := New(filepath.Join(dir, "view"), blobPath)
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(v.Root(), rel))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}

	if err := v.Link(Entry{AlbumPath: "family/2026/july", RelPath: "day1/a.jpg", SHA256: shaA}); err != nil {
		t.Fatal(err)
	}
	if got := read("family/2026/july/day1/a.jpg"); got != "photo A" {
		t.Fatalf("link content = %q", got)
	}
	target, _ := os.Readlink(filepath.Join(v.Root(), "family/2026/july/day1/a.jpg"))
	if filepath.IsAbs(target) {
		t.Fatalf("link target should be relative, got %s", target)
	}

	// Re-pointing replaces atomically.
	if err := v.Link(Entry{AlbumPath: "family/2026/july", RelPath: "day1/a.jpg", SHA256: shaB}); err != nil {
		t.Fatal(err)
	}
	if got := read("family/2026/july/day1/a.jpg"); got != "photo B" {
		t.Fatalf("relinked content = %q", got)
	}

	if err := v.Unlink("family/2026/july", "day1/a.jpg"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(v.Root(), "family")); !os.IsNotExist(err) {
		t.Fatal("empty directories should be pruned")
	}

	// Reconcile: one stale link, one wanted, a hand-placed file is kept.
	_ = v.Link(Entry{AlbumPath: "old", RelPath: "x.jpg", SHA256: shaA})
	if err := os.WriteFile(filepath.Join(v.Root(), "README.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := v.Reconcile([]Entry{
		{AlbumPath: "new/album", RelPath: "b.jpg", SHA256: shaB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Linked != 1 || res.Removed != 1 {
		t.Fatalf("reconcile = %+v", res)
	}
	if got := read("new/album/b.jpg"); got != "photo B" {
		t.Fatalf("reconciled content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.Root(), "old")); !os.IsNotExist(err) {
		t.Fatal("stale album dir should be pruned")
	}
	if got := read("README.txt"); got != "hi" {
		t.Fatal("non-symlink files must be left alone")
	}
	res, _ = v.Reconcile([]Entry{{AlbumPath: "new/album", RelPath: "b.jpg", SHA256: shaB}})
	if res.Kept != 1 || res.Linked != 0 || res.Removed != 0 {
		t.Fatalf("second reconcile should be a no-op: %+v", res)
	}

	var nilView *View
	if err := nilView.Link(Entry{AlbumPath: "a", RelPath: "b", SHA256: shaA}); err != nil {
		t.Fatal("nil view must be a no-op")
	}
	if err := v.Link(Entry{AlbumPath: "../escape", RelPath: "b", SHA256: shaA}); err == nil {
		t.Fatal("path traversal must be rejected")
	}
}
