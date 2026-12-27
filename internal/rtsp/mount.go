package rtsp

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/media"
)

// payloadType is the dynamic RTP payload type used for H.264.
const payloadType = 96

// mount is the server-side state of a Mount.
type mount struct {
	Mount
	srv *Server
	// describe is the stream returned to DESCRIBE. No packet is ever written
	// to it; each session gets its own stream at SETUP.
	describe *gortsplib.ServerStream
	// ctx is passed to Intercept; it is canceled when the mount is closed.
	ctx    context.Context
	cancel context.CancelFunc

	// Guarded by srv.mu.
	sessions map[*session]struct{}
	closed   bool
}

func newMount(s *Server, m Mount) (*mount, error) {
	desc, err := newServerStream(s.srv, m.Source)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &mount{
		Mount:    m,
		srv:      s,
		describe: desc,
		ctx:      ctx,
		cancel:   cancel,
		sessions: make(map[*session]struct{}),
	}, nil
}

// newServerStream returns an initialized stream with a single video track
// matching src's codec (H.264 with sprop-parameter-sets/profile-level-id, or
// MJPEG per RFC 2435).
func newServerStream(srv *gortsplib.Server, src *media.Source) (*gortsplib.ServerStream, error) {
	var forma format.Format
	switch src.Codec() {
	case media.CodecMJPEG:
		forma = &format.MJPEG{}
	default:
		st := src.Stream()
		forma = &format.H264{
			PayloadTyp:        payloadType,
			PacketizationMode: 1,
			SPS:               st.SPS(),
			PPS:               st.PPS(),
		}
	}
	ss := &gortsplib.ServerStream{
		Server: srv,
		Desc: &description.Session{
			Medias: []*description.Media{{
				Type:    description.MediaTypeVideo,
				Formats: []format.Format{forma},
			}},
		},
	}
	if err := ss.Initialize(); err != nil {
		return nil, fmt.Errorf("rtsp: initialize stream: %w", err)
	}
	return ss, nil
}

// authenticate returns nil when the request may proceed, otherwise the
// response and error to return from the handler.
func (mt *mount) authenticate(conn *gortsplib.ServerConn, req *base.Request) (*base.Response, error) {
	if act := intercepted(conn); act != nil && act.FailAuth {
		// VerifyCredentials also prepares the nonce of the challenge that
		// gortsplib sends when the request has no credentials. The user
		// must not be empty for that.
		conn.VerifyCredentials(req, "camsim", "")
		return &base.Response{StatusCode: base.StatusUnauthorized}, errAuth
	}
	if !mt.Auth.Enabled || conn.VerifyCredentials(req, mt.Auth.User, mt.Auth.Password) {
		return nil, nil
	}
	return &base.Response{StatusCode: base.StatusUnauthorized}, errAuth
}

// addSession creates the state of a new session set up on the mount.
//
// Each session gets its own ServerStream (for an independent SSRC). As a
// side effect, gortsplib's check that two UDP readers of the same stream do
// not share a client IP and client_port no longer applies across sessions:
// a client that sets up two sessions with the same ports gets both, and
// receives the packets of both on those ports.
func (mt *mount) addSession(ss *gortsplib.ServerSession, conn *gortsplib.ServerConn, transport string) (*session, error) {
	stream, err := newServerStream(mt.srv.srv, mt.Source)
	if err != nil {
		return nil, err
	}
	medi := stream.Desc.Medias[0]
	var encode func(media.AccessUnit) ([]*rtp.Packet, error)
	switch forma := medi.Formats[0].(type) {
	case *format.H264:
		enc, err := forma.CreateEncoder() // random initial sequence number
		if err != nil {
			stream.Close()
			return nil, fmt.Errorf("rtsp: create encoder: %w", err)
		}
		encode = func(au media.AccessUnit) ([]*rtp.Packet, error) {
			return enc.Encode(au.NALUs)
		}
	case *format.MJPEG:
		enc, err := forma.CreateEncoder() // random initial sequence number
		if err != nil {
			stream.Close()
			return nil, fmt.Errorf("rtsp: create encoder: %w", err)
		}
		encode = func(au media.AccessUnit) ([]*rtp.Packet, error) {
			if len(au.JPEG) == 0 {
				return nil, errors.New("empty JPEG frame")
			}
			return enc.Encode(au.JPEG)
		}
	default:
		stream.Close()
		return nil, errors.New("rtsp: unexpected format")
	}
	sess := &session{
		mount:     mt,
		ss:        ss,
		stream:    stream,
		medi:      medi,
		encode:    encode,
		tsOffset:  rand.Uint32(), // RTP timestamp offset (not security sensitive)
		remote:    conn.NetConn().RemoteAddr(),
		transport: transport,
		done:      make(chan struct{}),
	}

	mt.srv.mu.Lock()
	defer mt.srv.mu.Unlock()
	if mt.closed {
		stream.Close()
		return nil, errors.New("rtsp: mount removed")
	}
	mt.sessions[sess] = struct{}{}
	return sess, nil
}

func (mt *mount) removeSession(sess *session) {
	mt.srv.mu.Lock()
	defer mt.srv.mu.Unlock()
	delete(mt.sessions, sess)
}

// close closes every session of the mount and waits for their senders to
// stop. Later SETUPs on the mount fail.
func (mt *mount) close() {
	mt.cancel() // release blocked Intercept calls
	mt.srv.mu.Lock()
	mt.closed = true
	sessions := mt.sessions
	mt.sessions = make(map[*session]struct{})
	mt.srv.mu.Unlock()
	for sess := range sessions {
		sess.close()
	}
	mt.describe.Close()
}
