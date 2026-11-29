package media

import (
	"errors"
	"testing"
	"time"
)

// fakeTicker is a Ticker driven by the test. Its channel is unbuffered, so a
// completed tick() means the source has received the tick, and the next
// tick() returns only after the previous access unit has been fanned out.
type fakeTicker struct {
	ch       chan time.Time
	interval time.Duration
	stopped  chan struct{}
}

func (f *fakeTicker) C() <-chan time.Time { return f.ch }
func (f *fakeTicker) Stop()               { close(f.stopped) }

const testTimeout = 5 * time.Second

func (f *fakeTicker) tick(t *testing.T) {
	t.Helper()
	select {
	case f.ch <- time.Time{}:
	case <-time.After(testTimeout):
		t.Fatal("source did not accept tick")
	}
}

func newTestSource(t *testing.T, fps int, opts ...Option) (*Source, *fakeTicker) {
	t.Helper()
	ft := &fakeTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
	opts = append(opts, WithTicker(func(d time.Duration) Ticker {
		ft.interval = d
		return ft
	}))
	src, err := NewSource(loadFixture(t), fps, opts...)
	if err != nil {
		t.Fatalf("NewSource() error = %v", err)
	}
	t.Cleanup(src.Close)
	return src, ft
}

func recv(t *testing.T, sub *Subscription) AccessUnit {
	t.Helper()
	select {
	case au, ok := <-sub.C():
		if !ok {
			t.Fatal("subscription channel closed")
		}
		return au
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for access unit")
	}
	return AccessUnit{}
}

func subscribe(t *testing.T, src *Source) *Subscription {
	t.Helper()
	sub, err := src.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	return sub
}

func TestNewSourceErrors(t *testing.T) {
	s := loadFixture(t)
	if _, err := NewSource(nil, 15); err == nil {
		t.Error("NewSource(nil) succeeded")
	}
	if _, err := NewSource(s, 0); err == nil {
		t.Error("NewSource(fps=0) succeeded")
	}
}

func TestSourceTickerInterval(t *testing.T) {
	src, ft := newTestSource(t, 15)
	if ft.interval != time.Second/15 {
		t.Errorf("ticker interval = %v, want %v", ft.interval, time.Second/15)
	}
	if src.FPS() != 15 || src.Stream() == nil {
		t.Error("FPS()/Stream() mismatch")
	}
}

func TestSourceLoopTimestamps(t *testing.T) {
	const fps = 15
	src, ft := newTestSource(t, fps, WithSubscriberBuffer(4))
	sub := subscribe(t, src)
	aus := src.Stream().aus
	n := len(aus)

	for i := range 3 * n {
		ft.tick(t)
		au := recv(t, sub)
		if want := int64(i) * ClockRate / fps; au.PTS != want {
			t.Fatalf("frame %d: PTS = %d, want %d", i, au.PTS, want)
		}
		srcAU := aus[i%n]
		if au.IDR != srcAU.idr {
			t.Fatalf("frame %d: IDR = %v, want %v", i, au.IDR, srcAU.idr)
		}
		if len(au.NALUs) != len(srcAU.nalus) || &au.NALUs[0] != &srcAU.nalus[0] {
			t.Fatalf("frame %d: NALUs do not match stream au[%d]", i, i%n)
		}
	}
	if sub.Dropped() != 0 {
		t.Errorf("Dropped() = %d, want 0", sub.Dropped())
	}
}

func TestSourcePTSNonIntegerInterval(t *testing.T) {
	// 90000/7 is not an integer; PTS must still follow n*90000/fps without
	// accumulating rounding error.
	const fps = 7
	src, ft := newTestSource(t, fps)
	sub := subscribe(t, src)
	for i := range 50 {
		ft.tick(t)
		if au := recv(t, sub); au.PTS != int64(i)*ClockRate/fps {
			t.Fatalf("frame %d: PTS = %d", i, au.PTS)
		}
	}
}

