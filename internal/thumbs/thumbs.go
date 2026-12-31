// Package thumbs renders and caches JPEG thumbnails for browsable image
// formats (JPEG, PNG, GIF, WebP, TIFF, BMP), honoring EXIF orientation.
// RAW formats aren't decoded; the UI shows a placeholder for them.
package thumbs

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // register decoders
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/rwcarlsen/goexif/exif"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// ErrUnsupported means the file isn't an image format we render.
var ErrUnsupported = errors.New("no thumbnail for this file type")

// maxPixels bounds decoding (decoded images are width*height*4 bytes).
const maxPixels = 120_000_000

var supported = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true,
	"image/tiff": true, "image/bmp": true,
}

// Supported reports whether a content type can be thumbnailed.
func Supported(contentType string) bool {
	ct, _, _ := strings.Cut(contentType, ";")
	return supported[strings.TrimSpace(strings.ToLower(ct))]
}

// Sizes are the allowed thumbnail edge lengths.
var Sizes = []int{256, 512, 1024, 2048}

// Clamp picks the smallest allowed size >= want.
func Clamp(want int) int {
	for _, s := range Sizes {
		if want <= s {
			return s
		}
	}
	return Sizes[len(Sizes)-1]
}

// Cache stores generated thumbnails on disk, keyed by content hash.
type Cache struct {
	dir string
	sem chan struct{}
}

// New returns a thumbnail cache in dir, rendering at most concurrency
// images at a time.
func New(dir string, concurrency int) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	if concurrency <= 0 {
		concurrency = 2
	}
	return &Cache{dir: dir, sem: make(chan struct{}, concurrency)}, nil
}

func (c *Cache) path(sha string, size int) string {
	return filepath.Join(c.dir, sha[:2], fmt.Sprintf("%s-%d.jpg", sha, size))
}

// Get returns the path of a cached thumbnail, rendering it from src
// (opened on demand) if needed.
func (c *Cache) Get(sha, contentType string, size int, open func() (io.ReadSeekCloser, error)) (string, error) {
	if !Supported(contentType) {
		return "", ErrUnsupported
	}
	size = Clamp(size)
	p := c.path(sha, size)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	if _, err := os.Stat(p); err == nil { // rendered while we waited
		return p, nil
	}
	src, err := open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	data, err := render(src, size)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return "", err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

func render(src io.ReadSeeker, size int) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if cfg.Width*cfg.Height > maxPixels {
		return nil, fmt.Errorf("%w: image too large to thumbnail (%dx%d)", ErrUnsupported, cfg.Width, cfg.Height)
	}
	orientation := 1
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if x, err := exif.Decode(src); err == nil {
		if tag, err := x.Get(exif.Orientation); err == nil {
			if v, err := tag.Int(0); err == nil {
				orientation = v
			}
		}
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	scale := float64(size) / float64(max(w, h))
	if scale > 1 {
		scale = 1
	}
	tw, th := max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	out := orient(dst, orientation)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 82}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// orient applies an EXIF orientation (1-8) to img.
func orient(img *image.RGBA, o int) image.Image {
	if o <= 1 || o > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	swap := o >= 5
	dw, dh := w, h
	if swap {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var nx, ny int
			switch o {
			case 2:
				nx, ny = w-1-x, y
			case 3:
				nx, ny = w-1-x, h-1-y
			case 4:
				nx, ny = x, h-1-y
			case 5:
				nx, ny = y, x
			case 6:
				nx, ny = h-1-y, x
			case 7:
				nx, ny = h-1-y, w-1-x
			case 8:
				nx, ny = y, w-1-x
			}
			dst.SetRGBA(nx, ny, img.RGBAAt(x, y))
		}
	}
	return dst
}
