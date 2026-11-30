package api

import (
	"net/http"

	"atom-virt/internal/auth"
)

// handlePasswordChange lets any signed-in user change their own password.
//
// The users API is administrator-only, which used to mean a viewer could never
// change their own password - the pilot had to do it through the API by hand.
// This endpoint checks the old password and changes only the caller's own record.
func (s *Server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	me := PrincipalFrom(r.Context())
	if me.Name == "" || me.Name == "anonymous" || me.Name == "token" {
		s.failf(w, http.StatusBadRequest, "invalid",
			"пароль меняется у учётной записи: войдите по логину, а не по токену")
		return
	}
	user, ok := s.st.GetUser(me.Name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "учётная запись %s не найдена", me.Name)
		return
	}
	if !auth.VerifyPassword(req.Old, user.Salt, user.Hash) {
		s.failf(w, http.StatusForbidden, "forbidden", "текущий пароль неверен")
		return
	}
	if len(req.New) < 8 {
		s.failf(w, http.StatusBadRequest, "invalid", "новый пароль короче восьми символов")
		return
	}
	salt, hash, err := auth.HashPassword(req.New)
	if err != nil {
		s.fail(w, err)
		return
	}
	user.Salt, user.Hash = salt, hash
	if err := s.st.PutUser(user); err != nil {
		s.fail(w, err)
		return
	}
	// Every session of the account is closed, including this one: the caller
	// signs in again with the new password, which proves it was written down.
	s.sessions.DeleteUser(me.Name)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"changed": true,
		"user":    me.Name,
		"message": "пароль изменён; войдите заново",
	})
}
