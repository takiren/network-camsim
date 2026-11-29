package rtsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	mch264 "github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
	"go.uber.org/goleak"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/media"
)

const fixture = "../media/testdata/160x120_15fps_gop15.h264"

const timeout = 10 * time.Second

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// FreeUDPPair returns a host:port on 127.0.0.1 whose port is even and whose
// next port was free a moment ago.
func freeUDPPair(t *testing.T) string {
	t.Helper()
	for range 100 {
		c1, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := c1.LocalAddr().(*net.UDPAddr).Port
		if port%2 != 0 || port >= 65535 {
			c1.Close()
			continue
		}
		c2, err := net.ListenPacket("udp", "127.0.0.1:"+strconv.Itoa(port+1))
		c1.Close()
		if err != nil {
			continue
		}
		c2.Close()
		return "127.0.0.1:" + strconv.Itoa(port)
	}
	t.Fatal("no free UDP port pair")
	return ""
}

// newTestServer starts a server on loopback with TCP and UDP. It retries on
// UDP bind races.
func newTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.Address = "127.0.0.1:0"
	cfg.Logger = quietLogger()
	var lastErr error
	for range 10 {
		if cfg.UDPRTPAddress != "-" {
			cfg.UDPRTPAddress = freeUDPPair(t)
		}
		c := cfg
		if c.UDPRTPAddress == "-" {
			c.UDPRTPAddress = ""
		}
		s, err := NewServer(c)
		if err == nil {
			t.Cleanup(s.Close)
			return s
		}
		lastErr = err
	}
	t.Fatalf("NewServer: %v", lastErr)
	return nil
}

func newTestSource(t *testing.T) *media.Source {
	t.Helper()
	st, err := media.Load(fixture)
	if err != nil {
		t.Fatal(err)
	}
	src, err := media.NewSource(st, 15)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return src
}

func streamURL(s *Server, path, userinfo string) *base.URL {
	if userinfo != "" {
		userinfo += "@"
	}
	u, err := base.ParseURL(fmt.Sprintf("rtsp://%s%s%s", userinfo, s.Addr().String(), path))
	if err != nil {
		panic(err)
	}
	return u
}

// player is a gortsplib client that has received at least one RTP packet.
type player struct {
	c       *gortsplib.Client
	desc    *description.Session
	packets chan *rtp.Packet
}

// play runs DESCRIBE → SETUP → PLAY and returns once PLAY succeeded.
func play(t *testing.T, u *base.URL, proto gortsplib.Protocol) (*player, error) {
	t.Helper()
	c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto}
	if err := c.Start(); err != nil {
		return nil, err
	}
	desc, _, err := c.Describe(u)
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := c.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		c.Close()
		return nil, err
	}
	p := &player{c: c, desc: desc, packets: make(chan *rtp.Packet, 1024)}
	c.OnPacketRTPAny(func(_ *description.Media, _ format.Format, pkt *rtp.Packet) {
		select {
		case p.packets <- pkt:
		default:
		}
	})
	if _, err := c.Play(nil); err != nil {
		c.Close()
		return nil, err
	}
	t.Cleanup(c.Close)
	return p, nil
}

func (p *player) next(t *testing.T) *rtp.Packet {
	t.Helper()
	select {
	case pkt := <-p.packets:
		return pkt
	case <-time.After(timeout):
		t.Fatal("timeout waiting for RTP packet")
		return nil
	}
}

// accessUnits decodes n access units from the player's packets.
func (p *player) accessUnits(t *testing.T, n int) [][][]byte {
	t.Helper()
	var forma *format.H264
	if p.desc.FindFormat(&forma) == nil {
		t.Fatal("no H264 format in SDP")
	}
	dec, err := forma.CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var aus [][][]byte
	for len(aus) < n {
		au, err := dec.Decode(p.next(t))
		if err != nil {
			continue // more packets needed
		}
		aus = append(aus, au)
	}
	return aus
}

func hasNALU(au [][]byte, typ mch264.NALUType) bool {
	for _, n := range au {
		if mch264.NALUType(n[0]&0x1f) == typ {
			return true
		}
	}
	return false
}

func statusCode(err error) base.StatusCode {
	if e, ok := errors.AsType[liberrors.ErrClientBadStatusCode](err); ok {
		return e.Code
	}
	return 0
}

