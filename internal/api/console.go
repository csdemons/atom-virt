package api

import (
	"net"
	"net/http"
	"strconv"
	"time"
)

// handleConsoleWS proxies the VM's VNC stream over a websocket, so the browser
// can show a console without an external websockify and without exposing the
// VNC port beyond loopback.
func (s *Server) handleConsoleWS(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if d.Console == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "vm %s is not running", name)
		return
	}

	// Dial before the upgrade: after hijacking the connection there is no way
	// to send an HTTP error the browser can read.
	upstream, err := net.DialTimeout("tcp",
		net.JoinHostPort(d.Console.Host, strconv.Itoa(d.Console.Port)), 5*time.Second)
	if err != nil {
		s.failf(w, http.StatusBadGateway, "upstream", "cannot reach vnc: %v", err)
		return
	}
	defer upstream.Close()

	conn, rw, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer conn.Close()

	proxyWS(conn, rw, upstream)
}
