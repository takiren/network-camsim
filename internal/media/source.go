package media

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultSubscriberBuffer is the default capacity, in access units, of each
// subscription's channel.
const DefaultSubscriberBuffer = 30

// ErrClosed is returned by [Source.Subscribe] after [Source.Close].
var ErrClosed = errors.New("media: source closed")

// Ticker delivers ticks on a channel. *time.Ticker satisfies it through
// [NewTimeTicker]; tests can supply a fake to drive a [Source] without
// sleeping.
type Ticker interface {
	// C returns the channel on which ticks are delivered.
	C() <-chan time.Time
	// Stop turns off the ticker.
	Stop()
}

type timeTicker struct{ t *time.Ticker }

func (t timeTicker) C() <-chan time.Time { return t.t.C }
func (t timeTicker) Stop()               { t.t.Stop() }

// NewTimeTicker returns a [Ticker] backed by [time.NewTicker]. It is the
// default for [Source].
func NewTimeTicker(d time.Duration) Ticker { return timeTicker{time.NewTicker(d)} }

// Option configures a [Source].
type Option func(*Source)

// WithTicker replaces the function used to create the source clock. It is
// called once with the frame interval.
func WithTicker(newTicker func(time.Duration) Ticker) Option {
	return func(s *Source) { s.newTicker = newTicker }
}

// WithSubscriberBuffer sets the channel capacity of each subscription. Values
// below 1 are treated as 1.
func WithSubscriberBuffer(n int) Option {
	return func(s *Source) { s.bufSize = max(n, 1) }
}

// WithSlideTicker replaces the function used to create the slide-switching
// clock of an image directory [Source]. It is called once with the slide
// interval.
func WithSlideTicker(newTicker func(time.Duration) Ticker) Option {
	return func(s *Source) { s.newSlideTicker = newTicker }
}

// WithRandSeed fixes the random seed of a random-order image directory
// [Source], making its image sequence deterministic for tests.
func WithRandSeed(seed uint64) Option {
	return func(s *Source) {
		s.randSeed = seed
		s.hasSeed = true
	}
}

// Source plays a [Stream] (H.264) or an [ImageDir] (MJPEG) in an endless loop
// at a fixed frame rate and fans each access unit out to all subscriptions. One
// Source can serve any number of cameras; it never blocks on a slow subscriber.
//
// On every clock tick the Source emits the next access unit with
// PTS = n * 90000 / fps, where n counts frames since the Source started, so
// timestamps stay continuous when the stream loops.
type Source struct {
	stream         *Stream
	imgDir         *ImageDir
	fps            int
	interval       time.Duration
	order          string
	newTicker      func(time.Duration) Ticker
	newSlideTicker func(time.Duration) Ticker
	bufSize        int
	randSeed       uint64
	hasSeed        bool

	cur atomic.Pointer[imageFrame]

	mu     sync.Mutex
	subs   map[*Subscription]struct{}
	closed bool

	done chan struct{}
	wg   sync.WaitGroup
}

// NewSource starts playing stream at fps frames per second. fps must be
// positive. Call [Source.Close] to stop it.
func NewSource(stream *Stream, fps int, opts ...Option) (*Source, error) {
	if stream == nil {
		return nil, errors.New("media: nil stream")
	}
	if fps <= 0 {
		return nil, errors.New("media: fps must be positive")
	}
	s := &Source{
		stream:    stream,
		fps:       fps,
		newTicker: NewTimeTicker,
		bufSize:   DefaultSubscriberBuffer,
		subs:      make(map[*Subscription]struct{}),
		done:      make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}
	t := s.newTicker(time.Second / time.Duration(fps))
	s.wg.Add(1)
	go s.run(t)
	return s, nil
}