func TestPlay(t *testing.T) {
	for _, proto := range []gortsplib.Protocol{gortsplib.ProtocolTCP, gortsplib.ProtocolUDP} {
		t.Run(proto.String(), func(t *testing.T) {
			src := newTestSource(t)
			s := newTestServer(t, Config{})
			if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
				t.Fatal(err)
			}
			p, err := play(t, streamURL(s, "/cam/stream1", ""), proto)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.c.Transport().Session.Protocol; got != proto {
				t.Fatalf("transport = %v, want %v", got, proto)
			}

			var forma *format.H264
			if p.desc.FindFormat(&forma) == nil {
				t.Fatal("no H264 format in SDP")
			}
			st := src.Stream()
			if !bytes.Equal(forma.SPS, st.SPS()) || !bytes.Equal(forma.PPS, st.PPS()) {
				t.Error("sprop-parameter-sets do not match the stream's SPS/PPS")
			}
			if got, want := forma.FMTP()["profile-level-id"], st.Info().ProfileLevelID(); !equalFold(got, want) {
				t.Errorf("profile-level-id = %q, want %q", got, want)
			}

			aus := p.accessUnits(t, 20)
			if !hasNALU(aus[0], mch264.NALUTypeIDR) || !hasNALU(aus[0], mch264.NALUTypeSPS) {
				t.Error("first access unit is not an IDR with SPS")
			}
			if n := s.Sessions("/cam/stream1"); n != 1 {
				t.Errorf("Sessions = %d, want 1", n)
			}
		})
	}
}

func equalFold(a, b string) bool { return bytes.EqualFold([]byte(a), []byte(b)) }

func TestSessionsAreIndependent(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	p1, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	a, b := p1.next(t), p2.next(t)
	if a.SSRC == b.SSRC {
		t.Errorf("both sessions use SSRC %08x", a.SSRC)
	}
	// Each session has a random RTP timestamp offset.
	if a.Timestamp == b.Timestamp {
		t.Errorf("both sessions use RTP timestamp %d", a.Timestamp)
	}
	if n := s.Sessions("/cam/stream1"); n != 2 {
		t.Errorf("Sessions = %d, want 2", n)
	}
}

func TestAuth(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	auth := config.Auth{Enabled: true, User: "admin", Password: "secret"}
	if err := s.AddMount(Mount{Path: "/locked/stream1", Source: src, Auth: auth}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMount(Mount{Path: "/open/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	other := config.Auth{Enabled: true, User: "admin", Password: "other"}
	if err := s.AddMount(Mount{Path: "/other/stream1", Source: src, Auth: other}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		path     string
		userinfo string
		want     base.StatusCode // 0 = success
	}{
		{"valid credentials", "/locked/stream1", "admin:secret", 0},
		{"no credentials", "/locked/stream1", "", base.StatusUnauthorized},
		{"wrong password", "/locked/stream1", "admin:wrong", base.StatusUnauthorized},
		{"wrong user", "/locked/stream1", "root:secret", base.StatusUnauthorized},
		{"credentials of another camera", "/other/stream1", "admin:secret", base.StatusUnauthorized},
		{"other camera with its own credentials", "/other/stream1", "admin:other", 0},
		{"auth none", "/open/stream1", "", 0},
		{"auth none ignores credentials", "/open/stream1", "x:y", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := play(t, streamURL(s, tt.path, tt.userinfo), gortsplib.ProtocolTCP)
			if tt.want == 0 {
				if err != nil {
					t.Fatalf("play: %v", err)
				}
				p.next(t)
				return
			}
			if got := statusCode(err); got != tt.want {
				t.Fatalf("play error = %v, want status %d", err, tt.want)
			}
		})
	}
}

func TestDigestOnly(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	auth := config.Auth{Enabled: true, User: "admin", Password: "secret"}
	if err := s.AddMount(Mount{Path: "/locked/stream1", Source: src, Auth: auth}); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", s.Addr().String(), timeout)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req := fmt.Sprintf("DESCRIBE rtsp://%s/locked/stream1 RTSP/1.0\r\nCSeq: 1\r\n\r\n", s.Addr())
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	res := string(buf[:n])
	if !bytes.Contains(buf[:n], []byte("401")) || !bytes.Contains(buf[:n], []byte("Digest")) {
		t.Fatalf("response is not a Digest challenge:\n%s", res)
	}
	if bytes.Contains(buf[:n], []byte("Basic")) {
		t.Errorf("Basic authentication is offered:\n%s", res)
	}
}

func TestNotFound(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/other/stream1", "/cam/stream2", "/cam"} {
		_, err := play(t, streamURL(s, path, ""), gortsplib.ProtocolTCP)
		if got := statusCode(err); got != base.StatusNotFound {
			t.Errorf("%s: error = %v, want 404", path, err)
		}
	}
}

func TestAddMountErrors(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); !errors.Is(err, ErrMountExists) {
		t.Errorf("duplicate AddMount error = %v, want ErrMountExists", err)
	}
	if err := s.AddMount(Mount{Path: "cam", Source: src}); err == nil {
		t.Error("AddMount without leading slash succeeded")
	}
	if err := s.AddMount(Mount{Path: "/x"}); err == nil {
		t.Error("AddMount without source succeeded")
	}
	s.Close()
	if err := s.AddMount(Mount{Path: "/y", Source: src}); !errors.Is(err, ErrServerClosed) {
		t.Errorf("AddMount after Close error = %v, want ErrServerClosed", err)
	}
}

