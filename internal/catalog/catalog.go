// Package catalog describes the catalogs inside every album (by default
// "raw" and "processed") and how a file is assigned to one automatically.
package catalog

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Defaults used when LOCAL_PHOTO_CATALOGS / LOCAL_PHOTO_VIEW_CATALOG are unset.
const (
	Raw       = "raw"
	Processed = "processed"
)

var DefaultCatalogs = []string{Raw, Processed}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Set is the globally configured list of catalogs plus the one published to
// the symlinked view.
type Set struct {
	Names []string `json:"catalogs"`
	// View is the catalog exposed through the symlinked directory tree;
	// empty disables the view.
	View string `json:"view_catalog"`
}

// Parse builds a Set from a comma-separated list and a view catalog name.
func Parse(list, view string) (Set, error) {
	var names []string
	seen := map[string]bool{}
	for _, n := range strings.Split(list, ",") {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if !nameRE.MatchString(n) {
			return Set{}, fmt.Errorf("invalid catalog name %q (lowercase letters, digits, '-' and '_')", n)
		}
		if seen[n] {
			return Set{}, fmt.Errorf("duplicate catalog %q", n)
		}
		seen[n] = true
		names = append(names, n)
	}
	if len(names) == 0 {
		names = append(names, DefaultCatalogs...)
		for _, n := range names {
			seen[n] = true
		}
	}
	view = strings.ToLower(strings.TrimSpace(view))
	if view != "" && !seen[view] {
		return Set{}, fmt.Errorf("view catalog %q is not one of the configured catalogs %v", view, names)
	}
	return Set{Names: names, View: view}, nil
}

// Has reports whether name is a configured catalog.
func (s Set) Has(name string) bool {
	for _, n := range s.Names {
		if n == name {
			return true
		}
	}
	return false
}

// rawExtensions are camera RAW formats (lowercase, without the dot).
var rawExtensions = map[string]bool{
	"3fr": true, "ari": true, "arw": true, "bay": true, "braw": true, "cr2": true, "cr3": true,
	"crw": true, "dcr": true, "dng": true, "erf": true, "fff": true, "iiq": true, "k25": true,
	"kdc": true, "mef": true, "mos": true, "mrw": true, "nef": true, "nrw": true, "orf": true,
	"pef": true, "raf": true, "raw": true, "rw2": true, "rwl": true, "sr2": true, "srf": true,
	"srw": true, "x3f": true,
}

// sidecarExtensions belong with the file they describe (IMG_1.CR3.xmp or
// IMG_1.xmp) rather than being classified on their own.
var sidecarExtensions = map[string]bool{"xmp": true, "pp3": true, "dop": true, "on1": true}

func ext(name string) string {
	return strings.TrimPrefix(strings.ToLower(path.Ext(name)), ".")
}

// IsRaw reports whether name has a camera RAW extension.
func IsRaw(name string) bool { return rawExtensions[ext(name)] }

// IsSidecar reports whether name is an editing sidecar (.xmp etc).
func IsSidecar(name string) bool { return sidecarExtensions[ext(name)] }

// Auto picks a catalog for name using the default raw/processed split:
// RAW files go to "raw", everything else to "processed". A sidecar follows
// the file it is attached to ("IMG_1.CR3.xmp" -> raw); a bare sidecar
// ("IMG_1.xmp") is classified by sibling, see AutoWithSiblings. Auto
// returns "" when the result isn't a configured catalog.
func (s Set) Auto(name string) string {
	c := Processed
	base := name
	if IsSidecar(base) {
		base = strings.TrimSuffix(base, path.Ext(base))
	}
	if IsRaw(base) {
		c = Raw
	}
	if !s.Has(c) {
		return ""
	}
	return c
}

// AutoWithSiblings is Auto, but a bare sidecar "IMG_1.xmp" goes to "raw"
// when a RAW sibling "IMG_1.<raw ext>" is in siblings (names in the same
// directory).
func (s Set) AutoWithSiblings(name string, siblings []string) string {
	if IsSidecar(name) {
		stem := strings.TrimSuffix(name, path.Ext(name))
		if path.Ext(stem) == "" { // bare sidecar: IMG_1.xmp
			for _, sib := range siblings {
				if strings.TrimSuffix(sib, path.Ext(sib)) == stem && IsRaw(sib) && s.Has(Raw) {
					return Raw
				}
			}
		}
	}
	return s.Auto(name)
}
