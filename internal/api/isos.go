package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"atom-virt/internal/store"
)

// maxISOBytes caps one upload. Installation images are large, but not endless:
// a runaway request must not fill the host's root filesystem.
const maxISOBytes = int64(16) << 30 // 16 GiB

// isoNameRE keeps library names safe for a URL and for a file name.
var isoNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// isosDir is where uploaded images live.
func (s *Server) isosDir() string {
	return filepath.Join(s.cfg.DataDir, "isos")
}

// resolveISO turns a library name into a path. A value with a slash is treated
// as a host path, exactly as before the library existed, so old requests and
// templates keep working.
func (s *Server) resolveISO(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "/") {
		return name
	}
	if iso, ok := s.st.GetISO(name); ok {
		return iso.Path
	}
	return name
}

// isoInUse reports whether a library image is attached to some machine. The ISO
// lives in the domain XML, not in the metadata, so the answer comes from libvirt.
func (s *Server) isoInUse(ctx context.Context, name string) (string, bool) {
	for _, vm := range s.st.ListVMs() {
		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			continue
		}
		if filepath.Base(d.ISO) == name {
			return vm.Name, true
		}
	}
	return "", false
}

// handleISOs serves the media library: listing, upload and removal.
func (s *Server) handleISOs(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 1 {
		switch r.Method {
		case http.MethodGet:
			list := s.st.ListISOs()
			out := make([]map[string]interface{}, 0, len(list))
			for _, iso := range list {
				out = append(out, map[string]interface{}{
					"name":        iso.Name,
					"size":        iso.Size,
					"sha256":      iso.SHA256,
					"path":        iso.Path,
					"uploaded_at": iso.UploadedAt,
					"uploaded_by": iso.UploadedBy,
				})
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"isos": out})
		case http.MethodPost:
			s.uploadISO(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
		return
	}
	if len(seg) == 2 {
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.deleteISO(w, r, seg[1])
		return
	}
	writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
}

// uploadISO streams a multipart part straight to disk.
//
// The file never sits in memory: an ISO can be many gigabytes. The checksum is
// computed while writing, and a mismatch deletes the temporary file, so a broken
// upload never becomes a library entry.
func (s *Server) uploadISO(w http.ResponseWriter, r *http.Request) {
	if err := os.MkdirAll(s.isosDir(), 0o755); err != nil {
		s.fail(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxISOBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		s.failf(w, http.StatusBadRequest, "invalid", "нужен multipart/form-data с полем file: %v", err)
		return
	}

	var (
		saved   store.ISO
		tmpPath string
	)
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			s.failf(w, http.StatusBadRequest, "invalid", "чтение формы: %v", partErr)
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		if tmpPath != "" {
			_ = part.Close()
			s.failf(w, http.StatusBadRequest, "invalid", "в запросе больше одного файла")
			return
		}

		name := sanitizeISOName(part.FileName())
		if !isoNameRE.MatchString(name) {
			_ = part.Close()
			s.failf(w, http.StatusBadRequest, "invalid",
				"имя файла: латинские буквы, цифры, точка, дефис и подчёркивание")
			return
		}
		if _, exists := s.st.GetISO(name); exists {
			_ = part.Close()
			s.failf(w, http.StatusConflict, "already_exists",
				"образ %s уже есть в библиотеке: удалите его или загрузите под другим именем", name)
			return
		}
		finalPath := filepath.Join(s.isosDir(), name)
		if _, statErr := os.Stat(finalPath); statErr == nil {
			_ = part.Close()
			s.failf(w, http.StatusConflict, "already_exists", "файл %s уже существует", finalPath)
			return
		}

		tmp, createErr := os.CreateTemp(s.isosDir(), ".upload-*")
		if createErr != nil {
			_ = part.Close()
			s.fail(w, createErr)
			return
		}
		tmpPath = tmp.Name()
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), part)
		closeErr := tmp.Close()
		_ = part.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			s.failf(w, http.StatusBadRequest, "invalid", "загрузка прервана: %v", copyErr)
			return
		}
		if closeErr != nil {
			_ = os.Remove(tmpPath)
			s.fail(w, closeErr)
			return
		}
		if written == 0 {
			_ = os.Remove(tmpPath)
			s.failf(w, http.StatusBadRequest, "invalid", "файл пустой")
			return
		}

		sum := hex.EncodeToString(hasher.Sum(nil))
		// An optional checksum from the client proves the bytes arrived intact.
		if want := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256"))); want != "" && want != sum {
			_ = os.Remove(tmpPath)
			s.failf(w, http.StatusBadRequest, "invalid",
				"контрольная сумма не совпала: получено %s, ожидалось %s", sum, want)
			return
		}
		if renameErr := os.Rename(tmpPath, finalPath); renameErr != nil {
			_ = os.Remove(tmpPath)
			s.fail(w, renameErr)
			return
		}
		_ = os.Chmod(finalPath, 0o644)

		saved = store.ISO{
			Name:       name,
			Path:       finalPath,
			Size:       written,
			SHA256:     sum,
			UploadedAt: time.Now().UTC(),
			UploadedBy: PrincipalFrom(r.Context()).Name,
		}
	}

	if tmpPath == "" {
		s.failf(w, http.StatusBadRequest, "invalid", "в запросе нет файла: ожидается поле file")
		return
	}
	if err := s.st.PutISO(saved); err != nil {
		_ = os.Remove(saved.Path)
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"name":   saved.Name,
		"path":   saved.Path,
		"size":   saved.Size,
		"sha256": saved.SHA256,
	})
}

// deleteISO removes an image from the library and from disk.
func (s *Server) deleteISO(w http.ResponseWriter, r *http.Request, name string) {
	if !isoNameRE.MatchString(name) {
		s.failf(w, http.StatusBadRequest, "invalid", "недопустимое имя образа")
		return
	}
	iso, ok := s.st.GetISO(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "образ %s не найден", name)
		return
	}
	// A machine that boots from this image must not lose it underneath.
	if vm, used := s.isoInUse(r.Context(), name); used {
		s.failf(w, http.StatusConflict, "invalid_state",
			"образ подключён к машине %s: сначала отсоедините его", vm)
		return
	}
	if err := os.Remove(iso.Path); err != nil && !os.IsNotExist(err) {
		s.fail(w, err)
		return
	}
	if err := s.st.DeleteISO(name); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sanitizeISOName keeps only the base name and normalises the extension.
func sanitizeISOName(raw string) string {
	name := filepath.Base(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")))
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '.', r == '-', r == '_':
			return r
		}
		return '-'
	}, name)
	return name
}

// ensure multipart stays imported even if the reader path changes.
var _ = multipart.ErrMessageTooLarge

// isoSummary formats an entry for logs.
func isoSummary(iso store.ISO) string {
	return fmt.Sprintf("%s (%d MiB)", iso.Name, iso.Size>>20)
}
