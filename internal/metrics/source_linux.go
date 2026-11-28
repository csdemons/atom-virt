//go:build linux

package metrics

import (
	"os"
	"regexp"
	"strings"
)

type procSource struct{}

func newSource() Source { return procSource{} }

// Read collects the host counters from /proc.
func (procSource) Read() (counters, error) {
	var c counters

	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return c, err
	}
	if line, _, _ := strings.Cut(string(stat), "\n"); line != "" {
		total, idle, perr := parseCPUStat(line)
		if perr != nil {
			return c, perr
		}
		c.cpuTotal, c.cpuIdle = total, idle
	}

	mem, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return c, err
	}
	total, avail, swapTotal, swapFree, perr := parseMeminfo(string(mem))
	if perr != nil {
		return c, perr
	}
	c.memTotal, c.memAvail, c.swapTotal, c.swapFree = total, avail, swapTotal, swapFree

	if raw, err := os.ReadFile("/proc/diskstats"); err == nil {
		c.diskRead, c.diskWrite = parseDiskstats(string(raw), wholeDisk)
	}
	if raw, err := os.ReadFile("/proc/net/dev"); err == nil {
		c.netRx, c.netTx = parseNetDev(string(raw))
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		c.load1 = parseLoadavg(string(raw))
	}
	if raw, err := os.ReadFile("/proc/uptime"); err == nil {
		c.uptime = parseUptime(string(raw))
	}
	return c, nil
}

// wholeDiskRE matches whole physical disks, not their partitions. Counting both
// would report every byte twice, because the partition's counters are the
// disk's counters.
var wholeDiskRE = regexp.MustCompile(`^(sd[a-z]+|hd[a-z]+|vd[a-z]+|xvd[a-z]+|nvme\d+n\d+)$`)

func wholeDisk(name string) bool { return wholeDiskRE.MatchString(name) }
