package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"atom-virt/internal/backup"
	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

const (
	minEvery = time.Hour
	maxEvery = 30 * 24 * time.Hour
	maxKeep  = 1000
)

var weekdayNames = map[string]time.Weekday{
	"mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday, "sun": time.Sunday,
}

func (s *Server) routeSchedules(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleListSchedules(w, r)
		case http.MethodPost:
			s.handleCreateSchedule(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		switch r.Method {
		case http.MethodPut:
			s.handleUpdateSchedule(w, r, seg[1])
		case http.MethodDelete:
			s.handleDeleteSchedule(w, r, seg[1])
		default:
			methodNotAllowed(w, "PUT, DELETE")
		}
	case 3:
		if seg[2] != "run" {
			writeError(w, http.StatusNotFound, "not_found", "unknown schedule action")
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleRunSchedule(w, r, seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

type scheduleRequest struct {
	Name    string   `json:"name"`
	VMs     []string `json:"vms"`
	Every   string   `json:"every"`
	At      string   `json:"at"`
	Days    []string `json:"days"`
	Keep    int      `json:"keep"`
	Verify  *bool    `json:"verify"`
	Enabled *bool    `json:"enabled"`
}

func (s *Server) decodeSchedule(w http.ResponseWriter, r *http.Request, existing store.Schedule) (store.Schedule, bool) {
	var req scheduleRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return store.Schedule{}, false
	}

	sch := existing
	sch.Name = req.Name
	sch.VMs = req.VMs
	sch.Every = req.Every
	sch.At = req.At
	sch.Days = req.Days
	sch.Keep = req.Keep
	if req.Verify != nil {
		sch.Verify = *req.Verify
	}
	if req.Enabled != nil {
		sch.Enabled = *req.Enabled
	} else if existing.ID == "" {
		sch.Enabled = true
	}
	if err := validateSchedule(sch); err != nil {
		s.fail(w, err)
		return store.Schedule{}, false
	}

	next, err := nextRun(sch, time.Now())
	if err != nil {
		s.fail(w, err)
		return store.Schedule{}, false
	}
	sch.NextRun = &next
	return sch, true
}

func validateSchedule(sch store.Schedule) error {
	if len(sch.VMs) == 0 {
		return fmt.Errorf("%w: укажите машины или \"*\"", virt.ErrInvalid)
	}
	switch {
	case sch.Every == "" && sch.At == "":
		return fmt.Errorf("%w: задайте интервал (every) или время (at)", virt.ErrInvalid)
	case sch.Every != "" && sch.At != "":
		return fmt.Errorf("%w: выберите что-то одно — интервал или время суток", virt.ErrInvalid)
	}

	if sch.Every != "" {
		every, err := time.ParseDuration(sch.Every)
		if err != nil {
			return fmt.Errorf("%w: интервал: %v", virt.ErrInvalid, err)
		}
		if every < minEvery || every > maxEvery {
			return fmt.Errorf("%w: интервал от 1h до 720h", virt.ErrInvalid)
		}
		if len(sch.Days) > 0 {
			return fmt.Errorf("%w: дни недели работают только со временем (at)", virt.ErrInvalid)
		}
	}

	if sch.At != "" {
		if _, err := time.Parse("15:04", sch.At); err != nil {
			return fmt.Errorf("%w: время в формате HH:MM", virt.ErrInvalid)
		}
		for _, day := range sch.Days {
			if _, ok := weekdayNames[strings.ToLower(day)]; !ok {
				return fmt.Errorf("%w: день %q; допустимо mon..sun", virt.ErrInvalid, day)
			}
		}
	}

	if sch.Keep < 0 || sch.Keep > maxKeep {
		return fmt.Errorf("%w: keep от 0 до %d", virt.ErrInvalid, maxKeep)
	}
	return nil
}

// nextRun computes the first launch strictly after now.
func nextRun(sch store.Schedule, now time.Time) (time.Time, error) {
	if sch.At != "" {
		hh, mm, err := parseClock(sch.At)
		if err != nil {
			return time.Time{}, err
		}
		days := make(map[time.Weekday]bool, len(sch.Days))
		for _, day := range sch.Days {
			days[weekdayNames[strings.ToLower(day)]] = true
		}
		return nextAt(now, hh, mm, days), nil
	}

	every, err := time.ParseDuration(sch.Every)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: интервал: %v", virt.ErrInvalid, err)
	}
	return now.Add(every), nil
}

func parseClock(at string) (hour, minute int, err error) {
	parsed, err := time.Parse("15:04", at)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: время в формате HH:MM", virt.ErrInvalid)
	}
	return parsed.Hour(), parsed.Minute(), nil
}

// nextAt returns the next occurrence of hour:minute on an allowed weekday,
// strictly after now, in the server's local time zone.
func nextAt(now time.Time, hour, minute int, days map[time.Weekday]bool) time.Time {
	candidate := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !candidate.After(now) {
		candidate = candidate.AddDate(0, 0, 1)
	}
	// A week is the longest run of days a filter can skip; 8 steps is enough
	// even when today is excluded.
	for i := 0; i < 8; i++ {
		if len(days) == 0 || days[candidate.Weekday()] {
			return candidate
		}
		candidate = candidate.AddDate(0, 0, 1)
	}
	return candidate
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	schedules := s.st.ListSchedules()
	if schedules == nil {
		schedules = []store.Schedule{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"schedules": schedules})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	sch, ok := s.decodeSchedule(w, r, store.Schedule{})
	if !ok {
		return
	}
	sch.ID = fmt.Sprintf("sch-%d", time.Now().UnixNano())
	if err := s.st.PutSchedule(sch); err != nil {
		s.fail(w, err)
		return
	}
	task := s.startTask(r, "schedule.create", sch.ID)
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, sch)
}

