// Package api is the REST layer of atom-virt: it exposes the hypervisor and the
// metadata store as a small, versioned HTTP API and serves the web UI.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"atom-virt/internal/auth"
	"atom-virt/internal/backup"
	"atom-virt/internal/helper"
	"atom-virt/internal/metrics"
	"atom-virt/internal/netcfg"
	"atom-virt/internal/storage"
	"atom-virt/internal/store"
	"atom-virt/internal/update"
	"atom-virt/internal/virt"
)

// Config is the control plane configuration.
type Config struct {
	NodeName        string
	DataDir         string
	BackupDir       string
	Token           string
	ShutdownTimeout time.Duration
	Version         string
	// UpdateRepo is the GitHub repository to check for releases ("owner/name").
	UpdateRepo string
	// Privileged says whether the process can change host networking: it needs
	// CAP_NET_ADMIN for `ip link add`, which the packaged unit deliberately
	// does not grant. Planning stays available either way.
	Privileged bool
	// PCIRoot is where the PCI inventory is read; empty means sysfs.
	PCIRoot string
}

// Deps are the collaborators a server needs. A struct keeps the constructor
// readable as the platform grows.
type Deps struct {
	Hypervisor virt.Backend
	Store      *store.Store
	Hub        *metrics.Hub
	Storage    *storage.Manager
	Net        *netcfg.Manager
	Backup     backup.Runner
	Directory  *auth.LDAP
	Update     *update.Client
	// Helper is the privileged service; nil means "not available".
	Helper *helper.Client
	// DatastoreWait is how long the boot sequence waits for a datastore; zero
	// keeps the default of two minutes.
	DatastoreWait time.Duration
	// TicketTTL shortens the one-time ticket lifetime in tests; zero keeps 30s.
	TicketTTL time.Duration
	// VerifyBootWait shortens the restore test in tests; zero keeps the default.
	VerifyBootWait time.Duration
	Web            fs.FS
}

// Server serves the UI, the REST API and Prometheus metrics.
type Server struct {
	cfg           Config
	hv            virt.Backend
	st            *store.Store
	hub           *metrics.Hub
	ds            *storage.Manager
	net           *netcfg.Manager
	backupRun     backup.Runner
	directory     *auth.LDAP
	updater       *update.Client
	updateRunner  update.Runner
	datastoreWait time.Duration
	sessions      *auth.SessionStore
	// verifyBootWait is how long a restored copy must stay running for the
	// verification to count as passed.
	verifyBootWait time.Duration
	jobs           *jobs
	tickets        *tickets
	helper         *helper.Client
	web            fs.FS
	started        time.Time
	reqs           int64
}

// New builds a server. It does not listen; that is the caller's job.
func New(cfg Config, d Deps) *Server {
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 60 * time.Second
	}
	runner := d.Backup
	if runner == nil {
		runner = storage.ExecHost{}
	}
	updater := d.Update
	if updater == nil && cfg.UpdateRepo != "" {
		updater = update.New(cfg.UpdateRepo)
	}

	bootWait := d.VerifyBootWait
	if bootWait == 0 {
		bootWait = defaultVerifyBootWait
	}
	return &Server{
		cfg:            cfg,
		hv:             d.Hypervisor,
		st:             d.Store,
		hub:            d.Hub,
		ds:             d.Storage,
		net:            d.Net,
		backupRun:      runner,
		directory:      d.Directory,
		updater:        updater,
		updateRunner:   runner,
		datastoreWait:  d.DatastoreWait,
		sessions:       auth.NewSessions(12 * time.Hour),
		verifyBootWait: bootWait,
		web:            d.Web,
		started:        time.Now(),
		jobs:           newJobs(),
		tickets:        newTickets(d.TicketTTL),
		helper:         d.Helper,
	}
}

