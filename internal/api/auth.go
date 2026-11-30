package api

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"atom-virt/internal/auth"
)

// isPublicPath lists the endpoints that must answer without a session. Login
// obviously, and health so monitoring can tell a broken login from a dead
// process.
func isPublicPath(path string) bool {
	switch strings.TrimSuffix(path, "/") {
	case "/api/v1/auth/login", "/api/v1/health":
		return true
	}
	return false
}

// authRequired reports whether this installation has any account or token. If
// it has none, the API stays open - the same behaviour as before users existed,
// and the reason the bootstrap creates an admin on first start.
func (s *Server) authRequired() bool {
	if s.cfg.Token != "" {
		return true
	}
	if s.directory != nil && s.directory.Configured() {
		return true
	}
	return len(s.st.ListUsers()) > 0
}

// AuthEnabled reports whether the API requires credentials.
func (s *Server) AuthEnabled() bool { return s.authRequired() }

// requestToken returns the bearer token. Sockets use one-time tickets instead
// of a token in the query string: a token there leaks into proxy logs and
// browser history, and it stays valid.
func requestToken(r *http.Request) string {
	return auth.TokenFromHeader(r.Header.Get("Authorization"))
}

func (s *Server) principal(r *http.Request) (Principal, bool) {
	// A ticket is a one-shot credential for a socket. An invalid or already used
	// ticket is a failed login, not a reason to fall through to anonymous.
	if value := r.URL.Query().Get("ticket"); value != "" {
		if p, ok := s.tickets.Consume(value); ok {
			return p, true
		}
		return Principal{}, false
	}

	tok := requestToken(r)

	// The static token is for automation (scripts, monitoring) and always acts
	// as an administrator.
	if s.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.Token)) == 1 {
		return Principal{Name: "token", Role: auth.RoleAdmin}, true
	}
	if sess, ok := s.sessions.Get(tok); ok {
		return Principal{Name: sess.User, Role: sess.Role}, true
	}
	if !s.authRequired() {
		return Principal{Name: "anonymous", Role: auth.RoleAdmin}, true
	}
	return Principal{}, false
}

// capabilityFor maps a request to the write permission it needs. Reads need
// none: any authenticated user may look.
func capabilityFor(method string, seg []string) auth.Capability {
	if len(seg) == 0 {
		return ""
	}
	// Accounts are administrivia, including reading them.
	if seg[0] == "users" {
		return auth.CapUsers
	}
	// The console is control, not sight. It is a GET, but a VNC session is
	// keyboard and mouse on the guest, so it must not ride on read access.
	if len(seg) >= 3 && seg[0] == "vms" && seg[2] == "console" {
		return auth.CapConsole
	}
	// Power actions are their own permission: a delegated operator may restart a
	// machine without being allowed to change its hardware or delete it.
	if len(seg) >= 3 && seg[0] == "vms" {
		switch seg[2] {
		case "start", "stop", "shutdown", "reboot":
			return auth.CapPower
		}
	}
	if method == http.MethodGet || method == http.MethodHead {
		return ""
	}
	// Destroying things is a separate permission from changing them.
	if method == http.MethodDelete {
		return auth.CapDelete
	}
	switch seg[0] {
	case "vms":
		return auth.CapVMs
	case "backups", "schedules", "datastores", "isos":
		return auth.CapStorage
	case "templates":
		return auth.CapTemplates
	case "networks":
		return auth.CapNetworks
	case "host":
		return auth.CapHostNet
	}
	return ""
}

// --- handlers ---------------------------------------------------------------

func (s *Server) routeAuth(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) != 2 {
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	switch seg[1] {
	case "login":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleLogin(w, r)
	case "logout":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleLogout(w, r)
	case "password":
		s.handlePasswordChange(w, r)
	case "ticket":
		s.handleTicket(w, r)
	case "me":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		s.handleMe(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}

	name, role, ok := "", auth.Role(""), false

	// A local account always wins: if it exists, the directory is not consulted
	// for that name, so an LDAP account cannot shadow a local administrator.
	if user, found := s.st.GetUser(req.Username); found {
		if !user.Disabled && auth.VerifyPassword(req.Password, user.Salt, user.Hash) {
			name, role, ok = user.Name, auth.Role(user.Role), true
		}
	} else if s.directory != nil && s.directory.Configured() {
		if dirRole, err := s.directory.Authenticate(r.Context(), req.Username, req.Password); err == nil {
			name, role, ok = req.Username, dirRole, true
		}
	}

	if !ok {
		// A small delay makes a password-guessing loop noticeably slower without
		// annoying a person who mistyped once.
		time.Sleep(300 * time.Millisecond)
		writeError(w, http.StatusUnauthorized, "unauthorized", "неверный пользователь или пароль")
		return
	}

	sess, err := s.sessions.Create(name, role)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"token":   sess.Token,
		"expires": sess.Expires,
		"user":    map[string]string{"name": name, "role": string(role)},
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.sessions.Delete(requestToken(r))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p := PrincipalFrom(r.Context())
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"name":          p.Name,
		"role":          string(p.Role),
		"auth_required": s.authRequired(),
	})
}
