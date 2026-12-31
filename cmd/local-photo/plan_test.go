package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nathanamorin/local-photo/internal/catalog"
)

func TestBuildPlan(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"day1/IMG_1.CR3", "day1/IMG_1.xmp", "day1/IMG_1.jpg", "day1/.DS_Store", ".hidden/x.jpg", "cover.png"} {
		p := filepath.Join(dir, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(f), 0o644)
	}
	cats, _ := catalog.Parse("", "processed")
	plan, err := buildPlan([]string{dir}, planOptions{catalog: "auto", catalogs: cats, prefix: "shoot"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range plan {
		got[it.Path] = it.Catalog
	}
	want := map[string]string{
		"shoot/day1/IMG_1.CR3": "raw", "shoot/day1/IMG_1.xmp": "raw",
		"shoot/day1/IMG_1.jpg": "processed", "shoot/cover.png": "processed",
	}
	if len(got) != len(want) {
		t.Fatalf("plan = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s -> %q, want %q", k, got[k], v)
		}
	}
	// Two inputs mapping to the same destination is a usage error.
	a, b := filepath.Join(dir, "cover.png"), filepath.Join(dir, ".hidden", "cover.png")
	_ = os.WriteFile(b, []byte("other"), 0o644)
	if _, err := buildPlan([]string{a, b}, planOptions{catalog: "processed", catalogs: cats}); err == nil {
		t.Fatal("expected duplicate destination error")
	}
	if _, err := buildPlan([]string{a}, planOptions{catalog: "exports", catalogs: cats}); err == nil {
		t.Fatal("expected unknown catalog error")
	}
}
