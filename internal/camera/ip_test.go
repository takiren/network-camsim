package camera

import (
	"errors"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/netif"
)

// fakeAliases records the aliases on a pretend interface.
type fakeAliases struct {
	mu      sync.Mutex
	up      map[netip.Prefix]bool
	added   []netip.Prefix
	removed []netip.Prefix
	addErr  error
}

func newFakeAliases() *fakeAliases { return &fakeAliases{up: map[netip.Prefix]bool{}} }

func (f *fakeAliases) Add(p netip.Prefix) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addErr != nil {
		return f.addErr
	}
	f.up[p] = true
	f.added = append(f.added, p)
	return nil
}

func (f *fakeAliases) setAddErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addErr = err
}

func (f *fakeAliases) Remove(p netip.Prefix) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.up, p)
	f.removed = append(f.removed, p)
	return nil
}

func (f *fakeAliases) current() []netip.Prefix {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []netip.Prefix
	for p := range f.up {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return out
}

func newIPTestManager(t *testing.T, o IPOptions) (*Manager, *fakeAliases) {
	t.Helper()
	specs, err := LoadSources(map[string]config.Source{"a": {File: fixture, FPS: 15}})
	if err != nil {
		t.Fatal(err)
	}
	fa := newFakeAliases()
	if o.Aliases == nil {
		o.Aliases = fa
	}
	if o.Logger == nil {
		o.Logger = quiet()
	}
	s, err := NewIPStrategy(o)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, s, WithLogger(quiet()))
	t.Cleanup(m.Close)
	return m, fa
}

func mustPool(t *testing.T, cidr string) *netif.Pool {
	t.Helper()
	p, err := netif.NewPool(netip.MustParsePrefix(cidr))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// freeUDPPair returns an even port on 127.0.0.1 whose next port was free a
// moment ago.
func freeUDPPair(t *testing.T) int {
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
		return port
	}
	t.Fatal("no free UDP port pair")
	return 0
}

// playOnce plays url with the given transport until one RTP packet arrives.
func playOnce(t *testing.T, url string, proto gortsplib.Protocol) {
	t.Helper()
	u, err := base.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	client := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	desc, _, err := client.Describe(u)
	if err != nil {
		t.Fatalf("DESCRIBE %s: %v", url, err)
	}
	if err := client.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		t.Fatalf("SETUP %s: %v", url, err)
	}
	got := make(chan struct{}, 1)
	client.OnPacketRTPAny(func(*description.Media, format.Format, *rtp.Packet) {
		select {
		case got <- struct{}{}:
		default:
		}
	})
	if _, err := client.Play(nil); err != nil {
		t.Fatalf("PLAY %s: %v", url, err)
	}
	select {
	case <-got:
	case <-time.After(timeout):
		t.Fatalf("%s (%v): no RTP received", url, proto)
	}
}

