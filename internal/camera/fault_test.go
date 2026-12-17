package camera

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
	"github.com/takiren/network-camsim/internal/fault/fakeclock"
	"github.com/takiren/network-camsim/internal/media"
)

// faultRig is a path-mode camera "cam" (admin/pw) whose faults run on a fake
// clock. Media, RTSP and HTTP run in real time.
type faultRig struct {
	m     *Manager
	cam   *Camera
	clock *fakeclock.Clock
	rtsp  string // host:port
	http  string // http://host:port
}

func newFaultRig(t *testing.T, sc fault.Scenario) *faultRig {
	t.Helper()
	clock := fakeclock.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	m, ps := newHTTPTestManager(t, "", WithClock(clock))
	cfg := authCam("cam")
	cfg.Faults = sc
	c, err := m.Add(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &faultRig{m: m, cam: c, clock: clock, rtsp: ps.Addr().String(), http: "http://" + ps.HTTPAddr().String()}
}

func (r *faultRig) inject(t *testing.T, s fault.Set, d time.Duration) {
	t.Helper()
	if err := r.cam.InjectFault(fault.Injection{Set: s, For: fault.Duration(d)}); err != nil {
		t.Fatal(err)
	}
}

// advance moves the fake clock once the camera waits for the next change.
func (r *faultRig) advance(d time.Duration) {
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(d)
}

func (r *faultRig) streamURL() string { return "rtsp://admin:pw@" + r.rtsp + "/cam/stream1" }

// onvif calls an action of the device ("tds:") or media ("trt:") service
// with valid WS-Security credentials.
func (r *faultRig) onvif(t *testing.T, action string) httpResult {
	t.Helper()
	svc := "device_service"
	if strings.HasPrefix(action, "trt:") {
		svc = "media_service"
	}
	return soapCall(t, r.http+"/onvif/cam/"+svc, "", wsseHeader("admin", "pw"), "<"+action+"/>")
}

// httpErr does a GET and returns the transport error.
func (r *faultRig) httpErr(path string) error {
	resp, err := http.Get(r.http + path)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// faultPlayer is a playing client.
type faultPlayer struct {
	c       *gortsplib.Client
	packets chan *rtp.Packet
	ended   chan error
}

// tryPlay runs DESCRIBE, SETUP and PLAY.
func tryPlay(t *testing.T, url string) (*faultPlayer, error) {
	t.Helper()
	u, err := base.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	proto := gortsplib.ProtocolTCP
	c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto}
	if err := c.Start(); err != nil {
		return nil, err
	}
	p := &faultPlayer{c: c, packets: make(chan *rtp.Packet, 4096), ended: make(chan error, 1)}
	desc, _, err := c.Describe(u)
	if err == nil {
		err = c.SetupAll(desc.BaseURL, desc.Medias)
	}
	if err == nil {
		c.OnPacketRTPAny(func(_ *description.Media, _ format.Format, pkt *rtp.Packet) {
			select {
			case p.packets <- pkt:
			default:
			}
		})
		_, err = c.Play(nil)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	go func() { p.ended <- c.Wait() }()
	t.Cleanup(c.Close)
	return p, nil
}

func (r *faultRig) play(t *testing.T) *faultPlayer {
	t.Helper()
	p, err := tryPlay(t, r.streamURL())
	if err != nil {
		t.Fatalf("play: %v", err)
	}
	p.next(t)
	return p
}

func (p *faultPlayer) next(t *testing.T) *rtp.Packet {
	t.Helper()
	select {
	case pkt := <-p.packets:
		return pkt
	case <-time.After(timeout):
		t.Fatal("timeout waiting for RTP")
		return nil
	}
}

// untilSilent returns the last packet received before the stream went
// silent for several frame intervals.
func (p *faultPlayer) untilSilent(t *testing.T) *rtp.Packet {
	t.Helper()
	var last *rtp.Packet
	deadline := time.After(timeout)
	for {
		select {
		case last = <-p.packets:
		case err := <-p.ended:
			t.Fatalf("session ended: %v", err)
		case <-time.After(500 * time.Millisecond):
			return last
		case <-deadline:
			t.Fatal("RTP keeps flowing")
		}
	}
}

func (p *faultPlayer) waitEnd(t *testing.T) {
	t.Helper()
	select {
	case err := <-p.ended:
		t.Logf("session ended: %v", err)
	case <-time.After(timeout):
		t.Fatal("session not dropped")
	}
}

func rtspStatus(err error) base.StatusCode {
	if e, ok := errors.AsType[liberrors.ErrClientBadStatusCode](err); ok {
		return e.Code
	}
	return 0
}

func TestFaultOfflineRefuse(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	p := r.play(t)
	r.inject(t, fault.Set{Offline: &fault.Offline{}}, 30*time.Second)
	p.waitEnd(t)

	if p, err := tryPlay(t, r.streamURL()); err == nil || rtspStatus(err) != 0 {
		t.Errorf("play while offline = %v, %v; want a closed connection", p, err)
	}
	for _, path := range []string{"/cam/snapshot.jpg", "/onvif/cam/device_service"} {
		if err := r.httpErr(path); err == nil {
			t.Errorf("GET %s answered while offline", path)
		}
	}
	if a := r.cam.Info().Faults; len(a) != 1 || a[0].Kind != fault.KindOffline || a[0].Remaining.D() != 30*time.Second {
		t.Errorf("Info().Faults = %+v", a)
	}

	r.advance(30 * time.Second)
	r.play(t)
	if res := r.onvif(t, "tds:GetDeviceInformation"); res.status != http.StatusOK {
		t.Errorf("ONVIF after offline: status %d", res.status)
	}
}

// TestFaultOfflineOtherCamera: in path mode the servers are shared, but only
// the faulted camera goes offline.
func TestFaultOfflineOtherCamera(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	if _, err := r.m.Add(cam("other", "a")); err != nil {
		t.Fatal(err)
	}
	r.inject(t, fault.Set{Offline: &fault.Offline{}}, 0)
	playOnce(t, "rtsp://"+r.rtsp+"/other/stream1", gortsplib.ProtocolTCP)
	if res := httpGet(t, http.MethodGet, r.http+"/other/snapshot.jpg", ""); res.status != http.StatusOK {
		t.Errorf("snapshot of the other camera: status %d", res.status)
	}
}

// sendRaw sends req on a new connection and returns a channel with the first
// line of the answer, "" when the connection is closed without one.
func sendRaw(t *testing.T, addr, req string) chan string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	ch := make(chan string, 1)
	go func() {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		line, _ := bufio.NewReader(conn).ReadString('\n')
		ch <- strings.TrimSpace(line)
	}()
	return ch
}

// sendDateRequest sends GetSystemDateAndTime with sendRaw.
func (r *faultRig) sendDateRequest(t *testing.T) chan string {
	t.Helper()
	body := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>` +
		`<GetSystemDateAndTime xmlns="http://www.onvif.org/ver10/device/wsdl"/></s:Body></s:Envelope>`
	return sendRaw(t, strings.TrimPrefix(r.http, "http://"), fmt.Sprintf(
		"POST /onvif/cam/device_service HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
}

// heldRequests sends an RTSP and an ONVIF request and checks that they are
// not answered. The channels deliver their later outcome.
func (r *faultRig) heldRequests(t *testing.T) (rtspRes, httpRes chan string) {
	t.Helper()
	rtspRes = sendRaw(t, r.rtsp, "OPTIONS rtsp://"+r.rtsp+"/cam/stream1 RTSP/1.0\r\nCSeq: 1\r\n\r\n")
	httpRes = r.sendDateRequest(t)
	select {
	case s := <-rtspRes:
		t.Fatalf("RTSP answered %q by a blackhole", s)
	case s := <-httpRes:
		t.Fatalf("HTTP answered %q by a blackhole", s)
	case <-time.After(200 * time.Millisecond):
	}
	return rtspRes, httpRes
}

func TestFaultOfflineBlackhole(t *testing.T) {
	blackhole := fault.Set{Offline: &fault.Offline{Mode: fault.OfflineBlackhole}}

	t.Run("Clear", func(t *testing.T) {
		r := newFaultRig(t, fault.Scenario{})
		p := r.play(t)
		r.inject(t, blackhole, 0)
		p.untilSilent(t) // the session is not closed
		rtspRes, httpRes := r.heldRequests(t)
		r.cam.ClearFaults()
		if s := <-rtspRes; s != "RTSP/1.0 200 OK" {
			t.Errorf("RTSP after the blackhole = %q", s)
		}
		if s := <-httpRes; s != "HTTP/1.1 200 OK" {
			t.Errorf("HTTP after the blackhole = %q", s)
		}
		p.next(t)
	})

	t.Run("Remove", func(t *testing.T) {
		r := newFaultRig(t, fault.Scenario{})
		r.inject(t, blackhole, 0)
		rtspRes, httpRes := r.heldRequests(t)
		if err := r.m.Remove("cam"); err != nil {
			t.Fatal(err)
		}
		if s := <-rtspRes; s != "" {
			t.Errorf("RTSP after removal = %q", s)
		}
		if s := <-httpRes; s != "" {
			t.Errorf("HTTP after removal = %q", s)
		}
	})
}

// TestFaultBlackholeReleasesConnections: clients that give up do not leave
// connections behind for as long as the fault lasts.
func TestFaultBlackholeReleasesConnections(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	r.inject(t, fault.Set{Offline: &fault.Offline{Mode: fault.OfflineBlackhole}}, 0)
	rtspRes, httpRes := r.heldRequests(t)
	// Clients that went away: the server has received their FIN, but they
	// can still observe when it closes its end.
	const n = 20
	gone := make([]net.Conn, n)
	for i := range gone {
		conn, err := net.Dial("tcp", r.rtsp)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "DESCRIBE rtsp://%s/cam/stream1 RTSP/1.0\r\nCSeq: 1\r\n\r\n", r.rtsp)
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		gone[i] = conn
	}
	// The fake clock has one waiter per held RTSP request.
	r.clock.BlockUntilWaiters(n + 1)
	r.clock.Advance(maxHold)
	if s := <-rtspRes; s != "" {
		t.Errorf("RTSP after %v = %q, want no answer", maxHold, s)
	}
	for _, conn := range gone {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		if n, err := conn.Read(make([]byte, 1)); n != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("connection not closed by the server: read %d, %v", n, err)
		}
	}
	if a := r.cam.Info().Faults; len(a) != 1 {
		t.Errorf("faults = %+v, want the blackhole still active", a)
	}
	// A live HTTP client is held for as long as it waits.
	select {
	case s := <-httpRes:
		t.Errorf("HTTP = %q, want it still held", s)
	default:
	}
}

// fastPlay plays a 300 fps camera on the system clock, where a second of
// backlog easily exceeds the write queue of a session (256 packets), and returns
// the camera and the received packets.
func fastPlay(t *testing.T) (*Camera, chan *rtp.Packet) {
	t.Helper()
	specs, err := LoadSources(map[string]config.Source{"a": {File: fixture, FPS: 300}})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := NewPathStrategy(PathOptions{Address: "127.0.0.1:0", Logger: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, ps, WithLogger(quiet()))
	t.Cleanup(m.Close)
	c, err := m.Add(cam("cam", "a"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := tryPlay(t, "rtsp://"+ps.Addr().String()+"/cam/stream1")
	if err != nil {
		t.Fatal(err)
	}
	p.next(t)
	return c, p.packets
}

// checkSequence receives packets for d and fails on any gap in the sequence
// numbers. It returns the number of packets and the largest step between
// the timestamps of consecutive packets.
func checkSequence(t *testing.T, packets <-chan *rtp.Packet, d time.Duration) (n int, jump time.Duration) {
	t.Helper()
	var last *rtp.Packet
	end := time.After(d)
	for {
		select {
		case pkt := <-packets:
			if last != nil {
				if pkt.SequenceNumber != last.SequenceNumber+1 {
					t.Fatalf("sequence %d follows %d after %d packets", pkt.SequenceNumber, last.SequenceNumber, n)
				}
				jump = max(jump, time.Duration(pkt.Timestamp-last.Timestamp)*time.Second/media.ClockRate)
			}
			last = pkt
			n++
		case <-end:
			return n, jump
		}
	}
}

// TestFaultDelayEnds: when a delay expires, the client skips ahead without
// losing packets.
func TestFaultDelayEnds(t *testing.T) {
	c, packets := fastPlay(t)
	if err := c.InjectFault(fault.Injection{
		Set: fault.Set{Delay: &fault.Delay{Base: fault.Duration(2 * time.Second)}},
		For: fault.Duration(2500 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	n, jump := checkSequence(t, packets, 4*time.Second)
	if n < 300 {
		t.Errorf("received %d packets, want the stream to resume", n)
	}
	if jump < time.Second {
		t.Errorf("largest timestamp step %v, want the backlog of about 2s skipped", jump)
	}
}

func TestFaultDisconnect(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	p := r.play(t)
	r.inject(t, fault.Set{Disconnect: &fault.Disconnect{}}, 0)
	p.waitEnd(t)
	r.play(t)
}

func TestFaultFreeze(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	p := r.play(t)
	r.inject(t, fault.Set{Freeze: &fault.Freeze{}}, time.Minute)
	last := p.untilSilent(t)
	if n := r.cam.Sessions(); n != 1 {
		t.Errorf("sessions = %d, want 1", n)
	}
	r.advance(time.Minute)
	if next := p.next(t); last != nil && next.SequenceNumber != last.SequenceNumber+1 {
		t.Errorf("sequence %d follows %d: a freeze must not look like loss", next.SequenceNumber, last.SequenceNumber)
	}
}

func TestFaultLoss(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	p := r.play(t)
	r.inject(t, fault.Set{Loss: &fault.Loss{Rate: 1}}, 0)
	last := p.untilSilent(t)
	r.cam.ClearFaults()
	if next := p.next(t); last != nil && next.SequenceNumber == last.SequenceNumber+1 {
		t.Error("no gap in the sequence numbers after loss")
	}
}

func TestFaultRTSPError(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	for method, status := range map[string]int{"DESCRIBE": 503, "SETUP": 461, "PLAY": 455} {
		r.inject(t, fault.Set{RTSPError: &fault.RTSPError{Method: method, Status: status}}, 0)
		if _, err := tryPlay(t, r.streamURL()); rtspStatus(err) != base.StatusCode(status) {
			t.Errorf("%s=%d: play error = %v", method, status, err)
		}
	}
	r.cam.ClearFaults()
	r.play(t)
}

func TestFaultAuthFail(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	r.inject(t, fault.Set{AuthFail: &fault.AuthFail{}}, 0)
	if _, err := tryPlay(t, r.streamURL()); rtspStatus(err) != base.StatusUnauthorized {
		t.Errorf("play error = %v, want 401", err)
	}
	if res := r.onvif(t, "trt:GetProfiles"); res.status != http.StatusBadRequest || !strings.Contains(res.body, "NotAuthorized") {
		t.Errorf("GetProfiles: status %d\n%s", res.status, res.body)
	}
	if res := r.onvif(t, "tds:GetSystemDateAndTime"); res.status != http.StatusOK {
		t.Errorf("PRE_AUTH action: status %d", res.status)
	}
	snap := r.http + "/cam/snapshot.jpg"
	challenge := httpGet(t, http.MethodGet, snap, "").header.Get("WWW-Authenticate")
	authz := digestGET(challenge, "pw", "/cam/snapshot.jpg")
	if res := httpGet(t, http.MethodGet, snap, authz); res.status != http.StatusUnauthorized {
		t.Errorf("snapshot: status %d, want 401", res.status)
	}

	r.cam.ClearFaults()
	if res := httpGet(t, http.MethodGet, snap, authz); res.status != http.StatusOK {
		t.Errorf("snapshot after auth_fail: status %d", res.status)
	}
	r.play(t)
}

func TestFaultONVIFError(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	r.inject(t, fault.Set{ONVIFError: &fault.ONVIFError{Actions: []string{"GetProfiles"}, Reason: "sensor broken"}}, 0)
	if res := r.onvif(t, "trt:GetProfiles"); res.status != http.StatusInternalServerError || !strings.Contains(res.body, "sensor broken") {
		t.Errorf("GetProfiles: status %d\n%s", res.status, res.body)
	}
	if res := r.onvif(t, "trt:GetVideoSources"); res.status != http.StatusOK {
		t.Errorf("GetVideoSources: status %d", res.status)
	}
	r.cam.ClearFaults()
	if res := r.onvif(t, "trt:GetProfiles"); res.status != http.StatusOK {
		t.Errorf("GetProfiles after the fault: status %d", res.status)
	}
}

func TestFaultONVIFDelay(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	const d = 100 * time.Millisecond
	r.inject(t, fault.Set{ONVIFDelay: &fault.ONVIFDelay{Delay: fault.Duration(d)}}, 0)
	start := time.Now()
	if res := r.onvif(t, "trt:GetProfiles"); res.status != http.StatusOK {
		t.Errorf("status %d", res.status)
	}
	if e := time.Since(start); e < d {
		t.Errorf("answered after %v, want at least %v", e, d)
	}

	// Removing the camera ends a delayed request without an answer.
	r.inject(t, fault.Set{ONVIFDelay: &fault.ONVIFDelay{Delay: fault.Duration(time.Hour)}}, 0)
	httpRes := r.sendDateRequest(t)
	select {
	case s := <-httpRes:
		t.Fatalf("answered %q without delay", s)
	case <-time.After(200 * time.Millisecond):
	}
	if err := r.m.Remove("cam"); err != nil {
		t.Fatal(err)
	}
	if s := <-httpRes; s != "" {
		t.Errorf("answered %q after removal", s)
	}
}

func TestFaultClockSkew(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{})
	r.inject(t, fault.Set{ClockSkew: &fault.ClockSkew{Offset: fault.Duration(-48 * time.Hour)}}, 0)
	want := time.Now().UTC().Add(-48 * time.Hour)
	res := r.onvif(t, "tds:GetSystemDateAndTime")
	// Two days back; allow for midnight passing between the two clocks.
	day := element(t, res.body, "tt:Day")
	if day != fmt.Sprint(want.Day()) && day != fmt.Sprint(want.Add(time.Minute).Day()) {
		t.Errorf("day = %s, want %d\n%s", day, want.Day(), res.body)
	}
	// Tokens created with the real time are outside the tolerance.
	if res := r.onvif(t, "trt:GetProfiles"); res.status != http.StatusBadRequest {
		t.Errorf("GetProfiles with the real time: status %d, want 400", res.status)
	}
}

// TestFaultScenario: the scenario of the configuration starts with the
// camera.
func TestFaultScenario(t *testing.T) {
	r := newFaultRig(t, fault.Scenario{Steps: []fault.Step{{
		After: fault.Duration(time.Minute),
		Set:   fault.Set{RTSPError: &fault.RTSPError{Method: "DESCRIBE", Status: 503}, Disconnect: &fault.Disconnect{}},
		For:   fault.Duration(30 * time.Second),
	}}})
	p := r.play(t)
	r.advance(time.Minute)
	p.waitEnd(t)
	if _, err := tryPlay(t, r.streamURL()); rtspStatus(err) != 503 {
		t.Errorf("play during the step: %v, want 503", err)
	}
	a := r.cam.Info().Faults
	if len(a) != 1 || a[0].Source != fault.SourceScenario || a[0].Remaining.D() != 30*time.Second {
		t.Errorf("Info().Faults = %+v", a)
	}
	r.advance(30 * time.Second)
	r.play(t)
}

func TestAddRejectsInvalidScenario(t *testing.T) {
	m, _ := newTestManager(t)
	c := cam("x", "a")
	c.Faults = fault.Scenario{Steps: []fault.Step{{}}}
	if _, err := m.Add(c); err == nil {
		t.Fatal("invalid scenario accepted")
	}
	if got := m.runningSources(); len(got) != 0 {
		t.Errorf("running sources = %v", got)
	}
}

func TestFaultIPMode(t *testing.T) {
	m, _, rtspPort, httpPort := newIPHTTPTestManager(t, "127.0.0.1/32", 32)
	c, err := m.Add(cam("cam", "a"))
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("rtsp://127.0.0.1:%d/stream1", rtspPort)
	p, err := tryPlay(t, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.InjectFault(fault.Injection{Set: fault.Set{Offline: &fault.Offline{}}}); err != nil {
		t.Fatal(err)
	}
	p.waitEnd(t)
	if _, err := tryPlay(t, url); err == nil {
		t.Error("play succeeded while offline")
	}
	snap := fmt.Sprintf("http://127.0.0.1:%d/snapshot.jpg", httpPort)
	if resp, err := http.Get(snap); err == nil {
		resp.Body.Close()
		t.Errorf("snapshot while offline: status %d", resp.StatusCode)
	}
	c.ClearFaults()
	playOnce(t, url, gortsplib.ProtocolTCP)
}

// hookRig drives a faultHook directly.
type hookRig struct {
	st    *fault.State
	clock *fakeclock.Clock
	h     *faultHook
}

func newHookRig() *hookRig {
	clock := fakeclock.New(time.Unix(1000, 0))
	st := fault.NewState(clock)
	return &hookRig{st: st, clock: clock, h: newFaultHook(st, clock, 1)}
}

func (r *hookRig) set(t *testing.T, s fault.Set) {
	t.Helper()
	r.st.Clear()
	if s.IsEmpty() {
		return
	}
	if err := r.st.Inject(fault.Injection{Set: s}); err != nil {
		t.Fatal(err)
	}
}

func TestFaultHookAccessUnits(t *testing.T) {
	r := newHookRig()
	pass := func(idr bool) bool {
		return r.h.AccessUnit(t.Context(), &media.AccessUnit{IDR: idr})
	}
	check := func(what string, idr, want bool) {
		t.Helper()
		if got := pass(idr); got != want {
			t.Errorf("%s: idr=%v passed=%v, want %v", what, idr, got, want)
		}
	}
	check("no fault", false, true)
	for name, s := range map[string]fault.Set{
		"freeze":  {Freeze: &fault.Freeze{}},
		"offline": {Offline: &fault.Offline{Mode: fault.OfflineBlackhole}},
	} {
		r.set(t, s)
		check(name, true, false)
		check(name, false, false)
		r.set(t, fault.Set{})
		check("after "+name, false, false) // broken reference chain
		check("after "+name, true, true)
		check("after "+name, false, true)
	}
	r.set(t, fault.Set{IDROnly: &fault.IDROnly{}})
	check("idr_only", true, true)
	check("idr_only", false, false)
	check("idr_only", true, true)
	check("idr_only", false, false)
	r.set(t, fault.Set{})
	check("after idr_only", false, false)
	check("after idr_only", true, true)
}

func TestFaultHookTSJump(t *testing.T) {
	r := newHookRig()
	for _, tc := range []struct {
		offset time.Duration
		want   int64
	}{{0, 10 * 90000}, {1500 * time.Millisecond, 135000}, {-time.Second, -90000}, {20000 * time.Hour, 20000 * 3600 * 90000}} {
		r.set(t, fault.Set{TSJump: &fault.TSJump{Offset: fault.Duration(tc.offset)}})
		au := media.AccessUnit{PTS: 6000, IDR: true}
		if !r.h.AccessUnit(t.Context(), &au) || au.PTS-6000 != tc.want {
			t.Errorf("offset %v: shifted by %d, want %d", tc.offset, au.PTS-6000, tc.want)
		}
	}
}

func TestFaultHookDelay(t *testing.T) {
	r := newHookRig()
	delay := func(base time.Duration) fault.Set {
		return fault.Set{Delay: &fault.Delay{Base: fault.Duration(base)}}
	}
	// send passes an access unit emitted at the given time; the channel
	// delivers whether it was sent.
	start := r.clock.Now()
	send := func(ctx context.Context, emitted time.Duration, idr bool) chan bool {
		done := make(chan bool, 1)
		go func() {
			ok := r.h.AccessUnit(ctx, &media.AccessUnit{Emitted: start.Add(emitted), IDR: idr})
			if ok {
				r.h.Packets(ctx, []*rtp.Packet{{}})
			}
			done <- ok
		}()
		return done
	}
	expect := func(what string, done chan bool, want bool) {
		t.Helper()
		if got := <-done; got != want {
			t.Errorf("%s: sent = %v, want %v", what, got, want)
		}
	}
	const ms = time.Millisecond

	r.set(t, delay(time.Second))
	// Emitted at 0, due at 1s.
	done := send(t.Context(), 0, true)
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(time.Second)
	expect("first", done, true)
	// Emitted at 0.5s, picked up at 1s and due at 1.5s: delays do not add up.
	done = send(t.Context(), 500*ms, false)
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(500 * ms)
	expect("second", done, true)
	// Due at the same time, but paced.
	done = send(t.Context(), 500*ms, false)
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(packetInterval)
	expect("paced", done, true)

	// The end of the fault releases a waiting access unit. Those held back
	// behind it are skipped, up to a recent IDR.
	done = send(t.Context(), 600*ms, false)
	r.clock.BlockUntilWaiters(1)
	r.set(t, fault.Set{})
	expect("released", done, true)
	r.clock.Advance(500 * ms) // now 2s
	expect("stale", send(t.Context(), 700*ms, false), false)
	expect("stale IDR", send(t.Context(), 800*ms, true), false)
	expect("recent, not an IDR", send(t.Context(), 1900*ms, false), false)
	expect("recent IDR", send(t.Context(), 1950*ms, true), true)
	r.clock.Advance(10 * ms)
	expect("live", send(t.Context(), 2000*ms, false), true)
	// Caught up: lateness (e.g. a suspended host) is no reason to skip.
	r.clock.Advance(time.Minute)
	expect("late without a delay", send(t.Context(), 2100*ms, false), true)

	// ctx ends the wait, too.
	r.set(t, delay(30*time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	done = send(ctx, r.clock.Now().Sub(start), false)
	cancel()
	expect("canceled", done, true)
}

func TestFaultHookLoss(t *testing.T) {
	r := newHookRig()
	r.set(t, fault.Set{Loss: &fault.Loss{Rate: 0.2}})
	const n = 10000
	kept := 0
	for range n {
		kept += len(r.h.Packets(t.Context(), []*rtp.Packet{{}}))
	}
	if kept < n*75/100 || kept > n*85/100 { // fixed seed
		t.Errorf("kept %d of %d packets with 20%% loss", kept, n)
	}
}
