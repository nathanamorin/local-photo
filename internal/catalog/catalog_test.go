package catalog

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	s, err := Parse("", "processed")
	if err != nil || !reflect.DeepEqual(s.Names, []string{"raw", "processed"}) || s.View != "processed" {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	s, err = Parse(" RAW, processed ,exports", "exports")
	if err != nil || !reflect.DeepEqual(s.Names, []string{"raw", "processed", "exports"}) || s.View != "exports" {
		t.Fatalf("custom: %+v %v", s, err)
	}
	if _, err := Parse("raw,processed", "web"); err == nil {
		t.Fatal("expected unknown view catalog error")
	}
	if _, err := Parse("raw,raw", ""); err == nil {
		t.Fatal("expected duplicate error")
	}
	if _, err := Parse("raw,../x", ""); err == nil {
		t.Fatal("expected invalid name error")
	}
	if s, _ := Parse("raw,processed", ""); s.View != "" {
		t.Fatal("empty view should disable the view")
	}
}

func TestAuto(t *testing.T) {
	s, _ := Parse("", "processed")
	cases := map[string]string{
		"IMG_0001.CR3":     "raw",
		"dsc.nef":          "raw",
		"IMG_0001.jpg":     "processed",
		"IMG_0001.CR3.xmp": "raw",
		"IMG_0001.jpg.xmp": "processed",
		"export.tif":       "processed",
		"README":           "processed",
	}
	for name, want := range cases {
		if got := s.Auto(name); got != want {
			t.Errorf("Auto(%q) = %q, want %q", name, got, want)
		}
	}
	sibs := []string{"IMG_1.CR3", "IMG_1.xmp", "IMG_2.jpg", "IMG_2.xmp"}
	if got := s.AutoWithSiblings("IMG_1.xmp", sibs); got != "raw" {
		t.Errorf("bare sidecar next to RAW = %q", got)
	}
	if got := s.AutoWithSiblings("IMG_2.xmp", sibs); got != "processed" {
		t.Errorf("bare sidecar next to JPEG = %q", got)
	}
	only, _ := Parse("originals,edits", "edits")
	if got := only.Auto("a.CR3"); got != "" {
		t.Errorf("Auto without raw catalog = %q, want empty", got)
	}
}
