package cache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommitVerifyRestore(t *testing.T) {
	dir := t.TempDir()
	c, err := New(filepath.Join(dir, "cache"), filepath.Join(dir, "staging"))
	if err != nil {
		t.Fatal(err)
	}
	content := "hello photo"
	d, err := HashReader(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSHA256(d.SHA256) || d.Size != int64(len(content)) || len(d.MD5) != 32 {
		t.Fatalf("bad digest %+v", d)
	}

	stage := c.StagingPath("u1")
	if err := os.WriteFile(stage, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(stage, d.SHA256, d.Size); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("staging file should be gone after commit")
	}
	if _, err := c.Verify(d.SHA256, d.Size); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if fi, _ := os.Stat(c.Path(d.SHA256)); fi.Mode().Perm() != 0o440 {
		t.Fatalf("cached blob mode = %v, want read-only", fi.Mode().Perm())
	}

	// Committing the same content again keeps the existing copy.
	if err := os.WriteFile(stage, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(stage, d.SHA256, d.Size); err != nil {
		t.Fatal(err)
	}

	// Corrupt the cached copy: Verify notices, Write repairs it.
	p := c.Path(d.SHA256)
	_ = os.Chmod(p, 0o600)
	if err := os.WriteFile(p, []byte("hello phot0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(d.SHA256, d.Size); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}
	if err := c.Write(d.SHA256, d.Size, strings.NewReader("not it")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Write with wrong bytes should fail, got %v", err)
	}
	if err := c.Write(d.SHA256, d.Size, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(d.SHA256, d.Size); err != nil {
		t.Fatalf("verify after restore: %v", err)
	}

	if err := c.Remove(d.SHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(d.SHA256, d.Size); !errors.Is(err, ErrNotCached) {
		t.Fatalf("expected ErrNotCached, got %v", err)
	}
	if n, err := c.UsedBytes(); err != nil || n != 0 {
		t.Fatalf("UsedBytes = %d, %v", n, err)
	}
}
