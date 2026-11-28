// Package helper is the narrow privileged service Atom Virt talks to.
//
// The control plane itself runs unprivileged. Two things it cannot do on its
// own: write into libvirt's root-owned NVRAM/TPM directories, and attach an
// iSCSI LUN (iscsiadm + mount). Both are exposed here as a fixed list of
// operations with validated paths - not as a shell.
package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Op is one permitted operation.
type Op string

const (
	OpCopyFile    Op = "copy_file"    // NVRAM file into libvirt's tree
	OpCopyDir     Op = "copy_dir"     // swtpm state directory
	OpISCSIAttach Op = "iscsi_attach" // discovery, login, mount
	OpISCSIDetach Op = "iscsi_detach" // umount, logout
)

// Request is one call to the helper.
type Request struct {
	Op     Op     `json:"op"`
	Src    string `json:"src,omitempty"`
	Dst    string `json:"dst,omitempty"`
	Portal string `json:"portal,omitempty"`
	Target string `json:"target,omitempty"`
	LUN    int    `json:"lun,omitempty"`
	Device string `json:"device,omitempty"`
	Mount  string `json:"mount,omitempty"`
}

// Response is the helper's answer.
type Response struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Runner runs a command; iscsiadm and mount are the only ones needed.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ErrForbidden means the request asked for a path outside the allowed roots.
var ErrForbidden = errors.New("path outside the allowed roots")

// Server is the privileged side.
type Server struct {
	Run Runner
	// AllowedRoots bounds where the helper will write. Everything else is
	// refused before a single byte is copied.
	AllowedRoots []string
	// DeviceWait bounds how long an attach waits for udev to publish the LUN.
	DeviceWait time.Duration
}

// DefaultRoots are the only places the helper writes.
func DefaultRoots() []string {
	return []string{
		"/var/lib/libvirt/qemu/nvram",
		"/var/lib/libvirt/swtpm",
	}
}

// Handle performs one operation after validating it.
func (s *Server) Handle(ctx context.Context, req Request) error {
	switch req.Op {
	case OpCopyFile:
		if err := s.checkDst(req.Dst); err != nil {
			return err
		}
		return s.copyFile(req.Src, req.Dst)
	case OpCopyDir:
		if err := s.checkDst(req.Dst); err != nil {
			return err
		}
		return s.copyDir(req.Src, req.Dst)
	case OpISCSIAttach:
		return s.iscsiAttach(ctx, req)
	case OpISCSIDetach:
		return s.iscsiDetach(ctx, req)
	default:
		return fmt.Errorf("operation %q is not allowed", req.Op)
	}
}

// checkDst keeps writes inside the configured roots.
//
// Paths are compared in slash form with the path package: the helper only runs
// on Linux, but the tests do not, and filepath.IsAbs would reject /var/... on
// Windows.
func (s *Server) checkDst(dst string) error {
	clean := slashPath(dst)
	if !isAbsPath(clean) {
		return ErrForbidden
	}
	roots := s.AllowedRoots
	if len(roots) == 0 {
		roots = DefaultRoots()
	}
	for _, root := range roots {
		base := slashPath(root)
		if clean == base {
			continue // the directory itself is not a file target
		}
		if strings.HasPrefix(clean, base+"/") {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrForbidden, dst)
}

// slashPath normalises a Windows or POSIX path for comparison.
func slashPath(p string) string {
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

// isAbsPath accepts both POSIX roots and Windows drive roots, so the tests can
// use temporary directories on any platform.
func isAbsPath(p string) bool {
	if path.IsAbs(p) {
		return true
	}
	return len(p) > 2 && p[1] == ':' && p[2] == '/'
}

func (s *Server) copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (s *Server) copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return s.copyFile(path, filepath.Join(dst, rel))
	})
}

