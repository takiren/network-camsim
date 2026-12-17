package camera

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"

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
	r.set(t, fault.Set{Delay: &fault.Delay{Base: fault.Duration(time.Second)}})
	send := func(ctx context.Context, pts int64) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.h.AccessUnit(ctx, &media.AccessUnit{PTS: pts, IDR: true})
			r.h.Packets(ctx, []*rtp.Packet{{}})
		}()
		return done
	}
	// The access unit emitted at 0 is due at 1s.
	done := send(t.Context(), 0)
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(time.Second)
	<-done
	// The one emitted at 0.5s is picked up at 1s and due at 1.5s: the delay
	// does not add up.
	done = send(t.Context(), 45000)
	r.clock.BlockUntilWaiters(1)
	r.clock.Advance(500 * time.Millisecond)
	<-done
	// Emitted at 0.5s as well, hence overdue: sent at once.
	<-send(t.Context(), 45000)

	// Clearing the fault releases a waiting access unit, as does ctx.
	done = send(t.Context(), 135000)
	r.clock.BlockUntilWaiters(1)
	r.st.Clear()
	<-done
	r.set(t, fault.Set{Delay: &fault.Delay{Base: fault.Duration(time.Hour)}})
	ctx, cancel := context.WithCancel(t.Context())
	done = send(ctx, 135000)
	cancel()
	<-done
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
