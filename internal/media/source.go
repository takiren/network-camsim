package media

import (
	"errors"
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

// Source plays a [Stream] in an endless loop at a fixed frame rate and fans
// each access unit out to all subscriptions. One Source can serve any number
// of cameras; it never blocks on a slow subscriber.
//
// On every clock tick the Source emits the next access unit with
// PTS = n * 90000 / fps, where n counts frames since the Source started, so
// timestamps stay continuous when the stream loops.
type Source struct {
	stream    *Stream
	fps       int
	newTicker func(time.Duration) Ticker
	bufSize   int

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

// Stream returns the stream the source plays.
func (s *Source) Stream() *Stream { return s.stream }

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