func TestRemoveMountClosesSessions(t *testing.T) {
	for _, proto := range []gortsplib.Protocol{gortsplib.ProtocolTCP, gortsplib.ProtocolUDP} {
		t.Run(proto.String(), func(t *testing.T) {
			src := newTestSource(t)
			s := newTestServer(t, Config{})
			for _, p := range []string{"/a/stream1", "/b/stream1"} {
				if err := s.AddMount(Mount{Path: p, Source: src}); err != nil {
					t.Fatal(err)
				}
			}
			pa, err := play(t, streamURL(s, "/a/stream1", ""), proto)
			if err != nil {
				t.Fatal(err)
			}
			pb, err := play(t, streamURL(s, "/b/stream1", ""), proto)
			if err != nil {
				t.Fatal(err)
			}
			pa.next(t)
			pb.next(t)

			if !s.RemoveMount("/a/stream1") {
				t.Fatal("RemoveMount = false")
			}
			waitErr := make(chan error, 1)
			go func() { waitErr <- pa.c.Wait() }()
			select {
			case err := <-waitErr:
				t.Logf("client ended: %v", err)
			case <-time.After(timeout):
				t.Fatal("session of the removed mount was not closed")
			}
			if n := s.Sessions("/a/stream1"); n != 0 {
				t.Errorf("Sessions = %d after removal", n)
			}
			if s.RemoveMount("/a/stream1") {
				t.Error("second RemoveMount = true")
			}

			// The other mount keeps streaming.
			drain(pb.packets)
			pb.next(t)

			// The path is gone.
			_, err = play(t, streamURL(s, "/a/stream1", ""), gortsplib.ProtocolTCP)
			if got := statusCode(err); got != base.StatusNotFound {
				t.Errorf("DESCRIBE after removal: %v, want 404", err)
			}
		})
	}
}

func drain(ch chan *rtp.Packet) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestDisableTCP(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{DisableTCP: true})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	_, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if got := statusCode(err); got != base.StatusUnsupportedTransport {
		t.Errorf("TCP SETUP error = %v, want 461", err)
	}
	p, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolUDP)
	if err != nil {
		t.Fatal(err)
	}
	p.next(t)
}

func TestNoTransport(t *testing.T) {
	if _, err := NewServer(Config{Address: "127.0.0.1:0", DisableTCP: true}); err == nil {
		t.Fatal("NewServer without transports succeeded")
	}
}

// countingHook counts access units and drops every packet after the first
// limit packets.
type countingHook struct {
	mu    sync.Mutex
	aus   int
	limit int
	sent  int
}

func (h *countingHook) AccessUnit(context.Context, *media.AccessUnit) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.aus++
	return true
}

func (h *countingHook) Packets(_ context.Context, pkts []*rtp.Packet) []*rtp.Packet {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sent >= h.limit {
		return nil
	}
	h.sent += len(pkts)
	return pkts
}

func (h *countingHook) counts() (aus, sent int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.aus, h.sent
}

