// Package api implements the Control API of the daemon (docs/design.md,
// chapter 12): a REST + JSON interface used by the camsim CLI to inspect,
// add and remove cameras and inject faults at run time.
//
// Cameras added or removed through the API live only in memory (design 13).
// To let GET /api/v1/config export the current state, the server keeps, for
// every camera, the spec it was created from (before merging with defaults,
// without count, with the expanded name). Addresses allocated from the pool
// and automatically assigned ONVIF ports are not part of a spec and are
// therefore never exported: exporting them would turn them into fixed ones on
// the next start. Faults injected at
// run time are not exported either; only the scenarios of the specs are.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
)

// maxBodyBytes limits the size of request bodies.
const maxBodyBytes = 4 << 20

// shutdownTimeout bounds how long Close waits for in-flight requests.
const shutdownTimeout = 5 * time.Second

// Options configures a [Server].
type Options struct {
	// Config is the loaded configuration. It provides the defaults and
	// sources new cameras are resolved against, and the non-camera sections
	// of the exported configuration. The server does not modify it.
	Config *config.Config
	// Manager owns the cameras.
	Manager *camera.Manager
	// Version is reported by GET /api/v1/status.
	Version string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
}

// Server is the Control API. It is an http.Handler; Start and Close run it
// on a listener of its own.
type Server struct {
	cfg     *config.Config
	mgr     *camera.Manager
	version string
	log     *slog.Logger
	now     func() time.Time
	started time.Time
	mux     *http.ServeMux

	// mu serializes adding and removing cameras (so that numbering and
	// conflict checks see a stable set) and guards specs.
	mu    sync.Mutex
	specs map[string]config.CameraSpec

	srv  *http.Server
	done chan struct{}
}

// New returns a server for the cameras of o.Manager. The cameras of
// o.Config.Cameras that the manager is already running are recorded with
// their specs from the configuration file.
func New(o Options) *Server {
	s := &Server{
		cfg:     o.Config,
		mgr:     o.Manager,
		version: o.Version,
		log:     o.Logger,
		now:     o.Now,
		specs:   make(map[string]config.CameraSpec),
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.started = s.now()
	for _, spec := range s.cfg.Cameras {
		names, err := config.ExpandNames(spec)
		if err != nil {
			continue // cannot happen for a configuration that resolved
		}
		specs, err := s.cfg.ExpandSpec(spec, names)
		if err != nil {
			continue // likewise
		}
		for _, one := range specs {
			s.specs[one.Name] = one
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/cameras", s.handleList)
	mux.HandleFunc("POST /api/v1/cameras", s.handleAdd)
	mux.HandleFunc("DELETE /api/v1/cameras", s.handleRemoveMatch)
	mux.HandleFunc("GET /api/v1/cameras/{name}", s.handleGet)
	mux.HandleFunc("DELETE /api/v1/cameras/{name}", s.handleRemove)
	mux.HandleFunc("PUT /api/v1/cameras/{name}/fault", s.handleInjectFault)
	mux.HandleFunc("DELETE /api/v1/cameras/{name}/fault", s.handleClearFault)
	mux.HandleFunc("GET /api/v1/config", s.handleConfig)
	s.mux = mux
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Start listens on addr (host:port) and serves the API in the background.
// It returns the address actually listened on.
func (s *Server) Start(addr string) (net.Addr, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("api: %w", err)
	}
	s.srv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("api server stopped", "err", err)
		}
	}()
	return ln.Addr(), nil
}

// Close stops a server started with Start, waiting a few seconds for
// in-flight requests. It does nothing if the server was not started.
func (s *Server) Close() {
	if s.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		_ = s.srv.Close() // in-flight requests did not finish in time
	}
	<-s.done
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	st := Status{
		Version:       s.version,
		Mode:          s.cfg.Network.Mode,
		API:           s.cfg.API.Listen,
		StartedAt:     s.started,
		UptimeSeconds: now.Sub(s.started).Seconds(),
		Cameras:       s.cameras(r),
	}
	st.Summary.Cameras = len(st.Cameras)
	for _, c := range st.Cameras {
		if c.State == string(camera.StateRunning) {
			st.Summary.Running++
		}
		if c.State == StateFaulted {
			st.Summary.Faulted++
		}
		st.Summary.Sessions += c.Clients
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, CameraList{Cameras: s.cameras(r)})
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	cam, ok := s.lookup(w, r)
	if !ok {
		return
	}
	cfg := cam.Config()
	d := CameraDetail{
		Camera: cameraInfo(cam, requestHost(r)),
		Auth:   Auth{Enabled: cfg.Auth.Enabled, User: cfg.Auth.User, Password: cfg.Auth.Password},
		Device: Device{
			Manufacturer: cfg.Device.Manufacturer,
			Model:        cfg.Device.Model,
			Firmware:     cfg.Device.Firmware,
			Serial:       cfg.Device.Serial,
			HardwareID:   cfg.Device.HardwareID,
		},
	}
	if info := cam.Info(); !info.Scenario.IsEmpty() {
		d.Scenario = &Scenario{StartedAt: info.ScenarioStart, Schedule: info.Scenario}
	}
	switch {
	case s.cfg.Network.Mode == config.ModeIP:
		d.IP = cam.Endpoint().Host // fixed or allocated from the pool
	case cfg.IP.IsValid():
		d.IP = cfg.IP.String() // configured, but only used in ip mode
	}
	writeJSON(w, http.StatusOK, d)
}

