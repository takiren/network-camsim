package camera

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/media"
)

type chanTicker struct {
	ch      chan time.Time
	stopped sync.Once
}

func newChanTicker() *chanTicker          { return &chanTicker{ch: make(chan time.Time)} }
func (c *chanTicker) C() <-chan time.Time { return c.ch }
func (c *chanTicker) Stop()               { c.stopped.Do(func() {}) }
func (c *chanTicker) tick(t *testing.T) {
	t.Helper()
	select {
	case c.ch <- time.Time{}:
	case <-time.After(5 * time.Second):
		t.Fatal("ticker not consumed")
	}
}

func makeSlideDir(t *testing.T, count int) (string, [][]byte) {
	t.Helper()
	dir := t.TempDir()
	raws := make([][]byte, count)
	for i := range count {
		img := image.NewRGBA(image.Rect(0, 0, 160, 120))
		c := color.RGBA{R: uint8((i*67 + 20) % 256), G: uint8((i*131 + 40) % 256), B: uint8((i*197 + 60) % 256), A: 255}
		for y := range 120 {
			for x := range 160 {
				img.SetRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			t.Fatal(err)
		}
		raws[i] = buf.Bytes()
		if err := os.WriteFile(filepath.Join(dir, "slide-"+string(rune('1'+i))+".jpg"), raws[i], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, raws
}

func TestImageDirDynamicSnapshotAndONVIF(t *testing.T) {
	dir, raws := makeSlideDir(t, 3)

	specs, err := LoadSources(map[string]config.Source{
		"slides": {Dir: dir, FPS: 1, Interval: 5 * time.Second, Order: config.OrderSequential},
	})
	if err != nil {
		t.Fatalf("LoadSources() error = %v", err)
	}

	frameT := newChanTicker()
	slideT := newChanTicker()
	ps, err := NewPathStrategy(PathOptions{
		Address:     "127.0.0.1:0",
		HTTPAddress: "127.0.0.1:0",
		Logger:      quiet(),
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, ps,
		WithLogger(quiet()),
		WithSourceOptions(
			media.WithTicker(func(time.Duration) media.Ticker { return frameT }),
			media.WithSlideTicker(func(time.Duration) media.Ticker { return slideT }),
		),
	)
	t.Cleanup(m.Close)

	c := cam("lobby", "slides")
	if _, err := m.Add(c); err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	httpBase := "http://" + ps.HTTPAddr().String()
	// Check ONVIF GetVideoEncoderConfiguration reports JPEG and GetSnapshotUri returns the URL.
	res := soapCall(t, httpBase+"/onvif/lobby/media_service", "", "",
		`<trt:GetVideoEncoderConfiguration><trt:ConfigurationToken>VideoEncoderConfig0</trt:ConfigurationToken></trt:GetVideoEncoderConfiguration>`)
	if res.status != http.StatusOK || !strings.Contains(res.body, "<tt:Encoding>JPEG</tt:Encoding>") {
		t.Fatalf("GetVideoEncoderConfiguration = %d %s", res.status, res.body)
	}

	snapRes := soapCall(t, httpBase+"/onvif/lobby/media_service", "", "",
		`<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`)
	if snapRes.status != http.StatusOK {
		t.Fatalf("GetSnapshotUri status = %d %s", snapRes.status, snapRes.body)
	}
	wantURL := httpBase + "/lobby/snapshot.jpg"
	if !strings.Contains(snapRes.body, "<tt:Uri>"+wantURL+"</tt:Uri>") {
		t.Fatalf("GetSnapshotUri body = %s, want %s", snapRes.body, wantURL)
	}

	getSnap := func() []byte {
		t.Helper()
		resp, err := http.Get(wantURL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET snapshot status = %d", resp.StatusCode)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// First snapshot is slide 1; after slide ticks, it advances to slide 2 and slide 3.
	if got := getSnap(); !bytes.Equal(got, raws[0]) {
		t.Fatalf("initial snapshot does not match slide 1")
	}
	slideT.tick(t)
	frameT.tick(t) // ensure slide tick has been processed
	if got := getSnap(); !bytes.Equal(got, raws[1]) {
		t.Fatalf("second snapshot does not match slide 2")
	}
	slideT.tick(t)
	frameT.tick(t)
	if got := getSnap(); !bytes.Equal(got, raws[2]) {
		t.Fatalf("third snapshot does not match slide 3")
	}
}

func TestRandomImageDirPerCameraSources(t *testing.T) {
	dir, _ := makeSlideDir(t, 10)
	specs, err := LoadSources(map[string]config.Source{
		"slides": {Dir: dir, FPS: 1, Interval: 5 * time.Second, Order: config.OrderRandom},
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := NewPathStrategy(PathOptions{Address: "127.0.0.1:0", Logger: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, ps, WithLogger(quiet()))
	t.Cleanup(m.Close)

	c1, err := m.Add(cam("cam-01", "slides"))
	if err != nil {
		t.Fatal(err)
	}
	c2, err := m.Add(cam("cam-02", "slides"))
	if err != nil {
		t.Fatal(err)
	}
	if c1.Source() == c2.Source() {
		t.Fatal("random image directory source should create an independent Source per camera")
	}
	if c1.Snapshot() == nil || c2.Snapshot() == nil {
		t.Fatal("cameras on image directory source must have non-nil snapshots")
	}
}
