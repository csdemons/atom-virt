// Package metrics samples the host and the running VMs once a second and
// broadcasts the result to whoever is watching.
//
// It deliberately reads /proc instead of pulling in a monitoring stack: the
// numbers a hypervisor console needs are cheap to compute, and in a closed
// environment every extra daemon is a liability. The same samples are exposed
// as Prometheus metrics for the long-term view.
package metrics

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"atom-virt/internal/virt"
)

// VMSample is one VM's live counters.
type VMSample struct {
	Name       string  `json:"name"`
	State      string  `json:"state"`
	VCPUs      int     `json:"vcpus"`
	CPUPercent float64 `json:"cpu_percent"`
	MemUsedMiB int     `json:"mem_used_mib"`
	MemMaxMiB  int     `json:"mem_max_mib"`
	IP         string  `json:"ip,omitempty"`
}

// Sample is one point in time of the whole host.
type Sample struct {
	Time         time.Time  `json:"time"`
	CPUPercent   float64    `json:"cpu_percent"`
	Load1        float64    `json:"load1"`
	MemUsed      uint64     `json:"mem_used_bytes"`
	MemTotal     uint64     `json:"mem_total_bytes"`
	SwapUsed     uint64     `json:"swap_used_bytes"`
	SwapTotal    uint64     `json:"swap_total_bytes"`
	DiskReadBps  float64    `json:"disk_read_bps"`
	DiskWriteBps float64    `json:"disk_write_bps"`
	NetRxBps     float64    `json:"net_rx_bps"`
	NetTxBps     float64    `json:"net_tx_bps"`
	UptimeSec    float64    `json:"uptime_sec"`
	VMs          []VMSample `json:"vms"`
}

// counters holds the absolute values read from the host. Rates are derived by
// differencing two consecutive reads.
type counters struct {
	cpuTotal  uint64
	cpuIdle   uint64
	memTotal  uint64
	memAvail  uint64
	swapTotal uint64
	swapFree  uint64
	diskRead  uint64
	diskWrite uint64
	netRx     uint64
	netTx     uint64
	load1     float64
	uptime    float64
}

// Source reads the host counters exactly once.
type Source interface {
	Read() (counters, error)
}

// Collector turns consecutive counter reads into rates.
type Collector struct {
	hv  virt.Backend
	src Source

	mu       sync.Mutex
	prev     counters
	prevAt   time.Time
	havePrev bool

	// Guest addresses are refreshed on their own cadence: asking the agent on
	// every sample would be one round trip per VM per second.
	ipMu  sync.Mutex
	ips   map[string]string
	ipSig string
	ipAt  time.Time
}

// ipTTL is how often guest addresses are re-read.
const ipTTL = 30 * time.Second

// NewCollector samples the real host.
func NewCollector(hv virt.Backend) *Collector {
	return &Collector{hv: hv, src: newSource()}
}

// NewCollectorWithSource is used by tests to feed scripted counters.
func NewCollectorWithSource(hv virt.Backend, src Source) *Collector {
	return &Collector{hv: hv, src: src}
}

// Sample reads the host once and returns a fully derived sample.
func (c *Collector) Sample(ctx context.Context) (Sample, error) {
	cur, err := c.src.Read()
	if err != nil {
		return Sample{}, err
	}
	now := time.Now()
	s := Sample{
		Time:      now.UTC(),
		Load1:     round1(cur.load1),
		MemTotal:  cur.memTotal,
		MemUsed:   diff(cur.memTotal, cur.memAvail),
		SwapTotal: cur.swapTotal,
		SwapUsed:  diff(cur.swapTotal, cur.swapFree),
		UptimeSec: round1(cur.uptime),
	}

	c.mu.Lock()
	if c.havePrev {
		// CPU is a ratio of two counter deltas, so it needs no wall clock. The
		// byte rates do, and a zero interval would divide by zero.
		s.CPUPercent = cpuPercent(c.prev, cur)
		if dt := now.Sub(c.prevAt).Seconds(); dt > 0 {
			s.DiskReadBps = rate(cur.diskRead, c.prev.diskRead, dt)
			s.DiskWriteBps = rate(cur.diskWrite, c.prev.diskWrite, dt)
			s.NetRxBps = rate(cur.netRx, c.prev.netRx, dt)
			s.NetTxBps = rate(cur.netTx, c.prev.netTx, dt)
		}
	}
	c.prev = cur
	c.prevAt = now
	c.havePrev = true
	c.mu.Unlock()

	if c.hv != nil {
		s.VMs = c.collectVMs(ctx)
	}
	return s, nil
}

