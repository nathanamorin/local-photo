// Package paths validates and normalizes the slash-separated paths used for
// album locations ("family/2026/july-4") and for files inside an album's
// catalog ("day1/IMG_0001.CR3").
//
// These strings end up as directory and file names on disk (the symlinked
// view) and as object keys, so they are deliberately strict: no absolute
// paths, no "." or ".." segments, no empty segments, no backslashes, no
// control characters, and valid UTF-8 only.
package paths

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxSegmentBytes = 255 // common filesystem name limit
	maxPathBytes    = 1024
)

// ErrInvalid is wrapped by every validation error.
var ErrInvalid = errors.New("invalid path")

// Clean validates p and returns its canonical form (surrounding slashes and
// whitespace trimmed). It rejects anything that could escape a directory or
// would be ambiguous on disk.
func Clean(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "/")
	if p == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalid)
	}
	if len(p) > maxPathBytes {
		return "", fmt.Errorf("%w: longer than %d bytes", ErrInvalid, maxPathBytes)
	}
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("%w: not valid UTF-8", ErrInvalid)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("%w: backslashes are not allowed", ErrInvalid)
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: control characters are not allowed", ErrInvalid)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "":
			return "", fmt.Errorf("%w: empty segment in %q", ErrInvalid, p)
		case seg == "." || seg == "..":
			return "", fmt.Errorf("%w: %q segments are not allowed", ErrInvalid, seg)
		case strings.TrimSpace(seg) != seg:
			return "", fmt.Errorf("%w: segment %q has leading or trailing spaces", ErrInvalid, seg)
		case len(seg) > maxSegmentBytes:
			return "", fmt.Errorf("%w: segment longer than %d bytes", ErrInvalid, maxSegmentBytes)
		}
	}
	return p, nil
}

// CleanOptional is Clean, except the empty string (the root) is allowed.
func CleanOptional(p string) (string, error) {
	if strings.Trim(strings.TrimSpace(p), "/") == "" {
		return "", nil
	}
	return Clean(p)
}

// Parent returns the directory containing p ("" for a top-level entry).
func Parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// Base returns the last segment of p.
func Base(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// IsWithin reports whether p equals dir or lies underneath it. The root
// ("") contains everything.
func IsWithin(p, dir string) bool {
	if dir == "" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// Ancestors returns every proper ancestor directory of p, outermost first:
// "a/b/c" -> ["a", "a/b"].
func Ancestors(p string) []string {
	var out []string
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return out
}
