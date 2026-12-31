package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/auth"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/catalog"
	"github.com/nathanamorin/local-photo/internal/client"
	"github.com/nathanamorin/local-photo/internal/library"
	"github.com/nathanamorin/local-photo/internal/testdb"
	"github.com/nathanamorin/local-photo/internal/thumbs"
	"github.com/nathanamorin/local-photo/internal/view"
)

func TestEndToEnd(t *testing.T) {
	pool := testdb.New(t)
	dir := t.TempDir()
	c, _ := cache.New(filepath.Join(dir, "cache"), filepath.Join(dir, "staging"))
	v, _ := view.New(filepath.Join(dir, "view"), c.Path)
	th, _ := thumbs.New(filepath.Join(dir, "thumbs"), 1)
	cats, _ := catalog.Parse("", "processed")
	mem := archive.NewMemory()
	lib := library.New(pool, c, mem, v, library.Config{Catalogs: cats})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); lib.Wait() }()
	lib.Start(ctx)

	s := &Server{Lib: lib, Thumbs: th, Version: "test"}
	e := NewEcho()
	s.Register(e, auth.Header("tester"))
	srv := httptest.NewServer(e)
	defer srv.Close()
	cl := client.New(srv.URL, nil)

	// A 5 MiB file sent in 1 MiB chunks.
	data := make([]byte, 5<<20+123)
	_, _ = rand.Read(data)
	local := filepath.Join(dir, "IMG_0001.CR3")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatal(err)
	}
	var progress []int64
	res, err := cl.UploadFile(ctx, client.UploadOptions{
		Album: "trips/2026/iceland", Catalog: "raw", LocalPath: local, RemotePath: "IMG_0001.CR3",
		CreateAlbum: true, ChunkBytes: 1 << 20, Wait: time.Minute,
		Progress: func(sent, _ int64) { progress = append(progress, sent) },
	})
	if err != nil {
		t.Fatalf("upload: %v (%+v)", err, res)
	}
	if res.Status != "uploaded" || len(progress) != 6 {
		t.Fatalf("result = %+v, progress = %v", res, progress)
	}
	if _, err := mem.Stat(ctx, res.SHA256); err != nil {
		t.Fatal("must be archived before the upload reports success")
	}

	// Same bytes again, elsewhere: deduplicated, nothing sent.
	again, err := cl.UploadFile(ctx, client.UploadOptions{Album: "trips/2026/iceland", Catalog: "raw",
		LocalPath: local, RemotePath: "copies/IMG_0001.CR3", Wait: time.Minute})
	if err != nil || again.Status != "deduplicated" {
		t.Fatalf("dedup = %+v, %v", again, err)
	}

	// Missing album without create_album is a clear 404.
	if _, err := cl.UploadFile(ctx, client.UploadOptions{Album: "nope", Catalog: "raw", LocalPath: local,
		RemotePath: "x.CR3"}); !client.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("missing album: %v", err)
	}

	album, err := cl.LookupAlbum(ctx, "trips/2026/iceland")
	if err != nil || album.Catalogs["raw"].Files != 2 {
		t.Fatalf("album = %+v, %v", album, err)
	}
	tree, err := cl.Tree(ctx, "trips")
	if err != nil || len(tree.Directories) != 1 || tree.Directories[0].Path != "trips/2026" {
		t.Fatalf("tree = %+v, %v", tree, err)
	}

	files, err := cl.ListFiles(ctx, album.ID, "raw", "")
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %+v, %v", files, err)
	}
	dest := filepath.Join(dir, "download", "IMG_0001.CR3")
	if skipped, err := cl.Download(ctx, files[1], dest); err != nil || skipped {
		t.Fatalf("download: %v skipped=%v", err, skipped)
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded bytes differ")
	}
	if skipped, err := cl.Download(ctx, files[1], dest); err != nil || !skipped {
		t.Fatalf("second download should skip: %v", err)
	}

	var checks []client.FileCheck
	sum, err := cl.VerifyAlbum(ctx, album.ID, "", true, func(fc client.FileCheck) { checks = append(checks, fc) })
	if err != nil || !sum.OK || sum.Files != 2 || len(checks) != 2 {
		t.Fatalf("verify = %+v %+v, %v", sum, checks, err)
	}

	// HTML can never be served inline from this origin.
	html := filepath.Join(dir, "x.html")
	_ = os.WriteFile(html, []byte("<script>alert(1)</script>"), 0o644)
	hr, err := cl.UploadFile(ctx, client.UploadOptions{Album: "trips/2026/iceland", Catalog: "processed",
		LocalPath: html, RemotePath: "x.html", Wait: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.URL + "/api/v1/files/" + hr.FileID + "/content")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" ||
		resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("unsafe content served with %q", ct)
	}

	// Unauthenticated requests are refused on the header listener.
	locked := NewEcho()
	s.Register(locked, auth.Header(""))
	rec := httptest.NewRecorder()
	locked.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tree", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: %d", rec.Code)
	}
}
