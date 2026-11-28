package api

import (
	"fmt"
	"net/http"

	"atom-virt/internal/virt"
)

// Alert is one thing an operator should look at before it becomes an outage.
// The list is computed on every request: there is no alert database to get
// stale, and a recovered condition disappears by itself.
type Alert struct {
	Level   string `json:"level"` // critical | warning
	Kind    string `json:"kind"`  // datastore | backup | vm
	Target  string `json:"target"`
	Message string `json:"message"`
}

// collectAlerts walks the state that can silently rot: storage, backups and
// crashed machines.
func (s *Server) collectAlerts(r *http.Request) []Alert {
	alerts := []Alert{}
	ctx := r.Context()

	for _, cfg := range s.st.ListDatastores() {
		st := s.ds.Status(ctx, cfg)
		if !st.Active {
			msg := st.Message
			if msg == "" {
				msg = "датастор не подключён"
			}
			alerts = append(alerts, Alert{
				Level: "critical", Kind: "datastore", Target: cfg.Name,
				Message: "датастор недоступен, операции с дисками заблокированы: " + msg,
			})
			continue
		}
		if st.Total > 0 && (st.Free < st.Total/20 || st.Free < 2<<30) {
			alerts = append(alerts, Alert{
				Level: "warning", Kind: "datastore", Target: cfg.Name,
				Message: "мало места: свободно " + gib(st.Free) + " из " + gib(st.Total),
			})
		}
	}

	if target := s.backupTargetInfo(); !target.Writable {
		alerts = append(alerts, Alert{
			Level: "critical", Kind: "backup", Target: target.Path,
			Message: "каталог резервных копий недоступен для записи: " + target.Message,
		})
	} else if target.TotalBytes > 0 && target.FreeBytes < 5<<30 {
		alerts = append(alerts, Alert{
			Level: "warning", Kind: "backup", Target: target.Path,
			Message: "мало места под копии: свободно " + gib(target.FreeBytes),
		})
	}

	for _, vm := range s.st.ListVMs() {
		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			continue
		}
		if d.State == virt.StateCrashed {
			alerts = append(alerts, Alert{
				Level: "critical", Kind: "vm", Target: vm.Name,
				Message: "машина в состоянии crashed: посмотрите журнал в её консоли",
			})
		}
	}

	return alerts
}

func gib(bytes uint64) string {
	if bytes >= 1<<30 {
		return fmt.Sprintf("%.1f ГиБ", float64(bytes)/(1<<30))
	}
	return fmt.Sprintf("%.0f МиБ", float64(bytes)/(1<<20))
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	alerts := s.collectAlerts(r)
	writeJSON(w, http.StatusOK, map[string]interface{}{"alerts": alerts})
}
