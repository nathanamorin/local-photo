package thumbs

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"testing"
)

type rsc struct{ *bytes.Reader }

func (rsc) Close() error { return nil }

func TestGet(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for x := 0; x < 400; x++ {
		for y := 0; y < 200; y++ {
			src.Set(x, y, color.RGBA{uint8(x), uint8(y), 100, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, nil); err != nil {
		t.Fatal(err)
	}
	c, err := New(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	sha := "ab" + string(bytes.Repeat([]byte("0"), 62))
	opens := 0
	open := func() (io.ReadSeekCloser, error) { opens++; return rsc{bytes.NewReader(buf.Bytes())}, nil }
	p, err := c.Get(sha, "image/jpeg", 200, open)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(p)
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil || cfg.Width != 256 || cfg.Height != 128 {
		t.Fatalf("thumbnail %dx%d, %v", cfg.Width, cfg.Height, err)
	}
	if _, err := c.Get(sha, "image/jpeg", 256, open); err != nil || opens != 1 {
		t.Fatalf("expected cached thumbnail, opens=%d err=%v", opens, err)
	}
	if _, err := c.Get(sha, "image/x-canon-cr3", 256, open); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("RAW should be unsupported: %v", err)
	}
	if Clamp(10) != 256 || Clamp(600) != 1024 || Clamp(99999) != 2048 {
		t.Fatal("Clamp")
	}
}

func TestOrient(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255})
	out := orient(img, 6) // rotate 90° clockwise
	if b := out.Bounds(); b.Dx() != 2 || b.Dy() != 3 {
		t.Fatalf("bounds %v", b)
	}
	if r, _, _, _ := out.At(1, 0).RGBA(); r != 0xffff {
		t.Fatal("top-left should move to top-right")
	}
}
