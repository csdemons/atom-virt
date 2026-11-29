package api

import (
	"net/http"
	"regexp"
	"strings"

	"atom-virt/internal/store"
)

// instanceTypeRE keeps names usable in a URL and readable in a config.
var instanceTypeRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// handleInstanceTypes serves the size catalog: a name and a shape, independent
// of the image. Creating a machine with "instance_type" copies the shape.
func (s *Server) handleInstanceTypes(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 1 {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]interface{}{"instance_types": s.st.ListInstanceTypes()})
		case http.MethodPost:
			s.createInstanceType(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
		return
	}
	if len(seg) == 2 {
		switch r.Method {
		case http.MethodGet:
			t, ok := s.st.GetInstanceType(seg[1])
			if !ok {
				s.failf(w, http.StatusNotFound, "not_found", "тип %s не найден", seg[1])
				return
			}
			writeJSON(w, http.StatusOK, t)
		case http.MethodDelete:
			if err := s.st.DeleteInstanceType(seg[1]); err != nil {
				s.fail(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			methodNotAllowed(w, "GET, DELETE")
		}
		return
	}
	writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
}

func (s *Server) createInstanceType(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		VCPUs       int    `json:"vcpus"`
		MemoryMiB   int    `json:"memory_mib"`
		Description string `json:"description"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	req.Name = strings.ToLower(strings.TrimSpace(req.Name))
	if !instanceTypeRE.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid",
			"имя типа: строчные латинские буквы, цифры и дефис, до 32 символов")
		return
	}
	if req.VCPUs <= 0 || req.MemoryMiB < 128 {
		s.failf(w, http.StatusBadRequest, "invalid", "нужны vCPU > 0 и память не меньше 128 МиБ")
		return
	}
	t := store.InstanceType{
		Name:        req.Name,
		VCPUs:       req.VCPUs,
		MemoryMiB:   req.MemoryMiB,
		Description: req.Description,
	}
	if err := s.st.PutInstanceType(t); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}
