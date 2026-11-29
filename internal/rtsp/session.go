package rtsp

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"

	"github.com/takiren/network-camsim/internal/media"
)

// session is the state of one RTSP session set up on a mount. It owns a
// dedicated ServerStream (own SSRC) and RTP encoder (own sequence number),
// plus a random RTP timestamp offset, so sessions are independent of each
// other even when they share a source.
type session struct {
	mount     *mount
	ss        *gortsplib.ServerSession
	stream    *gortsplib.ServerStream
	medi      *description.Media
	enc       *rtph264.Encoder // used by the sender goroutine only
	tsOffset  uint32
	remote    net.Addr
	transport string
	done      chan struct{} // closed when the session is closed
	closeOnce sync.Once

	// Write error log rate limiting (see logWriteError).
	errMu      sync.Mutex
	errLogged  time.Time
	errDropped int

	mu     sync.Mutex
	closed bool
	hook   SessionHook        // created at the first PLAY
	cancel context.CancelFunc // non-nil while a sender runs; stops it
	exited chan struct{}      // closed when that sender exits
}

// play starts the sender goroutine unless it is already running.
func (s *session) play() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("rtsp: session closed")
	}
	if s.cancel != nil {
		return nil
	}
	sub, err := s.mount.Source.Subscribe()
	if err != nil {
		return err
	}
	if s.hook == nil && s.mount.NewSessionHook != nil {
		s.hook = s.mount.NewSessionHook(SessionInfo{
			Path:       s.mount.Path,
			Label:      s.mount.Label,
			RemoteAddr: s.remote,
			Transport:  s.transport,
			Done:       s.done,
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.exited = make(chan struct{})
	go s.send(ctx, sub, s.hook, s.exited)
	return nil
}

// pause stops the sender goroutine (canceling the context its hook calls
// receive) and waits for it to exit.
func (s *session) pause() {
	s.mu.Lock()
	cancel, exited := s.cancel, s.exited
	s.cancel, s.exited = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-exited
	}
}

// close stops the sender, closes the session's stream (which closes the
// gortsplib session) and waits for the sender to exit. It is idempotent.
func (s *session) close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.done)
		s.pause()
		s.stream.Close()
		s.ss.Close()
	})
}

// send packetizes the access units of sub and writes them to the session's
// stream until ctx is canceled or the source goes away.
func (s *session) send(ctx context.Context, sub *media.Subscription, hook SessionHook, exited chan<- struct{}) {
	defer close(exited)
	defer sub.Close()

	var (
		started  bool
		firstPTS int64
		startNTP time.Time
	)
	for {
		var au media.AccessUnit
		select {
		case <-ctx.Done():
			return
		case a, ok := <-sub.C():
			if !ok {
				// The source was closed under us; end the session.
				s.ss.Close()
				return
			}
			au = a
		}
		// The RTCP sender report clock follows the source, so a hook that
		// shifts au.PTS (e.g. a timestamp jump fault) makes only the RTP
		// timestamps discontinuous, as on a real camera.
		srcPTS := au.PTS
		if hook != nil {
			keep := hook.AccessUnit(ctx, &au)
			if ctx.Err() != nil {
				return // paused or closed while the hook was running
			}
			if !keep {
				continue
			}
		}
		pkts, err := s.enc.Encode(au.NALUs)
		if err != nil {
			s.mount.srv.log.Warn("rtsp: packetize", "mount", s.mount.Label, "error", err)
			continue
		}
		if !started {
			started, firstPTS, startNTP = true, srcPTS, time.Now()
		}
		// uint32 conversion wraps modulo 2^32 as RTP timestamps do.
		ts := s.tsOffset + uint32(au.PTS)
		for _, p := range pkts {
			p.Timestamp = ts
		}
		ntp := startNTP.Add(ptsToDuration(srcPTS - firstPTS))
		if hook != nil {
			pkts = hook.Packets(ctx, pkts)
			if ctx.Err() != nil {
				return // paused or closed while the hook was running
			}
		}
		for _, p := range pkts {
			err := s.stream.WritePacketRTPWithNTP(s.medi, p, ntp)
			if _, ok := errors.AsType[liberrors.ErrServerStreamClosed](err); ok {
				return
			}
		}
	}
}

// writeErrorLogInterval is the minimum interval between two write error
// logs of one session.
const writeErrorLogInterval = 10 * time.Second

// logWriteError logs a write error unless one was logged for this session
// less than writeErrorLogInterval ago; suppressed errors are counted and
// reported with the next log line.
func (s *session) logWriteError(err error) {
	s.errMu.Lock()
	now := time.Now()
	if !s.errLogged.IsZero() && now.Sub(s.errLogged) < writeErrorLogInterval {
		s.errDropped++
		s.errMu.Unlock()
		return
	}
	dropped := s.errDropped
	s.errLogged, s.errDropped = now, 0
	s.errMu.Unlock()
	s.mount.srv.log.Warn("rtsp: write error", "mount", s.mount.Label, "remote", s.remote,
		"error", err, "suppressed", dropped)
}

// ptsToDuration converts 90 kHz ticks to a duration without overflowing for
// long-running streams.
func ptsToDuration(pts int64) time.Duration {
	sec := pts / media.ClockRate
	rem := pts % media.ClockRate
	return time.Duration(sec)*time.Second + time.Duration(rem)*time.Second/media.ClockRate
}
