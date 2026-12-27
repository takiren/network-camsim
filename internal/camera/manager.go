package camera

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
	"github.com/takiren/network-camsim/internal/media"
)

// Errors returned by the [Manager]. Add wraps config.ErrDuplicateName when
// the name is taken.
var (
	ErrNotFound      = errors.New("camera not found")
	ErrUnknownSource = errors.New("unknown source")
	ErrClosed        = errors.New("camera manager closed")
)

// SourceSpec is a loaded media source: either a parsed H.264 stream or an
// image directory, with its frame rate, slide settings and optional static
// JPEG snapshot.
type SourceSpec struct {
	Stream   *media.Stream
	ImageDir *media.ImageDir
	FPS      int
	Interval time.Duration
	Order    string
	// Snapshot is the static JPEG served as the snapshot of the cameras on
	// an H.264 stream source, or nil when the snapshot file does not exist.
	Snapshot []byte
}

// LoadSources parses every source of the configuration. Frame rates must be
// whole numbers (the media clock ticks at an integral rate). For H.264 file
// sources, a missing snapshot file at the default path
// (config.DefaultSnapshotPath) is not an error (the cameras then have no
// snapshot); a missing file at any other path, which was set explicitly, is,
// as is an unreadable or non-JPEG one. For image directory sources, the
// directory is scanned for JPEG images and serves dynamic snapshots.
func LoadSources(sources map[string]config.Source) (map[string]SourceSpec, error) {
	names := make([]string, 0, len(sources))
	for n := range sources {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make(map[string]SourceSpec, len(sources))
	var errs []error
	for _, n := range names {
		s := sources[n]
		if s.FPS != math.Trunc(s.FPS) || s.FPS < 1 || s.FPS > 1000 {
			errs = append(errs, fmt.Errorf("source %q: fps must be a whole number between 1 and 1000, got %v", n, s.FPS))
			continue
		}
		if s.Dir != "" {
			dir, err := media.LoadImageDir(s.Dir)
			if err != nil {
				errs = append(errs, fmt.Errorf("source %q: %w", n, err))
				continue
			}
			interval := s.Interval
			if interval == 0 {
				interval = config.DefaultImageInterval
			}
			order := s.Order
			if order == "" {
				order = config.OrderRandom
			}
			out[n] = SourceSpec{
				ImageDir: dir,
				FPS:      int(s.FPS),
				Interval: interval,
				Order:    order,
			}
			continue
		}
		st, err := media.Load(s.File)
		if err != nil {
			errs = append(errs, fmt.Errorf("source %q: %w", n, err))
			continue
		}
		snap, err := loadSnapshot(s.Snapshot, s.Snapshot != config.DefaultSnapshotPath(s.File))
		if err != nil {
			errs = append(errs, fmt.Errorf("source %q: %w", n, err))
			continue
		}
		out[n] = SourceSpec{Stream: st, FPS: int(s.FPS), Snapshot: snap}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// Option configures a [Manager].
type Option func(*Manager)

// WithLogger sets the logger. Default slog.Default.
func WithLogger(l *slog.Logger) Option { return func(m *Manager) { m.log = l } }

// WithSourceOptions passes options to every media.Source the manager starts.
func WithSourceOptions(opts ...media.Option) Option {
	return func(m *Manager) { m.srcOpts = opts }
}

// WithClock sets the time source of the cameras' faults. Default is the
// system clock.
func WithClock(c fault.Clock) Option { return func(m *Manager) { m.clock = c } }

// Manager owns the cameras: it adds and removes them, shares media sources
// between them and attaches them to the network through a [Strategy].
// Its methods are safe for concurrent use; Add and Remove are serialized.
type Manager struct {
	specs    map[string]SourceSpec
	strategy Strategy
	log      *slog.Logger
	srcOpts  []media.Option
	clock    fault.Clock

	opMu sync.Mutex // serializes Add, Remove and Close

	mu      sync.RWMutex
	cameras map[string]*Camera
	order   []string // insertion order of cameras
	running map[string]*runningSource
	closed  bool
}

type runningSource struct {
	src  *media.Source
	refs int
}

// NewManager returns a manager serving the given sources through strategy.
// The manager takes ownership of strategy and closes it in Close.
func NewManager(sources map[string]SourceSpec, strategy Strategy, opts ...Option) *Manager {
	m := &Manager{
		specs:    sources,
		strategy: strategy,
		log:      slog.Default(),
		clock:    systemClock{},
		cameras:  make(map[string]*Camera),
		running:  make(map[string]*runningSource),
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Add starts a camera and its fault scenario. The name must be valid (config.ValidateName) and not
// in use, and the source must be one of the manager's sources.
func (m *Manager) Add(cfg config.ResolvedCamera) (*Camera, error) {
	// The name becomes part of the RTSP path (and later a host name), so
	// check it even though config.ResolveCamera already does.
	if err := config.ValidateName(cfg.Name); err != nil {
		return nil, err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.RLock()
	closed := m.closed
	_, dup := m.cameras[cfg.Name]
	m.mu.RUnlock()
	switch {
	case closed:
		return nil, ErrClosed
	case dup:
		return nil, fmt.Errorf("camera %q: %w", cfg.Name, config.ErrDuplicateName)
	}

	src, own, err := m.acquireSource(cfg.Source)
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cfg.Name, err)
	}
	releaseSrc := func() {
		if own {
			src.Close()
		} else {
			m.releaseSource(cfg.Source)
		}
	}
	cam := &Camera{cfg: cfg, source: src, ownSource: own, snapshot: m.specs[cfg.Source].Snapshot, state: StateStarting,
		faults: fault.NewState(m.clock), clock: m.clock}
	if err := cam.faults.SetScenario(cfg.Faults); err != nil {
		releaseSrc()
		return nil, fmt.Errorf("camera %q: faults: %w", cfg.Name, err)
	}
	cam.ctx, cam.cancel = context.WithCancel(context.Background())
	cam.startFaults()
	att, err := m.strategy.Attach(cam)
	if err != nil {
		cam.stopFaults()
		releaseSrc()
		return nil, err
	}

	cam.mu.Lock()
	cam.att = att
	cam.state = StateRunning
	cam.mu.Unlock()
	cam.wg.Go(func() { cam.watchFaults(att) })

	m.mu.Lock()
	m.cameras[cfg.Name] = cam
	m.order = append(m.order, cfg.Name)
	m.mu.Unlock()

	ep := att.Endpoint()
	if ep.Host == "" {
		ep.Host = "<host>" // depends on how clients reach the daemon
	}
	attrs := []any{"name", cfg.Name, "source", cfg.Source, "rtsp", ep.RTSPURL("")}
	if ep.HTTPPort != 0 {
		attrs = append(attrs, "onvif", ep.HTTPURL("", ep.ONVIFPath+deviceServicePath))
	}
	m.log.Info("camera added", append(attrs, "auth", cfg.Auth.Enabled)...)
	return cam, nil
}

// Remove stops the camera and closes all of its sessions. The name can be
// reused as soon as Remove returns.
func (m *Manager) Remove(name string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.remove(name)
}

func (m *Manager) remove(name string) error {
	m.mu.Lock()
	cam, ok := m.cameras[name]
	if ok {
		delete(m.cameras, name)
		m.order = slices.DeleteFunc(m.order, func(n string) bool { return n == name })
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("camera %q: %w", name, ErrNotFound)
	}

	cam.setState(StateStopping)
	cam.mu.RLock()
	att := cam.att
	cam.mu.RUnlock()
	cam.stopFaults()
	att.Detach()
	if cam.ownSource {
		cam.source.Close()
	} else {
		m.releaseSource(cam.cfg.Source)
	}
	cam.setState(StateStopped)
	m.log.Info("camera removed", "name", name)
	return nil
}

// Get returns the camera with the given name.
func (m *Manager) Get(name string) (*Camera, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cam, ok := m.cameras[name]
	return cam, ok
}

// List returns the cameras in the order they were added.
func (m *Manager) List() []*Camera {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Camera, 0, len(m.order))
	for _, n := range m.order {
		out = append(out, m.cameras[n])
	}
	return out
}

// Sources returns the names of the sources the manager can serve, sorted.
func (m *Manager) Sources() []string {
	names := make([]string, 0, len(m.specs))
	for n := range m.specs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Close removes every camera, stops all sources and closes the strategy.
// It is safe to call more than once.
func (m *Manager) Close() {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	names := slices.Clone(m.order)
	m.mu.Unlock()

	for _, n := range names {
		_ = m.remove(n) // cannot fail: n is registered and opMu is held
	}
	m.strategy.Close()
}

// acquireSource returns the running source for key, starting it if needed.
// Random-order image directory sources are created per camera (own=true) so
// cameras sharing a directory display different random images; all other
// sources are shared and reference-counted.
func (m *Manager) acquireSource(key string) (*media.Source, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	spec, ok := m.specs[key]
	if !ok {
		return nil, false, fmt.Errorf("%w %q", ErrUnknownSource, key)
	}
	// A delay fault holds access units back in the subscription. One second
	// on top leaves room for scheduling.
	opts := append([]media.Option{
		media.WithSubscriberBuffer(spec.FPS * int(fault.MaxDelay/time.Second+1)),
	}, m.srcOpts...)

	if spec.ImageDir != nil && spec.Order == config.OrderRandom {
		src, err := media.NewImageSource(spec.ImageDir, spec.FPS, spec.Interval, spec.Order, opts...)
		if err != nil {
			return nil, false, fmt.Errorf("source %q: %w", key, err)
		}
		m.log.Debug("random image source started", "source", key)
		return src, true, nil
	}

	if rs, ok := m.running[key]; ok {
		rs.refs++
		return rs.src, false, nil
	}
	var (
		src *media.Source
		err error
	)
	if spec.ImageDir != nil {
		src, err = media.NewImageSource(spec.ImageDir, spec.FPS, spec.Interval, spec.Order, opts...)
	} else {
		src, err = media.NewSource(spec.Stream, spec.FPS, opts...)
	}
	if err != nil {
		return nil, false, fmt.Errorf("source %q: %w", key, err)
	}
	m.running[key] = &runningSource{src: src, refs: 1}
	m.log.Debug("source started", "source", key)
	return src, false, nil
}

// releaseSource drops a reference and stops the source when unused.
func (m *Manager) releaseSource(key string) {
	m.mu.Lock()
	rs, ok := m.running[key]
	if !ok {
		m.mu.Unlock()
		return
	}
	rs.refs--
	if rs.refs > 0 {
		m.mu.Unlock()
		return
	}
	delete(m.running, key)
	m.mu.Unlock()
	rs.src.Close()
	m.log.Debug("source stopped", "source", key)
}