func TestSessionHook(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	hook := &countingHook{limit: 1}
	var (
		infoMu sync.Mutex
		info   SessionInfo
	)
	err := s.AddMount(Mount{
		Path:   "/cam/stream1",
		Label:  "cam",
		Source: src,
		NewSessionHook: func(i SessionInfo) SessionHook {
			infoMu.Lock()
			info = i
			infoMu.Unlock()
			return hook
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	p.next(t)
	deadline := time.Now().Add(timeout)
	for {
		aus, _ := hook.counts()
		if aus >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hook did not see access units")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Only the packets of the first access unit passed the hook.
	time.Sleep(300 * time.Millisecond)
	_, sent := hook.counts()
	if got := len(p.packets) + 1; got != sent {
		t.Errorf("client received %d packets, hook let %d through", got, sent)
	}
	infoMu.Lock()
	defer infoMu.Unlock()
	if info.Label != "cam" || info.Path != "/cam/stream1" || info.Transport != "TCP" || info.RemoteAddr == nil {
		t.Errorf("SessionInfo = %+v", info)
	}
}

func TestTrailingSlash(t *testing.T) {
	for _, proto := range []gortsplib.Protocol{gortsplib.ProtocolTCP, gortsplib.ProtocolUDP} {
		t.Run(proto.String(), func(t *testing.T) {
			src := newTestSource(t)
			s := newTestServer(t, Config{})
			if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
				t.Fatal(err)
			}
			p, err := play(t, streamURL(s, "/cam/stream1/", ""), proto)
			if err != nil {
				t.Fatal(err)
			}
			p.next(t)
			if n := s.Sessions("/cam/stream1"); n != 1 {
				t.Errorf("Sessions = %d, want 1", n)
			}
		})
	}
}

// blockingHook lets the first access unit through and then blocks in
// Packets until its context is canceled, like a long delay fault.
type blockingHook struct {
	mu       sync.Mutex
	calls    int
	canceled chan struct{}
}

func (h *blockingHook) AccessUnit(context.Context, *media.AccessUnit) bool { return true }

func (h *blockingHook) Packets(ctx context.Context, pkts []*rtp.Packet) []*rtp.Packet {
	h.mu.Lock()
	h.calls++
	first := h.calls == 1
	h.mu.Unlock()
	if first {
		return pkts
	}
	<-ctx.Done()
	select {
	case h.canceled <- struct{}{}:
	default:
	}
	return pkts
}

func TestPauseInterruptsBlockingHook(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	hook := &blockingHook{canceled: make(chan struct{}, 1)}
	err := s.AddMount(Mount{
		Path:           "/cam/stream1",
		Source:         src,
		NewSessionHook: func(SessionInfo) SessionHook { return hook },
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	p.next(t)
	// Wait until the hook is blocking on the second access unit.
	deadline := time.Now().Add(timeout)
	for {
		hook.mu.Lock()
		calls := hook.calls
		hook.mu.Unlock()
		if calls >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hook not called twice")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	if _, err := p.c.Pause(); err != nil {
		t.Fatalf("PAUSE: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("PAUSE took %v", d)
	}
	select {
	case <-hook.canceled:
	case <-time.After(timeout):
		t.Fatal("hook context not canceled on PAUSE")
	}
}

func TestWriteErrorLogIsRateLimited(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	sess := &session{mount: &mount{Mount: Mount{Label: "cam"}, srv: &Server{log: log}}}
	for range 100 {
		sess.logWriteError(errors.New("queue full"))
	}
	if n := bytes.Count(buf.Bytes(), []byte("write error")); n != 1 {
		t.Fatalf("%d log lines, want 1:\n%s", n, buf.String())
	}
	sess.errMu.Lock()
	sess.errLogged = sess.errLogged.Add(-writeErrorLogInterval)
	sess.errMu.Unlock()
	sess.logWriteError(errors.New("queue full"))
	if n := bytes.Count(buf.Bytes(), []byte("write error")); n != 2 {
		t.Fatalf("%d log lines, want 2:\n%s", n, buf.String())
	}
	if !bytes.Contains(buf.Bytes(), []byte("suppressed=99")) {
		t.Errorf("suppressed count missing:\n%s", buf.String())
	}
}

func TestPauseAndResume(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	p, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	first := p.next(t)
	if _, err := p.c.Pause(); err != nil {
		t.Fatalf("PAUSE: %v", err)
	}
	// Collect what was still in flight, then make sure nothing more comes.
	time.Sleep(300 * time.Millisecond)
	last := first
	for len(p.packets) > 0 {
		last = <-p.packets
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(p.packets); n != 0 {
		t.Fatalf("%d packets received while paused", n)
	}

	if _, err := p.c.Play(nil); err != nil {
		t.Fatalf("second PLAY: %v", err)
	}
	next := p.next(t)
	if next.SSRC != first.SSRC {
		t.Errorf("SSRC changed across PAUSE: %08x -> %08x", first.SSRC, next.SSRC)
	}
	// The sequence continues (the packetizer is kept; packets queued at
	// PAUSE may have been discarded, hence a small gap is allowed).
	if d := next.SequenceNumber - last.SequenceNumber; d == 0 || d > 1000 {
		t.Errorf("sequence number jumped from %d to %d", last.SequenceNumber, next.SequenceNumber)
	}
	// Delivery restarts at an IDR.
	var forma *format.H264
	p.desc.FindFormat(&forma)
	dec, err := forma.CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	pkt := next
	for {
		au, err := dec.Decode(pkt)
		if err == nil {
			if !hasNALU(au, mch264.NALUTypeIDR) {
				t.Error("first access unit after PLAY is not an IDR")
			}
			break
		}
		pkt = p.next(t)
	}
}

func TestSetupWithoutPlay(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src}); err != nil {
		t.Fatal(err)
	}
	u := streamURL(s, "/cam/stream1", "")
	proto := gortsplib.ProtocolTCP
	c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		t.Fatal(err)
	}
	if n := s.Sessions("/cam/stream1"); n != 1 {
		t.Fatalf("Sessions = %d, want 1", n)
	}

	s.RemoveMount("/cam/stream1")
	if n := s.Sessions("/cam/stream1"); n != 0 {
		t.Errorf("Sessions = %d after removal", n)
	}
	if _, err := c.Play(nil); err == nil {
		t.Error("PLAY succeeded after the mount was removed")
	}
}
