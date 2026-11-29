package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// defaultDatastoreWait is how long the boot sequence waits for a datastore to
// become active before giving up on the machines that live on it.
const defaultDatastoreWait = 2 * time.Minute

// RunBootSequence starts the machines whose policy says so, in order, after
// waiting for their datastore.
//
// It runs once at startup instead of relying on libvirt's autostart: libvirt
// starts every flagged domain at the same moment, and "the database before the
// application server" is the whole point of an ordered boot.
func (s *Server) RunBootSequence(ctx context.Context) {
	if on, reason := s.st.Maintenance(); on {
		log.Printf("автозапуск пропущен: хост в режиме обслуживания (%s)", reason)
		return
	}
	machines := s.st.ListVMs()
	sort.SliceStable(machines, func(i, j int) bool {
		if machines[i].StartOrder != machines[j].StartOrder {
			return machines[i].StartOrder < machines[j].StartOrder
		}
		return machines[i].Name < machines[j].Name
	})

	started := 0
	for _, vm := range machines {
		if !bootEligible(vm) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if err := s.waitDatastore(ctx, vm); err != nil {
			log.Printf("автозапуск %s: %v", vm.Name, err)
			continue
		}

		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			log.Printf("автозапуск %s: %v", vm.Name, err)
			continue
		}
		if d.State == virt.StateRunning {
			continue
		}

		task := s.startTaskAs("boot", "vm.autostart", vm.Name)
		if err := s.hv.Start(ctx, vm.Name); err != nil {
			log.Printf("автозапуск %s: %v", vm.Name, err)
			s.finishTask(task, err)
		} else {
			started++
			s.finishTask(task, nil)
		}

		if vm.StartDelaySeconds > 0 {
			select {
			case <-time.After(time.Duration(vm.StartDelaySeconds) * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}

	if started > 0 {
		log.Printf("автозапуск: запущено машин %d", started)
	}
}

// waitDatastore blocks until the machine's datastore is active or the wait
// budget runs out.
func (s *Server) waitDatastore(ctx context.Context, vm store.VM) error {
	cfg, ok := s.st.GetDatastore(vm.Datastore)
	if !ok {
		return nil // no datastore record: the disk path is all we know
	}
	wait := s.datastoreWait
	if wait <= 0 {
		wait = defaultDatastoreWait
	}
	deadline := time.Now().Add(wait)

	for {
		if st := s.ds.Status(ctx, cfg); st.Active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("датастор %s так и не стал доступен", cfg.Name)
		}
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ShutdownGuests powers off running machines so a host shutdown is not a hard
// power cut. Guests are asked in parallel and share one deadline: a rack of
// twenty machines must not take twenty minutes to stop.
func (s *Server) ShutdownGuests(ctx context.Context) {
	var names []string
	for _, vm := range s.st.ListVMs() {
		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			continue
		}
		if d.State == virt.StateRunning {
			names = append(names, vm.Name)
		}
	}
	if len(names) == 0 {
		return
	}

	log.Printf("остановка гостей: %d машин", len(names))
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			task := s.startTaskAs("system", "vm.shutdown", n)
			err := s.hv.Shutdown(ctx, n, s.cfg.ShutdownTimeout)
			s.finishTask(task, err)
			if err != nil {
				log.Printf("остановка %s: %v", n, err)
			}
		}(name)
	}
	wg.Wait()

	// Report what the deadline cost us: a guest that did not power off is the
	// difference between an orderly shutdown and a power cut.
	var still []string
	for _, name := range names {
		if d, err := s.hv.Get(context.Background(), name); err == nil && d.State == virt.StateRunning {
			still = append(still, name)
		}
	}
	if len(still) > 0 {
		log.Printf("таймаут остановки: %v всё ещё работают", still)
		return
	}
	log.Printf("гости остановлены")
}

// handleVMAutostart stores the boot policy of one machine and makes sure
// libvirt does not start it a second time on its own.
func (s *Server) handleVMAutostart(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Enabled      bool `json:"enabled"`
		Order        int  `json:"order"`
		DelaySeconds int  `json:"delay_seconds"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.Order < 0 || req.Order > 100000 {
		s.failf(w, http.StatusBadRequest, "invalid", "порядок от 0 до 100000")
		return
	}
	if req.DelaySeconds < 0 || req.DelaySeconds > 3600 {
		s.failf(w, http.StatusBadRequest, "invalid", "задержка от 0 до 3600 секунд")
		return
	}

	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}

	vm, ok := s.st.GetVM(name)
	if !ok {
		vm = store.VM{Name: name, MemoryMiB: d.MemoryMiB, VCPUs: d.VCPUs, Datastore: "local"}
	}
	vm.Autostart = req.Enabled
	vm.StartOrder = req.Order
	vm.StartDelaySeconds = req.DelaySeconds

	task := s.startTask(r, "vm.autostart", name)
	if err := s.st.PutVM(vm); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	// The panel owns the boot order, so libvirt's flag stays off. Failure here
	// is a warning, not a reason to refuse the policy.
	if err := s.hv.SetAutostart(r.Context(), name, false); err != nil {
		log.Printf("снять autostart libvirt у %s: %v", name, err)
	}
	s.finishTask(task, nil)

	writeJSON(w, http.StatusOK, mergeView(vm, &d))
}