func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request, id string) {
	existing, found := s.st.GetSchedule(id)
	if !found {
		s.failf(w, http.StatusNotFound, "not_found", "расписание %s не найдено", id)
		return
	}
	sch, ok := s.decodeSchedule(w, r, existing)
	if !ok {
		return
	}
	sch.ID = id
	if err := s.st.PutSchedule(sch); err != nil {
		s.fail(w, err)
		return
	}
	task := s.startTask(r, "schedule.update", id)
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, sch)
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request, id string) {
	task := s.startTask(r, "schedule.delete", id)
	if err := s.st.DeleteSchedule(id); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRunSchedule(w http.ResponseWriter, r *http.Request, id string) {
	sch, found := s.st.GetSchedule(id)
	if !found {
		s.failf(w, http.StatusNotFound, "not_found", "расписание %s не найдено", id)
		return
	}
	ran, failed, lastErr := s.runSchedule(r.Context(), sch, PrincipalFrom(r.Context()).Name)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ran": ran, "failed": failed, "last_error": lastErr,
	})
}

// scheduleTargets expands the VM list of a schedule.
func (s *Server) scheduleTargets(sch store.Schedule) []string {
	all := false
	names := make([]string, 0, len(sch.VMs))
	for _, name := range sch.VMs {
		if name == "*" {
			all = true
			continue
		}
		names = append(names, name)
	}
	if all {
		for _, vm := range s.st.ListVMs() {
			names = append(names, vm.Name)
		}
	}
	return names
}

// runSchedule backs up every target and then applies retention. A machine that
// is running is skipped, not failed: a schedule must not stop working because
// someone left a VM on.
func (s *Server) runSchedule(ctx context.Context, sch store.Schedule, actor string) (ran, failed int, lastErr string) {
	created := make([]string, 0, len(sch.VMs))
	for _, name := range s.scheduleTargets(sch) {
		task := s.startTaskAs(actor, "backup.schedule", name)
		archive, err := s.backupVM(ctx, name, actor)
		if err != nil {
			failed++
			lastErr = name + ": " + err.Error()
			s.finishTask(task, err)
			continue
		}
		ran++
		created = append(created, archive.File)
		s.finishTask(task, nil)
	}

	// A copy is only worth something if it can be restored; with Verify on, the
	// newest archives are actually restored and booted before retention trims.
	verified, verifyFailed := 0, 0
	if sch.Verify && len(created) > 0 {
		var verifyErr string
		verified, verifyFailed, verifyErr = s.verifyArchives(ctx, created)
		if verifyErr != "" {
			lastErr = verifyErr
		}
	}

	if sch.Keep > 0 {
		if err := s.applyRetention(sch); err != nil {
			lastErr = "retention: " + err.Error()
		}
	}

	now := time.Now()
	sch.LastRun = &now
	sch.LastResult = fmt.Sprintf("ok: %d, ошибок: %d", ran, failed)
	if sch.Verify {
		sch.LastResult += fmt.Sprintf(", проверено: %d, провалов: %d", verified, verifyFailed)
	}
	if lastErr != "" {
		sch.LastResult += "; " + lastErr
	}
	// The next run is counted from now, not from the missed slot: after downtime
	// a schedule should not fire a burst of catch-up jobs.
	if next, err := nextRun(sch, now); err == nil {
		sch.NextRun = &next
	}
	if err := s.st.PutSchedule(sch); err != nil {
		log.Printf("record schedule %s run: %v", sch.ID, err)
	}
	return ran, failed, lastErr
}

// applyRetention deletes the oldest archives of the machines a schedule covers,
// keeping sch.Keep of each.
func (s *Server) applyRetention(sch store.Schedule) error {
	if sch.Keep <= 0 {
		return nil
	}
	archives, err := backup.List(s.backupDir())
	if err != nil {
		return err
	}

	byVM := make(map[string][]backup.Archive)
	for _, a := range archives {
		byVM[a.VM] = append(byVM[a.VM], a)
	}

	covered := make(map[string]bool)
	for _, name := range sch.VMs {
		covered[name] = true
	}

	for vm, list := range byVM {
		if !covered[vm] && !covered["*"] {
			continue
		}
		if len(list) <= sch.Keep {
			continue
		}
		// backup.List returns newest first.
		for _, old := range list[sch.Keep:] {
			if err := backup.Delete(filepath.Join(s.backupDir(), old.File)); err != nil {
				return fmt.Errorf("delete %s: %w", old.File, err)
			}
		}
	}
	return nil
}

// RunBackupSchedules ticks once a minute and runs whatever is due. The minute
// granularity is deliberate: schedules are measured in hours or in clock time,
// and a tighter loop would only burn CPU.
func (s *Server) RunBackupSchedules(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runDueSchedules(ctx)
		}
	}
}

func (s *Server) runDueSchedules(ctx context.Context) {
	now := time.Now()
	for _, sch := range s.st.ListSchedules() {
		if !sch.Enabled {
			continue
		}
		// A schedule written by an older build has no NextRun; fill it in
		// instead of firing immediately.
		if sch.NextRun == nil {
			next, err := nextRun(sch, now)
			if err != nil {
				continue
			}
			sch.NextRun = &next
			_ = s.st.PutSchedule(sch)
			continue
		}
		if now.Before(*sch.NextRun) {
			continue
		}
		ran, failed, lastErr := s.runSchedule(ctx, sch, "scheduler")
		log.Printf("schedule %s: archived %d, failed %d %s", sch.ID, ran, failed, lastErr)
	}
}
