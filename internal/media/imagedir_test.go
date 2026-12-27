package media

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
)

// makeSolidJPEG encodes a w x h solid-colored image as JPEG.
func makeSolidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeGrayJPEG(t *testing.T, w, h int, v uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetGray(x, y, color.Gray{Y: v})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadImageDir(t *testing.T) {
	dir := t.TempDir()
	jpg := makeSolidJPEG(t, 160, 120, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	// Natural sort order should put img2 before img10.
	for _, name := range []string{"img10.jpg", "img2.JPG", "img1.jpeg", ".hidden.jpg", "notes.txt", "pic.png"} {
		writeFile(t, filepath.Join(dir, name), jpg)
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}

	id, err := LoadImageDir(dir)
	if err != nil {
		t.Fatalf("LoadImageDir() error = %v", err)
	}
	var gotNames []string
	for _, f := range id.Files() {
		gotNames = append(gotNames, filepath.Base(f))
	}
	wantNames := []string{"img1.jpeg", "img2.JPG", "img10.jpg"}
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("Files() = %v, want %v", gotNames, wantNames)
	}
	wantInfo := Info{Codec: CodecMJPEG, Width: 160, Height: 120, GOPSize: 1, Frames: 3}
	if got := id.Info(); got != wantInfo {
		t.Errorf("Info() = %+v, want %+v", got, wantInfo)
	}
}

func TestLoadImageDirErrors(t *testing.T) {
	t.Run("missing dir", func(t *testing.T) {
		if _, err := LoadImageDir(filepath.Join(t.TempDir(), "nope")); err == nil {
			t.Error("LoadImageDir(missing) succeeded")
		}
	})
	t.Run("not a dir", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "file.jpg")
		writeFile(t, p, makeSolidJPEG(t, 16, 16, color.RGBA{A: 255}))
		if _, err := LoadImageDir(p); err == nil {
			t.Error("LoadImageDir(file) succeeded")
		}
	})
	t.Run("empty dir", func(t *testing.T) {
		_, err := LoadImageDir(t.TempDir())
		if !errors.Is(err, ErrNoImages) {
			t.Errorf("LoadImageDir(empty) error = %v, want ErrNoImages", err)
		}
	})
	t.Run("only non-jpeg files", func(t *testing.T) {
		d := t.TempDir()
		writeFile(t, filepath.Join(d, "a.png"), []byte("not a jpeg"))
		_, err := LoadImageDir(d)
		if !errors.Is(err, ErrNoImages) {
			t.Errorf("LoadImageDir(non-jpeg) error = %v, want ErrNoImages", err)
		}
	})
	t.Run("corrupt first jpeg", func(t *testing.T) {
		d := t.TempDir()
		writeFile(t, filepath.Join(d, "bad.jpg"), []byte("not really jpeg"))
		if _, err := LoadImageDir(d); err == nil {
			t.Error("LoadImageDir(corrupt) succeeded")
		}
	})
}

func TestNormalizeRTPJPEGRoundTrip(t *testing.T) {
	tests := []struct {
		name         string
		raw          []byte
		wantW, wantH int
	}{
		{"standard 160x120", makeSolidJPEG(t, 160, 120, color.RGBA{R: 20, G: 180, B: 40, A: 255}), 160, 120},
		{"non-multiple of 8", makeSolidJPEG(t, 101, 77, color.RGBA{R: 100, G: 100, B: 220, A: 255}), 96, 72},
		{"over 2040 limit", makeSolidJPEG(t, 2400, 1200, color.RGBA{R: 250, G: 120, B: 10, A: 255}), 2040, 1016},
		{"grayscale jpeg", makeGrayJPEG(t, 64, 48, 128), 64, 48},
	}

	forma := &format.MJPEG{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			norm, err := normalizeRTPJPEG(tt.raw)
			if err != nil {
				t.Fatalf("normalizeRTPJPEG() error = %v", err)
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(norm))
			if err != nil {
				t.Fatalf("DecodeConfig(normalized) error = %v", err)
			}
			if cfg.Width != tt.wantW || cfg.Height != tt.wantH {
				t.Errorf("dimensions = %dx%d, want %dx%d", cfg.Width, cfg.Height, tt.wantW, tt.wantH)
			}

			enc, err := forma.CreateEncoder()
			if err != nil {
				t.Fatal(err)
			}
			pkts, err := enc.Encode(norm)
			if err != nil {
				t.Fatalf("rtpmjpeg.Encoder.Encode() error = %v", err)
			}
			if len(pkts) == 0 {
				t.Fatal("rtpmjpeg.Encoder.Encode() produced 0 packets")
			}

			dec, err := forma.CreateDecoder()
			if err != nil {
				t.Fatal(err)
			}
			var decoded []byte
			for _, p := range pkts {
				img, err := dec.Decode(p)
				if err == nil {
					decoded = img
				}
			}
			if len(decoded) == 0 {
				t.Fatal("rtpmjpeg.Decoder did not produce a JPEG frame")
			}
			if _, err := jpeg.Decode(bytes.NewReader(decoded)); err != nil {
				t.Fatalf("jpeg.Decode(RTP round-trip) error = %v", err)
			}
		})
	}
}