func (c *Collector) collectVMs(ctx context.Context) []VMSample {
	doms, err := c.hv.List(ctx)
	if err != nil {
		return nil
	}
	stats := map[string]virt.VMStat{}
	if p, ok := c.hv.(virt.VMStatter); ok {
		if got, err := p.VMStats(ctx); err == nil {
			stats = got
		}
	}

	// Refresh when the cache ages out, and immediately when the set of running
	// VMs changes - a VM that just started should not wait half a minute for
	// its address.
	sig := runningSignature(doms)
	c.ipMu.Lock()
	stale := time.Since(c.ipAt) > ipTTL || sig != c.ipSig
	c.ipMu.Unlock()
	if stale {
		c.refreshIPs(ctx, doms, sig)
	}
	c.ipMu.Lock()
	ips := c.ips
	c.ipMu.Unlock()

	out := make([]VMSample, 0, len(doms))
	for _, d := range doms {
		vm := VMSample{Name: d.Name, State: string(d.State), VCPUs: d.VCPUs, IP: ips[d.Name]}
		if st, ok := stats[d.Name]; ok {
			vm.CPUPercent = round1(st.CPUPercent)
			vm.MemUsedMiB = st.MemUsedMiB
			vm.MemMaxMiB = st.MemMaxMiB
		} else {
			vm.MemMaxMiB = d.MemoryMiB
		}
		out = append(out, vm)
	}
	return out
}

// runningSignature identifies the set of running VMs, so a change in it can
// trigger an immediate address refresh.
func runningSignature(doms []virt.Domain) string {
	names := make([]string, 0, len(doms))
	for _, d := range doms {
		if d.State == virt.StateRunning {
			names = append(names, d.Name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// refreshIPs asks the guest agent for addresses of every running VM in
// parallel; a slow or absent agent must not delay the sample.
func (c *Collector) refreshIPs(ctx context.Context, doms []virt.Domain, sig string) {
	ag, ok := c.hv.(virt.Agenter)
	if !ok {
		return
	}

	next := make(map[string]string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range doms {
		if d.State != virt.StateRunning {
			continue
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()

			info, err := ag.AgentInfo(callCtx, name)
			if err != nil || !info.Reachable || len(info.IPs) == 0 {
				return
			}
			mu.Lock()
			next[name] = info.IPs[0]
			mu.Unlock()
		}(d.Name)
	}
	wg.Wait()

	c.ipMu.Lock()
	c.ips = next
	c.ipSig = sig
	c.ipAt = time.Now()
	c.ipMu.Unlock()
}

func cpuPercent(prev, cur counters) float64 {
	dTotal := diff(cur.cpuTotal, prev.cpuTotal)
	dIdle := diff(cur.cpuIdle, prev.cpuIdle)
	if dTotal == 0 {
		return 0
	}
	p := 100 * float64(dTotal-dIdle) / float64(dTotal)
	if p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	return round1(p)
}

// rate returns per-second growth, treating a shrinking counter (a reboot, a
// reset device) as zero instead of a huge negative spike.
func rate(cur, prev uint64, seconds float64) float64 {
	if cur < prev || seconds <= 0 {
		return 0
	}
	return math.Round(float64(cur-prev)/seconds*100) / 100
}

// diff returns cur - prev clamped at zero.
func diff(cur, prev uint64) uint64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// Hub fans one sample out to every connected dashboard.
type Hub struct {
	mu   sync.Mutex
	subs map[chan Sample]struct{}
	last Sample
	have bool
}

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{subs: make(map[chan Sample]struct{})}
}

// Subscribe returns a channel of samples and a function that unsubscribes.
// Slow consumers lose samples instead of blocking the collector.
func (h *Hub) Subscribe() (<-chan Sample, func()) {
	ch := make(chan Sample, 4)

	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	cancel := func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
	return ch, cancel
}

// Last returns the most recent sample, if any.
func (h *Hub) Last() (Sample, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last, h.have
}

// Publish records and broadcasts a sample.
func (h *Hub) Publish(s Sample) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.last = s
	h.have = true
	for ch := range h.subs {
		select {
		case ch <- s:
		default:
			// The dashboard is behind; drop this point rather than stall.
		}
	}
}

// Run samples the host every interval until ctx is cancelled.
func (h *Hub) Run(ctx context.Context, interval time.Duration, collect func(context.Context) (Sample, error)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ctxSample, cancel := context.WithTimeout(ctx, 3*time.Second)
			s, err := collect(ctxSample)
			cancel()
			if err != nil {
				continue
			}
			h.Publish(s)
		}
	}
}