// NewImageSource starts playing JPEG images from dir, switching slides every
// interval and emitting MJPEG frames at fps. order must be [OrderRandom] or
// [OrderSequential]. Call [Source.Close] to stop it.
func NewImageSource(dir *ImageDir, fps int, interval time.Duration, order string, opts ...Option) (*Source, error) {
	if dir == nil {
		return nil, errors.New("media: nil image directory")
	}
	if fps <= 0 {
		return nil, errors.New("media: fps must be positive")
	}
	if interval <= 0 {
		return nil, errors.New("media: interval must be positive")
	}
	if order != OrderRandom && order != OrderSequential {
		return nil, fmt.Errorf("media: invalid order %q", order)
	}
	s := &Source{
		imgDir:         dir,
		fps:            fps,
		interval:       interval,
		order:          order,
		newTicker:      NewTimeTicker,
		newSlideTicker: NewTimeTicker,
		bufSize:        DefaultSubscriberBuffer,
		subs:           make(map[*Subscription]struct{}),
		done:           make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}
	seed := s.randSeed
	if !s.hasSeed {
		seed = rand.Uint64()
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	deck := newImageDeck(len(dir.files), order == OrderRandom, rng)

	initial, err := s.loadNextFrame(deck)
	if err != nil {
		return nil, fmt.Errorf("media: load initial image: %w", err)
	}
	s.cur.Store(initial)

	frameT := s.newTicker(time.Second / time.Duration(fps))
	slideT := s.newSlideTicker(interval)
	s.wg.Add(1)
	go s.runImage(frameT, slideT, deck)
	return s, nil
}

// Stream returns the H.264 stream the source plays, or nil for image directory
// sources.
func (s *Source) Stream() *Stream { return s.stream }

// Codec returns the video codec produced by the source.
func (s *Source) Codec() Codec {
	if s.imgDir != nil {
		return CodecMJPEG
	}
	return CodecH264
}

// Info returns a description of the video produced by the source.
func (s *Source) Info() Info {
	if s.imgDir != nil {
		return s.imgDir.Info()
	}
	return s.stream.Info()
}

// Snapshot returns the currently active JPEG image for image directory sources,
// or nil for H.264 stream sources. The returned slice must not be modified.
func (s *Source) Snapshot() []byte {
	if f := s.cur.Load(); f != nil {
		return f.raw
	}
	return nil
}

// FPS returns the frame rate of the source.
func (s *Source) FPS() int { return s.fps }

// Subscribe registers a new subscriber. Delivery starts at the next IDR
// access unit. The subscription's channel is closed when the subscription or
// the source is closed.
func (s *Source) Subscribe() (*Subscription, error) {
	sub := &Subscription{src: s, ch: make(chan AccessUnit, s.bufSize)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	s.subs[sub] = struct{}{}
	return sub, nil
}

// Close stops the clock, waits for the playback goroutine to exit and closes
// all subscriptions. It is safe to call more than once.
func (s *Source) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	s.mu.Unlock()

	s.wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		delete(s.subs, sub)
		close(sub.ch)
	}
}

func (s *Source) run(t Ticker) {
	defer s.wg.Done()
	defer t.Stop()

	aus := s.stream.aus
	var n int64
	for {
		select {
		case <-s.done:
			return
		case <-t.C():
		}
		src := aus[n%int64(len(aus))]
		au := AccessUnit{
			NALUs:   src.nalus,
			PTS:     n * ClockRate / int64(s.fps),
			IDR:     src.idr,
			Emitted: time.Now(),
		}
		n++
		s.fanOut(au)
	}
}

func (s *Source) runImage(frameT, slideT Ticker, deck *imageDeck) {
	defer s.wg.Done()
	defer frameT.Stop()
	defer slideT.Stop()

	var n int64
	for {
		select {
		case <-s.done:
			return
		case <-slideT.C():
			if f, err := s.loadNextFrame(deck); err == nil {
				s.cur.Store(f)
			}
		case <-frameT.C():
			pts := n * ClockRate / int64(s.fps)
			n++
			if !s.hasSubscribers() {
				continue
			}
			f := s.cur.Load()
			if f == nil {
				continue
			}
			jpg, err := f.rtpJPEG()
			if err != nil {
				continue
			}
			s.fanOut(AccessUnit{
				JPEG:    jpg,
				PTS:     pts,
				IDR:     true,
				Emitted: time.Now(),
			})
		}
	}
}

func (s *Source) loadNextFrame(deck *imageDeck) (*imageFrame, error) {
	var lastErr error
	for range len(s.imgDir.files) {
		path := s.imgDir.files[deck.next()]
		raw, err := readJPEGFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		return &imageFrame{raw: raw}, nil
	}
	return nil, lastErr
}

func (s *Source) hasSubscribers() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs) > 0
}

func (s *Source) fanOut(au AccessUnit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if !sub.started {
			if !au.IDR {
				continue
			}
			sub.started = true
		}
		select {
		case sub.ch <- au:
		default:
			// The subscriber is too slow. Drop this access unit for it
			// only, and resume at the next IDR so its decoder does not
			// see a broken reference chain.
			sub.dropped.Add(1)
			sub.started = false
		}
	}
}

// Subscription receives access units from a [Source].
type Subscription struct {
	src *Source
	ch  chan AccessUnit

	started bool // guarded by src.mu
	dropped atomic.Uint64
}

// C returns the channel that delivers access units. The first one is always
// an IDR. The channel is closed when the subscription or source is closed.
//
// If the receiver falls behind and the channel is full, the access unit is
// dropped for this subscription and delivery resumes at the next IDR.
func (sub *Subscription) C() <-chan AccessUnit { return sub.ch }

// Dropped returns the number of access units dropped because the channel was
// full.
func (sub *Subscription) Dropped() uint64 { return sub.dropped.Load() }

// Close unsubscribes and closes the channel. It is safe to call more than
// once and after the source has been closed.
func (sub *Subscription) Close() {
	s := sub.src
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.subs[sub]; ok {
		delete(s.subs, sub)
		close(sub.ch)
	}
}