func TestIPStrategyServesCamera(t *testing.T) {
	udp := freeUDPPair(t)
	m, fa := newIPTestManager(t, IPOptions{
		Pool:       mustPool(t, "127.0.0.1/32"),
		PrefixLen:  32,
		UDPRTPPort: udp,
	})
	rc := cam("entrance", "a")
	rc.Auth = config.Auth{Enabled: true, User: "admin", Password: "pw"}
	c, err := m.Add(rc)
	if err != nil {
		t.Fatal(err)
	}
	ep := c.Endpoint()
	if ep.Host != "127.0.0.1" || ep.RTSPPath != "/stream1" || ep.RTSPPort == 0 {
		t.Errorf("endpoint = %+v", ep)
	}
	if got := fa.current(); len(got) != 1 || got[0] != netip.MustParsePrefix("127.0.0.1/32") {
		t.Errorf("aliases = %v", got)
	}

	url := "rtsp://admin:pw@127.0.0.1:" + strconv.Itoa(ep.RTSPPort) + "/stream1"
	playOnce(t, url, gortsplib.ProtocolTCP)
	playOnce(t, url, gortsplib.ProtocolUDP)

	// The pool (a single address) is exhausted: the next camera fails
	// without leaving anything behind.
	if _, err := m.Add(cam("gate", "a")); !errors.Is(err, netif.ErrExhausted) {
		t.Errorf("Add on exhausted pool: error = %v", err)
	}
	if got := m.runningSources(); got["a"] != 1 {
		t.Errorf("running sources = %v", got)
	}

	if err := m.Remove("entrance"); err != nil {
		t.Fatal(err)
	}
	if got := fa.current(); len(got) != 0 {
		t.Errorf("aliases after Remove = %v", got)
	}
	if c.Sessions() != 0 {
		t.Errorf("Sessions after Remove = %d", c.Sessions())
	}
	// The address went back to the pool.
	c2, err := m.Add(cam("gate", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if c2.Endpoint().Host != "127.0.0.1" {
		t.Errorf("endpoint = %+v", c2.Endpoint())
	}
}

func TestIPStrategyRollback(t *testing.T) {
	t.Run("alias", func(t *testing.T) {
		pool := mustPool(t, "127.0.0.1/32")
		fa := newFakeAliases()
		fa.addErr = errors.New("boom")
		m, _ := newIPTestManager(t, IPOptions{Pool: pool, Aliases: fa, PrefixLen: 32})
		if _, err := m.Add(cam("x", "a")); err == nil {
			t.Fatal("Add succeeded")
		}
		if _, err := pool.Allocate(); err != nil {
			t.Errorf("address not returned to the pool: %v", err)
		}
	})

	t.Run("rtsp bind", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		pool := mustPool(t, "127.0.0.1/32")
		m, fa := newIPTestManager(t, IPOptions{
			Pool: pool, PrefixLen: 32, RTSPPort: l.Addr().(*net.TCPAddr).Port,
		})
		if _, err := m.Add(cam("x", "a")); err == nil {
			t.Fatal("Add succeeded on a busy port")
		}
		if len(fa.added) != 1 || len(fa.current()) != 0 {
			t.Errorf("alias not removed: added %v, current %v", fa.added, fa.current())
		}
		if _, err := pool.Allocate(); err != nil {
			t.Errorf("address not returned to the pool: %v", err)
		}
		if got := m.runningSources(); len(got) != 0 {
			t.Errorf("running sources = %v", got)
		}
	})

	t.Run("service", func(t *testing.T) {
		var calls []string
		ok := func(_ *Camera, addr netip.Addr) (func(), error) {
			calls = append(calls, "start ok "+addr.String())
			return func() { calls = append(calls, "stop ok") }, nil
		}
		bad := func(*Camera, netip.Addr) (func(), error) { return nil, errors.New("boom") }
		pool := mustPool(t, "127.0.0.1/32")
		m, fa := newIPTestManager(t, IPOptions{Pool: pool, PrefixLen: 32, Services: []IPService{ok, bad}})
		if _, err := m.Add(cam("x", "a")); err == nil {
			t.Fatal("Add succeeded")
		}
		if want := []string{"start ok 127.0.0.1", "stop ok"}; !slices.Equal(calls, want) {
			t.Errorf("calls = %v, want %v", calls, want)
		}
		if len(fa.current()) != 0 {
			t.Errorf("alias not removed: %v", fa.current())
		}
		if _, err := pool.Allocate(); err != nil {
			t.Errorf("address not returned to the pool: %v", err)
		}
	})
}

func TestIPStrategyServicesStopOnRemove(t *testing.T) {
	stopped := 0
	svc := func(*Camera, netip.Addr) (func(), error) { return func() { stopped++ }, nil }
	m, _ := newIPTestManager(t, IPOptions{Pool: mustPool(t, "127.0.0.1/32"), PrefixLen: 32, Services: []IPService{svc}})
	if _, err := m.Add(cam("x", "a")); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("x"); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 {
		t.Errorf("service stopped %d times", stopped)
	}
}

func TestIPStrategyAddressAllocation(t *testing.T) {
	pool := mustPool(t, "192.0.2.0/29") // .1 - .6
	fixed := netip.MustParseAddr("192.0.2.1")
	s, err := NewIPStrategy(IPOptions{
		Pool: pool, Aliases: newFakeAliases(), PrefixLen: 24,
		Reserved: []netip.Addr{fixed, netip.MustParseAddr("192.0.2.5")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Automatic allocation skips the pre-reserved fixed IPs.
	if ip, err := s.acquire(netip.Addr{}); err != nil || ip != netip.MustParseAddr("192.0.2.2") {
		t.Errorf("acquire auto = %v, %v", ip, err)
	}
	// The camera with the fixed IP claims its reservation...
	if ip, err := s.acquire(fixed); err != nil || ip != fixed {
		t.Errorf("acquire fixed = %v, %v", ip, err)
	}
	// ...only once.
	if _, err := s.acquire(fixed); !errors.Is(err, netif.ErrInUse) {
		t.Errorf("second acquire of a fixed ip: error = %v", err)
	}
	// A fixed IP not known in advance is reserved on demand.
	if ip, err := s.acquire(netip.MustParseAddr("192.0.2.3")); err != nil || ip.String() != "192.0.2.3" {
		t.Errorf("acquire unlisted fixed = %v, %v", ip, err)
	}
	if _, err := s.acquire(netip.MustParseAddr("198.51.100.1")); !errors.Is(err, netif.ErrOutOfPool) {
		t.Errorf("acquire out of pool: error = %v", err)
	}
	// Close returns the unclaimed reservation (.5) to the pool.
	s.Close()
	if err := pool.Reserve(netip.MustParseAddr("192.0.2.5")); err != nil {
		t.Errorf("unclaimed reservation not released: %v", err)
	}

	// Conflicting reservations are rejected and leave the pool unchanged.
	pool2 := mustPool(t, "192.0.2.0/29")
	_, err = NewIPStrategy(IPOptions{
		Pool: pool2, Aliases: newFakeAliases(), PrefixLen: 24,
		Reserved: []netip.Addr{fixed, fixed},
	})
	if !errors.Is(err, netif.ErrInUse) {
		t.Errorf("duplicate reservation: error = %v", err)
	}
	if err := pool2.Reserve(fixed); err != nil {
		t.Errorf("failed NewIPStrategy left a reservation: %v", err)
	}
}

// A fixed IP known in advance stays set aside for its camera across
// remove / re-add, and across a failed Attach.
func TestIPStrategyFixedIPSurvivesRemove(t *testing.T) {
	pool := mustPool(t, "127.0.0.0/30") // .1 - .2
	fixed := netip.MustParseAddr("127.0.0.1")
	fa := newFakeAliases()
	m, _ := newIPTestManager(t, IPOptions{
		Pool: pool, Aliases: fa, PrefixLen: 32, Reserved: []netip.Addr{fixed},
	})
	fixedCam := config.ResolvedCamera{Name: "fixed", Source: "a", IP: fixed}

	if _, err := m.Add(fixedCam); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("fixed"); err != nil {
		t.Fatal(err)
	}
	fa.setAddErr(errors.New("boom"))
	if _, err := m.Add(fixedCam); err == nil {
		t.Fatal("Add succeeded with a failing alias manager")
	}

	// Automatic allocation must not hand out the fixed IP...
	s := m.strategy.(*IPStrategy)
	if ip, err := s.acquire(netip.Addr{}); err != nil || ip != netip.MustParseAddr("127.0.0.2") {
		t.Errorf("acquire auto = %v, %v", ip, err)
	}
	// ...so the fixed camera can come back.
	fa.setAddErr(nil)
	if _, err := m.Add(fixedCam); err != nil {
		t.Fatalf("re-adding the fixed camera: %v", err)
	}

	// After Close, the reservation is returned to the pool.
	m.Close()
	if err := pool.Reserve(fixed); err != nil {
		t.Errorf("fixed ip not released after Close: %v", err)
	}
}

// TestIPStrategyMultipleCameras binds several cameras to the same port on
// different loopback addresses. Only Linux routes all of 127.0.0.0/8 to lo.
func TestIPStrategyMultipleCameras(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs 127.0.0.0/8 on the loopback interface (Linux)")
	}
	l, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	m, fa := newIPTestManager(t, IPOptions{
		Pool:      mustPool(t, "127.0.0.0/29"),
		PrefixLen: 8,
		Reserved:  []netip.Addr{netip.MustParseAddr("127.0.0.2")},
		RTSPPort:  port,
	})
	for _, rc := range []config.ResolvedCamera{
		cam("gate-01", "a"),
		{Name: "fixed", Source: "a", IP: netip.MustParseAddr("127.0.0.2")},
		cam("gate-02", "a"),
	} {
		if _, err := m.Add(rc); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"gate-01": "127.0.0.1", "fixed": "127.0.0.2", "gate-02": "127.0.0.3"}
	for name, ip := range want {
		c, _ := m.Get(name)
		if got := c.Endpoint().Host; got != ip {
			t.Errorf("%s: host = %s, want %s", name, got, ip)
		}
		playOnce(t, "rtsp://"+net.JoinHostPort(ip, strconv.Itoa(port))+"/stream1", gortsplib.ProtocolTCP)
	}
	if n := len(fa.current()); n != 3 {
		t.Errorf("%d aliases, want 3", n)
	}
	m.Close()
	if got := fa.current(); len(got) != 0 {
		t.Errorf("aliases after Close: %v", got)
	}
}

func TestIPOptionsFromConfig(t *testing.T) {
	cfg, err := config.Parse([]byte(`version: 1
network: {mode: ip}
sources: {default: {file: x.h264, fps: 15}}
defaults: {source: default}
cameras:
  - name: a
  - name: b
    ip: 172.30.1.50
`))
	if err != nil {
		t.Fatal(err)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatal(err)
	}
	o := IPOptionsFromConfig(cfg, cams)
	if o.RTSPPort != 554 || o.UDPRTPPort != 8000 || o.DisableTCP || o.PrefixLen != 16 {
		t.Errorf("options = %+v", o)
	}
	if !slices.Equal(o.Reserved, []netip.Addr{netip.MustParseAddr("172.30.1.50")}) {
		t.Errorf("reserved = %v", o.Reserved)
	}
	cfg.RTSP.Transports = []string{config.TransportTCP}
	if o := IPOptionsFromConfig(cfg, nil); o.UDPRTPPort != 0 || o.DisableTCP {
		t.Errorf("tcp only: options = %+v", o)
	}
}

func TestEndpointURLDefaultPort(t *testing.T) {
	ep := Endpoint{Host: "172.30.1.5", RTSPPort: 554, RTSPPath: "/stream1"}
	if got := ep.RTSPURL(""); got != "rtsp://172.30.1.5/stream1" {
		t.Errorf("RTSPURL = %q", got)
	}
	ep.Host = "fd00::5"
	if got := ep.RTSPURL(""); got != "rtsp://[fd00::5]/stream1" {
		t.Errorf("RTSPURL = %q", got)
	}
}
