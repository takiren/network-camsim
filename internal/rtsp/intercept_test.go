package rtsp

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"

	"github.com/takiren/network-camsim/internal/config"
)

// rawRequest sends one RTSP request on a new TCP connection and returns the
// status line of the response, or the read error (io.EOF when the server
// closed the connection without answering).
func rawRequest(t *testing.T, s *Server, method, target string) (string, error) {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.Addr().String(), timeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := fmt.Fprintf(c, "%s %s RTSP/1.0\r\nCSeq: 1\r\n\r\n", method, target); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line), err
}

// interceptRecorder records the methods its Intercepts are called with.
type interceptRecorder struct {
	mu      sync.Mutex
	methods []string
}

// intercept returns an Intercept answering with act for the methods listed
// (all methods when none are).
func (r *interceptRecorder) intercept(act RequestAction, only ...string) Intercept {
	return func(_ context.Context, method string) RequestAction {
		r.mu.Lock()
		r.methods = append(r.methods, method)
		r.mu.Unlock()
		if len(only) == 0 {
			return act
		}
		for _, m := range only {
			if m == method {
				return act
			}
		}
		return RequestAction{}
	}
}

func (r *interceptRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.methods...)
}

func TestInterceptStatus(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	var rec interceptRecorder
	for _, m := range []Mount{
		{Path: "/describe/stream1", Intercept: rec.intercept(RequestAction{Status: 503}, "DESCRIBE")},
		{Path: "/setup/stream1", Intercept: rec.intercept(RequestAction{Status: 454}, "SETUP")},
		{Path: "/play/stream1", Intercept: rec.intercept(RequestAction{Status: 500}, "PLAY")},
		{Path: "/options/stream1", Intercept: rec.intercept(RequestAction{Status: 551}, "OPTIONS")},
		{Path: "/ok/stream1"},
	} {
		m.Source = src
		if err := s.AddMount(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		path string
		want base.StatusCode
	}{
		{"/describe/stream1", 503},
		{"/setup/stream1", 454},
		{"/play/stream1", 500},
	} {
		_, err := play(t, streamURL(s, tc.path, ""), gortsplib.ProtocolTCP)
		if got := statusCode(err); got != tc.want {
			t.Errorf("%s: play error = %v, want status %d", tc.path, err, tc.want)
		}
		if tc.path == "/play/stream1" {
			if n := s.Sessions(tc.path); n != 1 {
				t.Errorf("%s: sessions = %d, want 1 (SETUP succeeded)", tc.path, n)
			}
		} else if n := s.Sessions(tc.path); n != 0 {
			t.Errorf("%s: sessions = %d, want 0", tc.path, n)
		}
	}

	// OPTIONS is answered by gortsplib; only the response is replaced.
	line, err := rawRequest(t, s, "OPTIONS", "rtsp://"+s.Addr().String()+"/options/stream1")
	if err != nil || !strings.HasPrefix(line, "RTSP/1.0 551") {
		t.Errorf("OPTIONS = %q, %v; want 551", line, err)
	}
	line, err = rawRequest(t, s, "OPTIONS", "rtsp://"+s.Addr().String()+"/ok/stream1")
	if err != nil || !strings.HasPrefix(line, "RTSP/1.0 200") {
		t.Errorf("OPTIONS on another mount = %q, %v; want 200", line, err)
	}
	// A request matching no mount is not intercepted.
	line, err = rawRequest(t, s, "OPTIONS", "*")
	if err != nil || !strings.HasPrefix(line, "RTSP/1.0 200") {
		t.Errorf("OPTIONS * = %q, %v; want 200", line, err)
	}

	p, err := play(t, streamURL(s, "/ok/stream1", ""), gortsplib.ProtocolTCP)
	if err != nil {
		t.Fatal(err)
	}
	p.next(t)

	// SETUP paths below the mount ("/setup/stream1/trackID=0") belong to it.
	if calls := rec.calls(); !contains(calls, "SETUP") {
		t.Errorf("intercepted methods %v, want SETUP among them", calls)
	}
}

// TestInterceptSuccessStatus: gortsplib panics on a 200 without a stream, so
// success statuses are sent as 500.
func TestInterceptSuccessStatus(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	var rec interceptRecorder
	for _, method := range []string{"DESCRIBE", "SETUP", "PLAY"} {
		for _, status := range []int{100, 200, 250} {
			path := fmt.Sprintf("/%s%d/stream1", method, status)
			if err := s.AddMount(Mount{Path: path, Source: src, Intercept: rec.intercept(RequestAction{Status: status}, method)}); err != nil {
				t.Fatal(err)
			}
			if _, err := play(t, streamURL(s, path, ""), gortsplib.ProtocolTCP); statusCode(err) != base.StatusInternalServerError {
				t.Errorf("%s=%d: play error = %v, want 500", method, status, err)
			}
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestInterceptDrop(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	var rec interceptRecorder
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src, Intercept: rec.intercept(RequestAction{Drop: true})}); err != nil {
		t.Fatal(err)
	}
	// With a single mount every request belongs to it, even OPTIONS *.
	for _, target := range []string{"rtsp://" + s.Addr().String() + "/cam/stream1", "*"} {
		line, err := rawRequest(t, s, "OPTIONS", target)
		if err == nil {
			t.Errorf("OPTIONS %s = %q, want the connection closed without answer", target, line)
		}
	}
	_, err := play(t, streamURL(s, "/cam/stream1", ""), gortsplib.ProtocolTCP)
	if err == nil {
		t.Fatal("play succeeded on a dropping mount")
	}
	if n := s.Sessions("/cam/stream1"); n != 0 {
		t.Errorf("sessions = %d, want 0", n)
	}
}

func TestInterceptFailAuth(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	fail := func(context.Context, string) RequestAction { return RequestAction{FailAuth: true} }
	auth := config.Auth{Enabled: true, User: "admin", Password: "secret"}
	if err := s.AddMount(Mount{Path: "/locked/stream1", Source: src, Auth: auth, Intercept: fail}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMount(Mount{Path: "/open/stream1", Source: src, Intercept: fail}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, userinfo string }{
		{"/locked/stream1", "admin:secret"},
		{"/locked/stream1", ""},
		{"/open/stream1", ""},
		{"/open/stream1", "x:y"},
	} {
		_, err := play(t, streamURL(s, tc.path, tc.userinfo), gortsplib.ProtocolTCP)
		if got := statusCode(err); got != base.StatusUnauthorized {
			t.Errorf("%s with %q: play error = %v, want 401", tc.path, tc.userinfo, err)
		}
	}
	// Without credentials the 401 carries a challenge.
	c, err := net.DialTimeout("tcp", s.Addr().String(), timeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	fmt.Fprintf(c, "DESCRIBE rtsp://%s/open/stream1 RTSP/1.0\r\nCSeq: 1\r\n\r\n", s.Addr())
	var res base.Response
	if err := res.Unmarshal(bufio.NewReader(c)); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != base.StatusUnauthorized || len(res.Header["WWW-Authenticate"]) == 0 {
		t.Errorf("DESCRIBE = %d %v, want 401 with WWW-Authenticate", res.StatusCode, res.Header)
	}
}

func TestInterceptBlockReleasedOnRemove(t *testing.T) {
	src := newTestSource(t)
	s := newTestServer(t, Config{UDPRTPAddress: "-"})
	entered := make(chan struct{}, 1)
	block := func(ctx context.Context, _ string) RequestAction {
		entered <- struct{}{}
		<-ctx.Done()
		return RequestAction{Drop: true}
	}
	if err := s.AddMount(Mount{Path: "/cam/stream1", Source: src, Intercept: block}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := rawRequest(t, s, "DESCRIBE", "rtsp://"+s.Addr().String()+"/cam/stream1")
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(timeout):
		t.Fatal("Intercept not called")
	}
	select {
	case err := <-done:
		t.Fatalf("request answered while blocked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	s.RemoveMount("/cam/stream1")
	select {
	case err := <-done:
		if err == nil {
			t.Error("blocked request was answered")
		}
	case <-time.After(timeout):
		t.Fatal("blocked request not released by RemoveMount")
	}
}

func TestDropSessions(t *testing.T) {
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
			p.next(t)
			if n := s.DropSessions("/cam/stream1"); n != 1 {
				t.Errorf("DropSessions = %d, want 1", n)
			}
			if n := s.Sessions("/cam/stream1"); n != 0 {
				t.Errorf("Sessions = %d after DropSessions", n)
			}
			if proto == gortsplib.ProtocolTCP {
				waitErr := make(chan error, 1)
				go func() { waitErr <- p.c.Wait() }()
				select {
				case err := <-waitErr:
					t.Logf("client ended: %v", err)
				case <-time.After(timeout):
					t.Fatal("client connection not closed")
				}
			}
			// Reconnecting works.
			p2, err := play(t, streamURL(s, "/cam/stream1", ""), proto)
			if err != nil {
				t.Fatal(err)
			}
			p2.next(t)
			if n := s.DropSessions("/nope"); n != 0 {
				t.Errorf("DropSessions on unknown path = %d", n)
			}
		})
	}
}