// Handler returns the server as an http.Handler.
func (s *Server) Handler() http.Handler { return s }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt64(&s.reqs, 1)

	switch {
	case r.URL.Path == "/":
		s.serveIndex(w, r)
	case strings.HasPrefix(r.URL.Path, "/static/"):
		http.StripPrefix("/static/", http.FileServer(http.FS(s.web))).ServeHTTP(w, r)
	case r.URL.Path == "/metrics":
		s.handleMetrics(w, r)
	case r.URL.Path == "/healthz":
		s.handleHealth(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1"):
		// Login and health must work without a session; everything else needs
		// one, unless the deployment has no accounts and no token at all.
		if isPublicPath(r.URL.Path) {
			s.routeAPI(w, r)
			return
		}
		p, ok := s.principal(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="atom-virt"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "требуется вход или токен")
			return
		}
		s.routeAPI(w, r.WithContext(withPrincipal(r.Context(), p)))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(s.web, "index.html")
	if err != nil {
		http.Error(w, "web assets are missing from this build", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1"), "/")
	var seg []string
	if rest != "" {
		seg = strings.Split(rest, "/")
	}
	if len(seg) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}

	// One place decides who may write what: scattering checks across handlers
	// is how permissions end up missing on the one endpoint nobody tested.
	if cap := capabilityFor(r.Method, seg); cap != "" {
		if !PrincipalFrom(r.Context()).Role.Allows(cap) {
			writeError(w, http.StatusForbidden, "forbidden", "недостаточно прав для этой операции")
			return
		}
	}

	switch seg[0] {
	case "auth":
		s.routeAuth(w, r, seg)
	case "users":
		s.routeUsers(w, r, seg)
	case "health":
		s.handleHealth(w, r)
	case "host":
		s.routeHost(w, r, seg)
	case "portgroups":
		s.handlePortGroups(w, r, seg)
	case "isos":
		s.handleISOs(w, r, seg)
	case "instancetypes":
		s.handleInstanceTypes(w, r, seg)
	case "templates":
		s.routeTemplates(w, r, seg)
	case "vms":
		s.routeVMs(w, r, seg)
	case "networks":
		s.routeNetworks(w, r, seg)
	case "backups":
		s.routeBackups(w, r, seg)
	case "schedules":
		s.routeSchedules(w, r, seg)
	case "alerts":
		s.handleAlerts(w, r)
	case "update":
		if r.Method == http.MethodPost {
			s.handleUpdateApply(w, r)
			return
		}
		s.handleUpdateCheck(w, r)
	case "datastores":
		s.routeDatastores(w, r, seg)
	case "tasks":
		if len(seg) > 1 {
			s.routeTask(w, r, seg)
			return
		}
		s.handleTasks(w, r)
	case "stream":
		s.handleStream(w, r)
	case "metrics":
		if len(seg) == 2 && seg[1] == "live" {
			s.handleLiveMetrics(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// --- request context -------------------------------------------------------

type ctxKey int

const principalKey ctxKey = iota

// Principal is who is making the request.
type Principal struct {
	Name string
	Role auth.Role
}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// PrincipalFrom returns the principal stored in the request context.
func PrincipalFrom(ctx context.Context) Principal {
	if p, ok := ctx.Value(principalKey).(Principal); ok {
		return p
	}
	return Principal{}
}

// --- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, message string) {
	body := map[string]interface{}{
		"error": map[string]string{"code": kind, "message": message},
	}
	writeJSON(w, code, body)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	code, kind := statusFor(err)
	if code >= 500 {
		log.Printf("request failed: %v", err)
	}
	writeError(w, code, kind, err.Error())
}

func (s *Server) failf(w http.ResponseWriter, code int, kind, format string, args ...interface{}) {
	writeError(w, code, kind, fmt.Sprintf(format, args...))
}

func statusFor(err error) (int, string) {
	switch {
	case errors.Is(err, virt.ErrNotFound), errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, virt.ErrAlreadyExists):
		return http.StatusConflict, "conflict"
	case errors.Is(err, virt.ErrInvalidState):
		return http.StatusConflict, "invalid_state"
	case errors.Is(err, virt.ErrInvalid):
		return http.StatusBadRequest, "invalid"
	case errors.Is(err, virt.ErrUnsupported):
		return http.StatusNotImplemented, "unsupported"
	case errors.Is(err, storage.ErrInvalid):
		return http.StatusBadRequest, "invalid"
	case errors.Is(err, storage.ErrInUse):
		return http.StatusConflict, "conflict"
	case errors.Is(err, netcfg.ErrInvalid):
		return http.StatusBadRequest, "invalid"
	case errors.Is(err, netcfg.ErrBusy):
		return http.StatusConflict, "busy"
	case errors.Is(err, netcfg.ErrNotFound):
		return http.StatusNotFound, "not_found"
	default:
		return http.StatusInternalServerError, "internal"
	}
}

func decodeJSON(r *http.Request, dst interface{}) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", virt.ErrInvalid, err)
	}
	return nil
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method is not allowed here")
}

func (s *Server) startTask(r *http.Request, kind, target string) *store.Task {
	return s.startTaskAs(PrincipalFrom(r.Context()).Name, kind, target)
}

// startTaskAs is for work that has no request: the backup scheduler.
func (s *Server) startTaskAs(actor, kind, target string) *store.Task {
	t, err := s.st.StartTask(kind, target, actor)
	if err != nil {
		log.Printf("record task %s/%s: %v", kind, target, err)
		return &store.Task{}
	}
	return t
}

// stage records a step on a task, so a failure points at the stage instead of
// the whole operation.
func (s *Server) stage(t *store.Task, percent int, stage string) {
	if t == nil {
		return
	}
	_ = s.st.UpdateTask(t.ID, percent, stage)
}

func (s *Server) finishTask(t *store.Task, err error) {
	if t == nil || t.ID == "" {
		return
	}
	if ferr := s.st.FinishTask(t.ID, err); ferr != nil {
		log.Printf("finish task %s: %v", t.ID, ferr)
	}
}

// --- metrics ---------------------------------------------------------------

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	b.WriteString("# HELP atom-virt_vms Number of domains known to the hypervisor, by state.\n")
	b.WriteString("# TYPE atom-virt_vms gauge\n")

	counts := map[virt.State]int{}
	if doms, err := s.hv.List(r.Context()); err == nil {
		for _, d := range doms {
			counts[d.State]++
		}
	}
	for _, st := range []virt.State{
		virt.StateRunning, virt.StatePaused, virt.StateShutoff, virt.StateCrashed, virt.StateUnknown,
	} {
		fmt.Fprintf(&b, "atom-virt_vms{state=%q} %d\n", string(st), counts[st])
	}
	fmt.Fprintf(&b, "# TYPE atom-virt_http_requests_total counter\natom-virt_http_requests_total %d\n", atomic.LoadInt64(&s.reqs))
	fmt.Fprintf(&b, "# TYPE atom-virt_uptime_seconds gauge\natom-virt_uptime_seconds %d\n", int64(time.Since(s.started).Seconds()))

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