func TestSubscriberStartsAtIDR(t *testing.T) {
	const fps = 15
	src, ft := newTestSource(t, fps)
	for range 3 {
		ft.tick(t) // frames 0..2
	}
	sub := subscribe(t, src)
	for range 12 {
		ft.tick(t) // frames 3..14 (P frames)
	}
	ft.tick(t) // frame 15 (IDR)

	au := recv(t, sub)
	if !au.IDR {
		t.Error("first access unit is not IDR")
	}
	if want := int64(15) * ClockRate / fps; au.PTS != want {
		t.Errorf("first PTS = %d, want %d (frame 15)", au.PTS, want)
	}
	select {
	case au := <-sub.C():
		t.Errorf("unexpected extra access unit PTS=%d", au.PTS)
	default:
	}
}

func TestSlowSubscriber(t *testing.T) {
	const fps = 15
	src, ft := newTestSource(t, fps, WithSubscriberBuffer(2))
	slow := subscribe(t, src)
	fast := subscribe(t, src)

	// 30 frames: the slow subscriber takes frames 0 and 1, then drops
	// frame 2 and, after waiting for the next IDR, drops frame 15 too.
	for i := range 30 {
		ft.tick(t)
		if au := recv(t, fast); au.PTS != int64(i)*ClockRate/fps {
			t.Fatalf("fast subscriber frame %d: PTS = %d", i, au.PTS)
		}
	}
	for i := range 2 {
		if au := recv(t, slow); au.PTS != int64(i)*ClockRate/fps {
			t.Fatalf("slow subscriber frame %d: PTS = %d", i, au.PTS)
		}
	}

	// After draining, the slow subscriber resumes at the next IDR, which
	// is the first frame of the second loop.
	ft.tick(t) // frame 30
	au := recv(t, slow)
	if !au.IDR || au.PTS != 30*ClockRate/fps {
		t.Errorf("slow subscriber resumed with IDR=%v PTS=%d, want IDR at frame 30", au.IDR, au.PTS)
	}
	if got := slow.Dropped(); got != 2 {
		t.Errorf("slow Dropped() = %d, want 2", got)
	}
	if got := fast.Dropped(); got != 0 {
		t.Errorf("fast Dropped() = %d, want 0", got)
	}
	if au := recv(t, fast); au.PTS != 30*ClockRate/fps {
		t.Errorf("fast subscriber frame 30: PTS = %d", au.PTS)
	}
}

func TestSubscriptionClose(t *testing.T) {
	src, ft := newTestSource(t, 15)
	a := subscribe(t, src)
	b := subscribe(t, src)

	a.Close()
	a.Close() // idempotent
	if _, ok := <-a.C(); ok {
		t.Error("closed subscription delivered a value")
	}

	ft.tick(t)
	if au := recv(t, b); !au.IDR {
		t.Error("remaining subscriber did not get frame 0")
	}
}

func TestSourceClose(t *testing.T) {
	src, ft := newTestSource(t, 15)
	sub := subscribe(t, src)
	ft.tick(t)

	src.Close()
	src.Close() // idempotent

	select {
	case <-ft.stopped:
	default:
		t.Error("ticker not stopped")
	}
	// The buffered frame is still delivered, then the channel is closed.
	if au, ok := <-sub.C(); !ok || !au.IDR {
		t.Error("buffered access unit lost on Close")
	}
	if _, ok := <-sub.C(); ok {
		t.Error("channel not closed after Close")
	}
	sub.Close() // safe after source close

	if _, err := src.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Errorf("Subscribe() after Close error = %v, want ErrClosed", err)
	}
}

func TestSourceRealTicker(t *testing.T) {
	// Smoke test with the default clock at a high frame rate.
	src, err := NewSource(loadFixture(t), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	sub := subscribe(t, src)
	if au := recv(t, sub); !au.IDR {
		t.Error("first access unit is not IDR")
	}
}
