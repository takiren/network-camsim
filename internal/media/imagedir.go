package media

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Image selection orders for [NewImageSource].
const (
	OrderRandom     = "random"
	OrderSequential = "sequential"
)

// MaxImageSize bounds a single JPEG file read from an [ImageDir].
const MaxImageSize = 32 << 20

// maxRTPJPEGDim is the maximum width and height allowed by RFC 2435 (255 * 8).
const maxRTPJPEGDim = 2040

// rtpJPEGQuality is the quality used when normalizing a JPEG for RFC 2435.
const rtpJPEGQuality = 85

// ErrNoImages is returned by [LoadImageDir] when the directory contains no
// JPEG files.
var ErrNoImages = errors.New("no JPEG images found")

// ImageDir holds the validated list of JPEG files in a directory. It is
// immutable and safe for concurrent use by any number of [Source] instances.
type ImageDir struct {
	dir   string
	files []string
	info  Info
}

// LoadImageDir scans dir for regular JPEG files (.jpg / .jpeg, case-insensitive,
// ignoring hidden files), sorts them in natural order, and validates the first
// image to obtain the source dimensions.
func LoadImageDir(dir string) (*ImageDir, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("media: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("media: %s: not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("media: %w", err)
	}

	var files []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !isJPEGExt(name) {
			continue
		}
		full := filepath.Join(dir, name)
		st, err := os.Stat(full)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		files = append(files, full)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("media: %s: %w", dir, ErrNoImages)
	}

	sort.Slice(files, func(i, j int) bool {
		return naturalLess(filepath.Base(files[i]), filepath.Base(files[j]))
	})

	// Validate the first image eagerly so a misconfigured directory fails at
	// startup instead of serving broken data.
	raw, err := readJPEGFile(files[0])
	if err != nil {
		return nil, fmt.Errorf("media: %w", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("media: %s: invalid JPEG: %w", files[0], err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("media: %s: invalid JPEG dimensions %dx%d", files[0], cfg.Width, cfg.Height)
	}
	w, h := rtpJPEGDimensions(cfg.Width, cfg.Height)

	return &ImageDir{
		dir:   dir,
		files: files,
		info: Info{
			Codec:   CodecMJPEG,
			Width:   w,
			Height:  h,
			GOPSize: 1,
			Frames:  len(files),
		},
	}, nil
}

// Dir returns the directory path.
func (d *ImageDir) Dir() string { return d.dir }

// Files returns a copy of the sorted JPEG file paths.
func (d *ImageDir) Files() []string {
	out := make([]string, len(d.files))
	copy(out, d.files)
	return out
}

// Info returns a description of the image directory source.
func (d *ImageDir) Info() Info { return d.info }

func isJPEGExt(name string) bool {
	ext := filepath.Ext(name)
	return strings.EqualFold(ext, ".jpg") || strings.EqualFold(ext, ".jpeg")
}

// readJPEGFile reads a regular JPEG file and verifies its SOI header.
func readJPEGFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	if fi.Size() > MaxImageSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, MaxImageSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return nil, fmt.Errorf("%s: not a JPEG file", path)
	}
	return data, nil
}

// imageFrame holds the currently active JPEG image. raw is the original file
// returned for ONVIF snapshots; rtp is lazily normalized to RFC 2435 only when
// an RTSP subscriber actually needs it.
type imageFrame struct {
	raw     []byte
	rtpOnce sync.Once
	rtp     []byte
	rtpErr  error
}

func (f *imageFrame) rtpJPEG() ([]byte, error) {
	f.rtpOnce.Do(func() {
		f.rtp, f.rtpErr = normalizeRTPJPEG(f.raw)
	})
	return f.rtp, f.rtpErr
}

// normalizeRTPJPEG converts any valid JPEG into a baseline YUV420 JPEG using
// standard Huffman tables, no unsupported APP markers, and dimensions that are
// multiples of 8 up to 2040x2040, as required by RFC 2435 (rtpmjpeg.Encoder).
func normalizeRTPJPEG(raw []byte) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode jpeg: %w", err)
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := rtpJPEGDimensions(srcW, srcH)

	var out image.Image
	if dstW == srcW && dstH == srcH {
		out = ensureColorImage(img)
	} else {
		out = resizeBilinearRGBA(img, dstW, dstH)
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: rtpJPEGQuality}); err != nil {
		return nil, fmt.Errorf("encode rtp jpeg: %w", err)
	}
	return buf.Bytes(), nil
}

