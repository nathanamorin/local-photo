package paths

import (
	"errors"
	"reflect"
	"testing"
)

func TestClean(t *testing.T) {
	good := map[string]string{
		"family/2026/july-4":  "family/2026/july-4",
		"/leading/trailing/":  "leading/trailing",
		"  spaced  ":          "spaced",
		"IMG_0001.CR3":        "IMG_0001.CR3",
		"día de los muertos":  "día de los muertos",
		"a/.hidden/file.xmp":  "a/.hidden/file.xmp",
		"day 1/IMG 0001.jpeg": "day 1/IMG 0001.jpeg",
	}
	for in, want := range good {
		got, err := Clean(in)
		if err != nil || got != want {
			t.Errorf("Clean(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"", "/", "..", "a/../b", "a/./b", "a//b", `a\b`, "a/\x00b", "a/ b", "a/b /c", "\xff"}
	for _, in := range bad {
		if _, err := Clean(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("Clean(%q) err = %v; want ErrInvalid", in, err)
		}
	}
	if p, err := CleanOptional(" / "); err != nil || p != "" {
		t.Errorf("CleanOptional root = %q, %v", p, err)
	}
}

func TestHelpers(t *testing.T) {
	if Parent("a/b/c") != "a/b" || Parent("a") != "" {
		t.Fatal("Parent")
	}
	if Base("a/b/c") != "c" || Base("a") != "a" {
		t.Fatal("Base")
	}
	if !IsWithin("a/b", "a") || !IsWithin("a", "a") || IsWithin("ab", "a") || !IsWithin("x", "") {
		t.Fatal("IsWithin")
	}
	if got := Ancestors("a/b/c"); !reflect.DeepEqual(got, []string{"a", "a/b"}) {
		t.Fatalf("Ancestors = %v", got)
	}
	if got := Ancestors("a"); got != nil {
		t.Fatalf("Ancestors(a) = %v", got)
	}
}
