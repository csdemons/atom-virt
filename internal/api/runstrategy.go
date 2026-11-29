package api

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// Run strategies, in the vocabulary operators already know.
const (
	// RunStrategyManual is the default: nothing happens without a human.
	RunStrategyManual = "manual"
	// RunStrategyAlways starts the machine with the host and keeps it up.
	RunStrategyAlways = "always"
	// RunStrategyOnce starts the machine with the host, once.
	RunStrategyOnce = "once"
	// RunStrategyHalted never starts the machine on its own.
	RunStrategyHalted = "halted"
	// RunStrategyRerunOnFailure restarts the machine after a crash, but not after
	// a clean shutdown.
	RunStrategyRerunOnFailure = "rerun-on-failure"
)

// normalizeRunStrategy validates the value and returns the stored form.
func normalizeRunStrategy(raw string, autostart bool) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		if autostart {
			return RunStrategyAlways, true
		}
		return RunStrategyManual, true
	case RunStrategyManual, RunStrategyAlways, RunStrategyOnce, RunStrategyHalted, RunStrategyRerunOnFailure:
		return strings.ToLower(strings.TrimSpace(raw)), true
	}
	return "", false
}

// bootEligible decides whether the ordered boot should start this machine.
func bootEligible(vm store.VM) bool {
	switch vm.RunStrategy {
	case RunStrategyHalted, RunStrategyManual:
		return false
	case RunStrategyAlways, RunStrategyOnce, RunStrategyRerunOnFailure:
		return true
	}
	// Machines created before strategies existed keep the old flag.
	return vm.Autostart
}

// handleRunStrategy sets what the panel may do with the machine on its own.
func (s *Server) handleRunStrategy(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		methodNotAllowed(w, "PUT")
		return
	}
	var req struct {
		Strategy string `json:"strategy"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	vm, ok := s.st.GetVM(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "машина %s не найдена", name)
		return
	}
	strategy, ok := normalizeRunStrategy(req.Strategy, vm.Autostart)
	if !ok {
		s.failf(w, http.StatusBadRequest, "invalid",
			"неизвестная стратегия %q: допустимы manual, always, once, halted, rerun-on-failure", req.Strategy)
		return
	}
	vm.RunStrategy = strategy
	// The old flag stays in step so nothing that still reads it disagrees.
	vm.Autostart = strategy == RunStrategyAlways || strategy == RunStrategyOnce ||
		strategy == RunStrategyRerunOnFailure
	if err := s.st.PutVM(vm); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mergeView(vm, nil))
}

// WatchOnce restarts machines that asked to be restarted after a crash.
//
// A clean shutdown is a decision, not a failure: only the crashed state counts.
func (s *Server) WatchOnce(ctx context.Context) {
	if on, _ := s.st.Maintenance(); on {
		return
	}
	for _, vm := range s.st.ListVMs() {
		if vm.RunStrategy != RunStrategyRerunOnFailure {
			continue
		}
		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			continue
		}
		if d.State != virt.StateCrashed {
			continue
		}
		log.Printf("watchdog: %s упала, перезапускаю (стратегия rerun-on-failure)", vm.Name)
		if err := s.hv.Start(ctx, vm.Name); err != nil {
			log.Printf("watchdog: %s не запустилась: %v", vm.Name, err)
			continue
		}
		vm.MemoryAtBootMiB = vm.MemoryMiB
		if err := s.st.PutVM(vm); err != nil {
			log.Printf("watchdog: %s: метаданные не сохранены: %v", vm.Name, err)
		}
	}
}

// RunWatchdog polls for crashed machines until the context is cancelled.
func (s *Server) RunWatchdog(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 20 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.WatchOnce(ctx)
		}
	}
}
