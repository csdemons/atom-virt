package api

import (
	"fmt"
	"net/http"
	"regexp"
	"time"

	"atom-virt/internal/auth"
	"atom-virt/internal/store"
)

var userNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// userView is the account as the API shows it: never with a hash.
type userView struct {
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Disabled  bool      `json:"disabled,omitempty"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func viewOf(u store.User) userView {
	return userView{
		Name:      u.Name,
		Role:      u.Role,
		Disabled:  u.Disabled,
		Source:    u.Source,
		CreatedAt: u.CreatedAt,
	}
}

func (s *Server) routeUsers(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleListUsers(w, r)
		case http.MethodPost:
			s.handleCreateUser(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		switch r.Method {
		case http.MethodPut:
			s.handleUpdateUser(w, r, seg[1])
		case http.MethodDelete:
			s.handleDeleteUser(w, r, seg[1])
		default:
			methodNotAllowed(w, "PUT, DELETE")
		}
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users := s.st.ListUsers()
	out := make([]userView, 0, len(users))
	for _, u := range users {
		out = append(out, viewOf(u))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"users": out})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		Role     string `json:"role"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if !userNameRE.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "имя пользователя: строчные латинские буквы, цифры, точка, дефис")
		return
	}
	role := auth.Role(req.Role)
	if !role.Valid() {
		s.failf(w, http.StatusBadRequest, "invalid", "роль должна быть admin, operator или viewer")
		return
	}
	if len(req.Password) < 8 {
		s.failf(w, http.StatusBadRequest, "invalid", "пароль короче 8 символов")
		return
	}
	if _, ok := s.st.GetUser(req.Name); ok {
		s.failf(w, http.StatusConflict, "conflict", "пользователь %s уже существует", req.Name)
		return
	}

	salt, hash, err := auth.HashPassword(req.Password)
	if err != nil {
		s.fail(w, err)
		return
	}
	u := store.User{
		Name:      req.Name,
		Role:      string(role),
		Salt:      salt,
		Hash:      hash,
		Source:    "local",
		CreatedAt: time.Now().UTC(),
	}
	if err := s.st.PutUser(u); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewOf(u))
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		Role     string `json:"role"`
		Password string `json:"password"`
		Disabled *bool  `json:"disabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}

	u, ok := s.st.GetUser(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "пользователь %s не найден", name)
		return
	}

	losingAdmin := u.Role == string(auth.RoleAdmin) && !u.Disabled
	if req.Role != "" {
		role := auth.Role(req.Role)
		if !role.Valid() {
			s.failf(w, http.StatusBadRequest, "invalid", "роль должна быть admin, operator или viewer")
			return
		}
		if losingAdmin && role != auth.RoleAdmin && s.lastAdmin() {
			s.failf(w, http.StatusConflict, "conflict", "это последний администратор: сначала назначьте другого")
			return
		}
		u.Role = string(role)
	}
	if req.Disabled != nil {
		if *req.Disabled && losingAdmin && s.lastAdmin() {
			s.failf(w, http.StatusConflict, "conflict", "нельзя отключить последнего администратора")
			return
		}
		u.Disabled = *req.Disabled
	}
	if req.Password != "" {
		if len(req.Password) < 8 {
			s.failf(w, http.StatusBadRequest, "invalid", "пароль короче 8 символов")
			return
		}
		salt, hash, err := auth.HashPassword(req.Password)
		if err != nil {
			s.fail(w, err)
			return
		}
		u.Salt, u.Hash = salt, hash
		// A password change ends every session of that account.
		s.sessions.DeleteUser(u.Name)
	}

	if err := s.st.PutUser(u); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(u))
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request, name string) {
	u, ok := s.st.GetUser(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "пользователь %s не найден", name)
		return
	}
	if u.Role == string(auth.RoleAdmin) && s.lastAdmin() {
		s.failf(w, http.StatusConflict, "conflict", "нельзя удалить последнего администратора")
		return
	}
	if err := s.st.DeleteUser(name); err != nil {
		s.fail(w, err)
		return
	}
	s.sessions.DeleteUser(name)
	w.WriteHeader(http.StatusNoContent)
}

// lastAdmin reports whether the account being changed is the only enabled
// administrator left.
func (s *Server) lastAdmin() bool {
	count := 0
	for _, u := range s.st.ListUsers() {
		if u.Role == string(auth.RoleAdmin) && !u.Disabled {
			count++
		}
	}
	return count <= 1
}

// EnsureAdmin creates the first administrator on a fresh installation and
// returns its password once. The caller logs it; it is never stored in clear.
func (s *Server) EnsureAdmin() (string, string, error) {
	if len(s.st.ListUsers()) > 0 {
		return "", "", nil
	}
	password, err := auth.RandomPassword(16)
	if err != nil {
		return "", "", err
	}
	salt, hash, err := auth.HashPassword(password)
	if err != nil {
		return "", "", fmt.Errorf("hash: %w", err)
	}
	if err := s.st.PutUser(store.User{
		Name:      "admin",
		Role:      string(auth.RoleAdmin),
		Salt:      salt,
		Hash:      hash,
		Source:    "local",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return "", "", err
	}
	return "admin", password, nil
}