// handleAdd adds cameras. The body is an array of camera elements in the
// format of the configuration file (JSON, or YAML since JSON is a subset).
// A spec with count continues the numbering after the existing cameras of
// that prefix (gate-11..20 after gate-01..10). The request is all or
// nothing: every camera is resolved and checked first, and cameras already
// started are removed again if a later one fails to start.
func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request) {
	var specs []config.CameraSpec
	if !readBody(w, r, &specs) {
		return
	}
	if len(specs) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("no cameras given"))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	planned, code, err := s.plan(specs)
	if err != nil {
		writeError(w, code, err)
		return
	}

	added := make([]*camera.Camera, 0, len(planned))
	for _, p := range planned {
		cam, err := s.mgr.Add(p.resolved)
		if err != nil {
			for _, c := range added {
				_ = s.mgr.Remove(c.Name()) // undo; cannot fail while mu is held
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		added = append(added, cam)
	}
	host := requestHost(r)
	out := CameraList{Cameras: make([]Camera, 0, len(added))}
	for i, cam := range added {
		s.specs[cam.Name()] = planned[i].spec
		out.Cameras = append(out.Cameras, cameraInfo(cam, host))
	}
	writeJSON(w, http.StatusCreated, out)
}

type plannedCamera struct {
	spec     config.CameraSpec
	resolved config.ResolvedCamera
}

// plan expands and resolves specs against the running cameras. It returns
// the HTTP status for the error: 409 when the only problems are names,
// addresses or ports already in use (or no free port left), 400 otherwise. s.mu must be held.
func (s *Server) plan(specs []config.CameraSpec) ([]plannedCamera, int, error) {
	running := s.mgr.List()
	names := make([]string, 0, len(running))
	taken := make(map[string]bool, len(running))
	all := make([]config.ResolvedCamera, 0, len(running))
	for _, c := range running {
		names = append(names, c.Name())
		taken[c.Name()] = true
		all = append(all, c.Config())
	}

	var (
		planned  []plannedCamera
		errs     []error
		invalid  bool
		conflict bool
	)
	for i, spec := range specs {
		var expanded []string
		var err error
		switch {
		case spec.Count != nil && *spec.Count > 1 && spec.IP != "":
			err = errors.New("ip cannot be combined with count > 1")
		case spec.Count == nil:
			err = config.ValidateName(spec.Name)
			expanded = []string{spec.Name}
		default:
			expanded, err = config.NextNames(names, spec.Name, *spec.Count)
		}
		var perCamera []config.CameraSpec
		if err == nil {
			perCamera, err = s.cfg.ExpandSpec(spec, expanded)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cameras[%d]: %w", i, err))
			invalid = true
			continue
		}
		for _, one := range perCamera {
			n := one.Name
			if taken[n] {
				errs = append(errs, fmt.Errorf("cameras[%d]: camera %q: %w", i, n, config.ErrDuplicateName))
				conflict = true
				continue
			}
			res, err := s.cfg.ResolveCamera(n, one)
			if err != nil {
				errs = append(errs, fmt.Errorf("cameras[%d]: %w", i, err))
				invalid = true
				continue
			}
			taken[n] = true
			names = append(names, n)
			all = append(all, res)
			planned = append(planned, plannedCamera{spec: one, resolved: res})
		}
	}
	if len(errs) == 0 {
		// Names are unique by construction; this catches duplicate IPs and
		// ONVIF ports, then picks the ports of port mode among the free ones.
		err := s.cfg.ValidateCameras(all)
		if err == nil {
			err = s.cfg.AssignONVIFPorts(all)
		}
		if err != nil {
			errs = append(errs, err)
			conflict = true
		}
		for i := range planned {
			planned[i].resolved = all[len(running)+i]
		}
	}
	if err := errors.Join(errs...); err != nil {
		if invalid || !conflict {
			return nil, http.StatusBadRequest, err
		}
		return nil, http.StatusConflict, err
	}
	return planned, 0, nil
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.mgr.Remove(name); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, camera.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeError(w, code, err)
		return
	}
	delete(s.specs, name)
	writeJSON(w, http.StatusOK, Removed{Removed: []string{name}})
}