// iscsiAttach logs in to the target, waits for the by-path link and mounts it.
func (s *Server) iscsiAttach(ctx context.Context, req Request) error {
	if req.Mount == "" {
		return fmt.Errorf("mount point is required")
	}
	portal := req.Portal
	device := byPath(portal, req.Target, req.LUN)

	if out, err := s.Run.Run(ctx, "iscsiadm", "-m", "discovery", "-t", "sendtargets", "-p", portal); err != nil {
		if !strings.Contains(strings.ToLower(string(out)), "already") {
			return fmt.Errorf("iscsi discovery: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := s.Run.Run(ctx, "iscsiadm", "-m", "node", "-T", req.Target, "-p", portal, "--login"); err != nil {
		if !strings.Contains(strings.ToLower(string(out)), "already") {
			return fmt.Errorf("iscsi login: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}

	wait := s.DeviceWait
	if wait <= 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		if _, err := os.Stat(device); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("device %s did not appear", device)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	if err := os.MkdirAll(req.Mount, 0o755); err != nil {
		return err
	}
	if out, err := s.Run.Run(ctx, "mount", device, req.Mount); err != nil {
		if !strings.Contains(strings.ToLower(string(out)), "already mounted") {
			return fmt.Errorf("mount %s: %v: %s", device, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (s *Server) iscsiDetach(ctx context.Context, req Request) error {
	if req.Mount != "" {
		if out, err := s.Run.Run(ctx, "umount", req.Mount); err != nil {
			if !strings.Contains(strings.ToLower(string(out)), "not mounted") {
				return fmt.Errorf("umount %s: %v: %s", req.Mount, err, strings.TrimSpace(string(out)))
			}
		}
	}
	if req.Portal != "" && req.Target != "" {
		if out, err := s.Run.Run(ctx, "iscsiadm", "-m", "node", "-T", req.Target,
			"-p", req.Portal, "--logout"); err != nil {
			if !strings.Contains(strings.ToLower(string(out)), "no records") {
				return fmt.Errorf("iscsi logout: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

func byPath(portal, target string, lun int) string {
	host, port := portal, "3260"
	if h, p, err := net.SplitHostPort(portal); err == nil {
		host, port = h, p
	}
	return fmt.Sprintf("/dev/disk/by-path/ip-%s:%s-iscsi-%s-lun-%d", host, port, target, lun)
}

// ServeHTTP decodes one request and answers with a JSON result.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	var req Request
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeResponse(w, Response{Error: "bad request: " + err.Error()})
		return
	}
	if err := s.Handle(ctx, req); err != nil {
		writeResponse(w, Response{Error: err.Error()})
		return
	}
	writeResponse(w, Response{OK: true})
}

func writeResponse(w http.ResponseWriter, resp Response) {
	w.Header().Set("Content-Type", "application/json")
	if !resp.OK {
		w.WriteHeader(http.StatusBadRequest)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// Serve listens on a unix socket until the context is cancelled.
func Serve(ctx context.Context, socket string, srv *Server, group int) error {
	_ = os.Remove(socket)
	if err := os.MkdirAll(filepath.Dir(socket), 0o755); err != nil {
		return err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	// Only the panel's group may talk to the helper.
	if err := os.Chmod(socket, 0o660); err == nil && group >= 0 {
		_ = os.Chown(socket, 0, group)
	}

	server := &http.Server{Handler: srv}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Client is the unprivileged side.
type Client struct {
	Socket string
	HTTP   *http.Client
}

// NewClient builds a client for the socket.
func NewClient(socket string) *Client {
	return &Client{
		Socket: socket,
		HTTP: &http.Client{
			Timeout: 2 * time.Minute,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socket)
				},
			},
		},
	}
}

// Available reports whether the helper is listening.
func (c *Client) Available() bool {
	info, err := os.Stat(c.Socket)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// Call performs one operation through the helper.
func (c *Client) Call(ctx context.Context, req Request) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://helper/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return fmt.Errorf("helper: %w", err)
	}
	defer resp.Body.Close()

	var out Response
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return fmt.Errorf("helper: %w", err)
	}
	if !out.OK {
		return fmt.Errorf("helper: %s", out.Error)
	}
	return nil
}