// rtpJPEGDimensions computes dimensions that satisfy RFC 2435: both width and
// height are multiples of 8 in [8, 2040], preserving aspect ratio when scaling
// down.
func rtpJPEGDimensions(w, h int) (int, int) {
	if w > maxRTPJPEGDim || h > maxRTPJPEGDim {
		if w >= h {
			h = h * maxRTPJPEGDim / w
			w = maxRTPJPEGDim
		} else {
			w = w * maxRTPJPEGDim / h
			h = maxRTPJPEGDim
		}
	}
	w = max((w/8)*8, 8)
	h = max((h/8)*8, 8)
	return w, h
}

// ensureColorImage ensures img encodes as 3-component YUV420 in image/jpeg.
// Standard image/jpeg encodes *image.Gray as 1-component, which RFC 2435 does
// not accept, and *image.YCbCr preserves its original subsample ratio (e.g.
// 4:4:4), so non-4:2:0 images are converted to RGBA first.
func ensureColorImage(img image.Image) image.Image {
	if yc, ok := img.(*image.YCbCr); ok && yc.SubsampleRatio == image.YCbCrSubsampleRatio420 {
		return yc
	}
	if rgba, ok := img.(*image.RGBA); ok {
		return rgba
	}
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := range b.Dy() {
		for x := range b.Dx() {
			dst.Set(x, y, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// resizeBilinearRGBA scales img to dstW x dstH using bilinear interpolation.
func resizeBilinearRGBA(img image.Image, dstW, dstH int) *image.RGBA {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := range dstH {
		sy := (float64(dy)+0.5)*float64(srcH)/float64(dstH) - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := min(y0+1, srcH-1)
		wy := sy - float64(y0)

		for dx := range dstW {
			sx := (float64(dx)+0.5)*float64(srcW)/float64(dstW) - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := min(x0+1, srcW-1)
			wx := sx - float64(x0)

			r00, g00, b00, _ := img.At(b.Min.X+x0, b.Min.Y+y0).RGBA()
			r10, g10, b10, _ := img.At(b.Min.X+x1, b.Min.Y+y0).RGBA()
			r01, g01, b01, _ := img.At(b.Min.X+x0, b.Min.Y+y1).RGBA()
			r11, g11, b11, _ := img.At(b.Min.X+x1, b.Min.Y+y1).RGBA()

			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy

			r := uint8((float64(r00)*w00 + float64(r10)*w10 + float64(r01)*w01 + float64(r11)*w11) / 257.0)
			g := uint8((float64(g00)*w00 + float64(g10)*w10 + float64(g01)*w01 + float64(g11)*w11) / 257.0)
			bl := uint8((float64(b00)*w00 + float64(b10)*w10 + float64(b01)*w01 + float64(b11)*w11) / 257.0)
			dst.SetRGBA(dx, dy, color.RGBA{R: r, G: g, B: bl, A: 255})
		}
	}
	return dst
}

// imageDeck yields file indices in either sequential or shuffled-bag random
// order. In random mode every image is shown once before reshuffling, and the
// boundary between bags never repeats the same image when len >= 2.
type imageDeck struct {
	n       int
	random  bool
	rng     *rand.Rand
	order   []int
	pos     int
	lastIdx int
}

func newImageDeck(n int, random bool, rng *rand.Rand) *imageDeck {
	d := &imageDeck{
		n:       n,
		random:  random,
		rng:     rng,
		order:   make([]int, n),
		lastIdx: -1,
	}
	for i := range n {
		d.order[i] = i
	}
	if random {
		d.shuffle()
	}
	return d
}

func (d *imageDeck) next() int {
	if d.pos >= d.n {
		d.pos = 0
		if d.random {
			d.shuffle()
		}
	}
	idx := d.order[d.pos]
	d.pos++
	d.lastIdx = idx
	return idx
}

func (d *imageDeck) shuffle() {
	d.rng.Shuffle(d.n, func(i, j int) {
		d.order[i], d.order[j] = d.order[j], d.order[i]
	})
	if d.n >= 2 && d.order[0] == d.lastIdx {
		swap := 1 + d.rng.IntN(d.n-1)
		d.order[0], d.order[swap] = d.order[swap], d.order[0]
	}
}

// naturalLess compares two strings with embedded unsigned integers ordered
// numerically (e.g. "img2.jpg" < "img10.jpg").
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := isDigit(a[ia])
		db := isDigit(b[ib])
		if da && db {
			ja := ia
			for ja < len(a) && isDigit(a[ja]) {
				ja++
			}
			jb := ib
			for jb < len(b) && isDigit(b[jb]) {
				jb++
			}
			na := strings.TrimLeft(a[ia:ja], "0")
			nb := strings.TrimLeft(b[ib:jb], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			// Equal numeric value: shorter leading-zero run comes first.
			if (ja - ia) != (jb - ib) {
				return (ja - ia) < (jb - ib)
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			return a[ia] < b[ib]
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