// handleRemoveMatch removes every camera whose name matches the glob in the
// match query parameter (path.Match syntax). Matching nothing is not an
// error; the response lists the removed cameras. If some cameras fail to be
// removed, the error response still lists the ones that were.
func (s *Server) handleRemoveMatch(w http.ResponseWriter, r *http.Request) {
	pattern := r.URL.Query().Get("match")
	if pattern == "" {
		writeError(w, http.StatusBadRequest, errors.New("query parameter match is required"))
		return
	}
	if _, err := path.Match(pattern, ""); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("match %q: %w", pattern, err))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Removed{Removed: []string{}}
	var errs []error
	for _, cam := range s.mgr.List() {
		if ok, _ := path.Match(pattern, cam.Name()); !ok {
			continue
		}
		if err := s.mgr.Remove(cam.Name()); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(s.specs, cam.Name())
		out.Removed = append(out.Removed, cam.Name())
	}
	if err := errors.Join(errs...); err != nil {
		// Report the cameras that are gone anyway.
		writeJSON(w, http.StatusInternalServerError, Error{Error: err.Error(), Removed: out.Removed})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleConfig returns the current state in the format of the configuration
// file (YAML): the loaded configuration with cameras replaced by one element
// per running camera, in the order they were added.
func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	out := *s.cfg
	out.Cameras = nil
	for _, cam := range s.mgr.List() {
		spec, ok := s.specs[cam.Name()]
		if !ok {
			spec = config.CameraSpec{Name: cam.Name()}
		}
		out.Cameras = append(out.Cameras, spec)
	}
	s.mu.Unlock()

	data, err := config.Marshal(out)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("encode config: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleInjectFault adds runtime faults to a camera. The body is a
// fault.Injection, e.g. {"loss": {"rate": 0.05}, "for": "30s"}. Each fault
// replaces a runtime fault of the same kind; others are kept. The response
// is the listing entry of the camera.
func (s *Server) handleInjectFault(w http.ResponseWriter, r *http.Request) {
	cam, ok := s.lookup(w, r)
	if !ok {
		return
	}
	var in fault.Injection
	if !readBody(w, r, &in) {
		return
	}
	if err := cam.InjectFault(in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.log.Info("fault injected", "camera", cam.Name(), "kinds", in.Kinds(), "for", in.For.D())
	writeJSON(w, http.StatusOK, cameraInfo(cam, requestHost(r)))
}

// handleClearFault removes the runtime faults of a camera. Faults of its
// scenario stay in effect.
func (s *Server) handleClearFault(w http.ResponseWriter, r *http.Request) {
	cam, ok := s.lookup(w, r)
	if !ok {
		return
	}
	cam.ClearFaults()
	s.log.Info("faults cleared", "camera", cam.Name())
	writeJSON(w, http.StatusOK, cameraInfo(cam, requestHost(r)))
}

// lookup returns the camera named in the path, or answers 404.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (*camera.Camera, bool) {
	name := r.PathValue("name")
	cam, ok := s.mgr.Get(name)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("camera %q: %w", name, camera.ErrNotFound))
	}
	return cam, ok
}