func makeTestImageDir(t *testing.T, count int) (*ImageDir, [][]byte) {
	t.Helper()
	dir := t.TempDir()
	raws := make([][]byte, count)
	for i := range count {
		c := color.RGBA{R: uint8((i*73 + 30) % 256), G: uint8((i*137 + 60) % 256), B: uint8((i*199 + 90) % 256), A: 255}
		raws[i] = makeSolidJPEG(t, 64, 48, c)
		writeFile(t, filepath.Join(dir, "img"+string(rune('1'+i))+".jpg"), raws[i])
	}
	id, err := LoadImageDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return id, raws
}

func newTestImageSource(t *testing.T, dir *ImageDir, fps int, interval time.Duration, order string, opts ...Option) (*Source, *fakeTicker, *fakeTicker) {
	t.Helper()
	frameT := &fakeTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
	slideT := &fakeTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
	opts = append(opts,
		WithTicker(func(d time.Duration) Ticker {
			frameT.interval = d
			return frameT
		}),
		WithSlideTicker(func(d time.Duration) Ticker {
			slideT.interval = d
			return slideT
		}),
	)
	src, err := NewImageSource(dir, fps, interval, order, opts...)
	if err != nil {
		t.Fatalf("NewImageSource() error = %v", err)
	}
	t.Cleanup(src.Close)
	return src, frameT, slideT
}

func TestNewImageSourceSequential(t *testing.T) {
	id, raws := makeTestImageDir(t, 3)
	src, frameT, slideT := newTestImageSource(t, id, 2, 5*time.Second, OrderSequential)

	if src.Codec() != CodecMJPEG {
		t.Errorf("Codec() = %q, want %q", src.Codec(), CodecMJPEG)
	}
	if src.Stream() != nil {
		t.Error("Stream() != nil for image directory source")
	}
	if frameT.interval != 500*time.Millisecond {
		t.Errorf("frame ticker = %v, want 500ms", frameT.interval)
	}
	if slideT.interval != 5*time.Second {
		t.Errorf("slide ticker = %v, want 5s", slideT.interval)
	}

	// Initial snapshot is image 0 immediately on startup.
	if !bytes.Equal(src.Snapshot(), raws[0]) {
		t.Fatalf("initial Snapshot() does not match img1")
	}

	sub := subscribe(t, src)
	frameT.tick(t)
	au0 := recv(t, sub)
	if !au0.IDR || au0.PTS != 0 || len(au0.JPEG) == 0 {
		t.Fatalf("au0 = IDR:%v PTS:%d len(JPEG):%d", au0.IDR, au0.PTS, len(au0.JPEG))
	}

	// Advance through img2, img3, and wrap back to img1.
	for i := 1; i <= 3; i++ {
		slideT.tick(t)
		// Tick once more to guarantee the slide update has been processed before reading Snapshot.
		frameT.tick(t)
		au := recv(t, sub)
		if wantPTS := int64(i) * ClockRate / 2; au.PTS != wantPTS {
			t.Errorf("step %d: PTS = %d, want %d", i, au.PTS, wantPTS)
		}
		if !bytes.Equal(src.Snapshot(), raws[i%3]) {
			t.Errorf("step %d: Snapshot() does not match img%d", i, i%3+1)
		}
	}
}

func TestNewImageSourceRandomDeck(t *testing.T) {
	id, raws := makeTestImageDir(t, 5)
	src, frameT, slideT := newTestImageSource(t, id, 1, 5*time.Second, OrderRandom, WithRandSeed(42))

	indexOf := func(b []byte) int {
		for i, r := range raws {
			if bytes.Equal(b, r) {
				return i
			}
		}
		return -1
	}

	// Walk 3 full bags (15 slides): every bag must contain all 5 images once,
	// and consecutive slides across bag boundaries must never repeat.
	var seq []int
	seq = append(seq, indexOf(src.Snapshot()))
	for range 14 {
		slideT.tick(t)
		// Synchronize via frameT (no subscriber, exercises no-subscriber fast path too).
		frameT.tick(t)
		seq = append(seq, indexOf(src.Snapshot()))
	}

	for bag := range 3 {
		seen := make(map[int]bool)
		for _, idx := range seq[bag*5 : (bag+1)*5] {
			if idx < 0 {
				t.Fatalf("unknown snapshot in sequence %v", seq)
			}
			if seen[idx] {
				t.Fatalf("duplicate image %d in bag %d: %v", idx, bag, seq)
			}
			seen[idx] = true
		}
	}
	for i := 1; i < len(seq); i++ {
		if seq[i] == seq[i-1] {
			t.Fatalf("adjacent duplicate image %d at pos %d: %v", seq[i], i, seq)
		}
	}
}

func TestNewImageSourceErrors(t *testing.T) {
	id, _ := makeTestImageDir(t, 1)
	if _, err := NewImageSource(nil, 1, time.Second, OrderRandom); err == nil {
		t.Error("nil dir succeeded")
	}
	if _, err := NewImageSource(id, 0, time.Second, OrderRandom); err == nil {
		t.Error("fps=0 succeeded")
	}
	if _, err := NewImageSource(id, 1, 0, OrderRandom); err == nil {
		t.Error("interval=0 succeeded")
	}
	if _, err := NewImageSource(id, 1, time.Second, "bogus"); err == nil {
		t.Error("invalid order succeeded")
	}
}
