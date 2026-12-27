package rtsp

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/takiren/network-camsim/internal/media"
)

func makeTestJPEGFile(t *testing.T, path string, w, h int, c color.RGBA) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPlayMJPEG(t *testing.T) {
	dir := t.TempDir()
	makeTestJPEGFile(t, filepath.Join(dir, "01.jpg"), 160, 120, color.RGBA{R: 220, G: 30, B: 30, A: 255})
	makeTestJPEGFile(t, filepath.Join(dir, "02.jpg"), 160, 120, color.RGBA{R: 30, G: 220, B: 30, A: 255})

	id, err := media.LoadImageDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	src, err := media.NewImageSource(id, 10, 5*time.Second, media.OrderSequential)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)

	srv := newTestServer(t, Config{})
	if err := srv.AddMount(Mount{Path: "/slides/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}

	for _, proto := range []gortsplib.Protocol{gortsplib.ProtocolTCP, gortsplib.ProtocolUDP} {
		t.Run(proto.String(), func(t *testing.T) {
			p, err := play(t, streamURL(srv, "/slides/stream1", ""), proto)
			if err != nil {
				t.Fatalf("play(%s): %v", proto, err)
			}
			var forma *format.MJPEG
			if p.desc.FindFormat(&forma) == nil {
				t.Fatal("no MJPEG format in SDP")
			}
			dec, err := forma.CreateDecoder()
			if err != nil {
				t.Fatal(err)
			}
			var frames [][]byte
			for len(frames) < 2 {
				jpg, err := dec.Decode(p.next(t))
				if err != nil {
					continue
				}
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
				if err != nil {
					t.Fatalf("decoded RTP frame is not valid JPEG: %v", err)
				}
				if cfg.Width != 160 || cfg.Height != 120 {
					t.Errorf("frame dimensions = %dx%d, want 160x120", cfg.Width, cfg.Height)
				}
				frames = append(frames, jpg)
			}
		})
	}
}