// readBody decodes the YAML (or JSON, a subset) body of r into v, rejecting
// unknown fields. If that fails, it answers the request and returns false.
func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if !allowedBodyType(r.Header.Get("Content-Type")) {
		writeError(w, http.StatusUnsupportedMediaType,
			errors.New("Content-Type must be application/json or application/yaml"))
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		code := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		writeError(w, code, fmt.Errorf("read body: %w", err))
		return false
	}
	if err := yaml.UnmarshalWithOptions(body, v, yaml.DisallowUnknownField()); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("parse body: %w", err))
		return false
	}
	return true
}

// cameras returns the listing entries of every camera.
func (s *Server) cameras(r *http.Request) []Camera {
	host := requestHost(r)
	list := s.mgr.List()
	out := make([]Camera, 0, len(list))
	for _, c := range list {
		out = append(out, cameraInfo(c, host))
	}
	return out
}

func cameraInfo(c *camera.Camera, host string) Camera {
	info := c.Info()
	addr := info.Endpoint.Host
	if addr == "" {
		addr = host
	}
	ep := info.Endpoint
	out := Camera{
		Name:    info.Name,
		State:   string(info.State),
		Source:  info.Source,
		Address: addr,
		RTSPURL: ep.RTSPURL(host),
		Clients: info.Sessions,
		Faults:  info.Faults,
	}
	if out.Faults == nil {
		out.Faults = []fault.Active{} // [] rather than null in JSON
	} else if info.State == camera.StateRunning {
		out.State = StateFaulted
	}
	if ep.HTTPPort != 0 {
		out.ONVIFURL = httpURL(addr, ep.HTTPPort, ep.ONVIFPath+"/device_service")
		out.ONVIFPort = ep.HTTPPort
		if ep.SnapshotPath != "" {
			out.SnapshotURL = httpURL(addr, ep.HTTPPort, ep.SnapshotPath)
		}
	}
	return out
}

// httpURL returns the http URL of path on host:port, leaving out port 80.
func httpURL(host string, port int, path string) string {
	if port == 80 {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return "http://" + host + path
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + path
}

// requestHost returns the host part of the request's Host header, used for
// endpoints without an advertised host (design 4.3).
func requestHost(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		return h
	}
	if h := strings.Trim(r.Host, "[]"); h != "" {
		return h
	}
	return "localhost"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v) // the client went away
}

// allowedBodyType reports whether a POST body of media type ct is accepted.
// Only types that browsers cannot send cross-origin without a CORS preflight
// are allowed, so a web page cannot add cameras (CSRF): text/plain, forms and
// a missing Content-Type are rejected.
func allowedBodyType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch mt {
	case "application/json", "application/yaml", "application/x-yaml", "text/yaml":
		return true
	}
	return false
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, Error{Error: err.Error()})
}
