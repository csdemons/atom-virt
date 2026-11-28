package metrics

import (
	"fmt"
	"strconv"
	"strings"
)

// The parsers below are pure functions over file contents. They are the part of
// this package most likely to break on an unusual machine, so they are tested
// on every platform rather than only where /proc exists.

// parseCPUStat parses the aggregate "cpu" line of /proc/stat.
//
// The guest and guest_nice columns are skipped on purpose: the kernel already
// accounts guest time inside user and nice, so summing all ten columns would
// double count it.
func parseCPUStat(line string) (total, idle uint64, err error) {
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, fmt.Errorf("unexpected /proc/stat cpu line: %q", line)
	}
	var cols [8]uint64
	for i := 0; i < len(fields)-1 && i < len(cols); i++ {
		v, perr := strconv.ParseUint(fields[i+1], 10, 64)
		if perr != nil {
			return 0, 0, fmt.Errorf("parse cpu column %d: %w", i, perr)
		}
		cols[i] = v
	}
	for _, v := range cols {
		total += v
	}
	// idle and iowait both count as not doing work.
	idle = cols[3] + cols[4]
	return total, idle, nil
}

// parseMeminfo returns totals in bytes. /proc/meminfo is in KiB.
func parseMeminfo(text string) (total, available, swapTotal, swapFree uint64, err error) {
	values := make(map[string]uint64, 32)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, perr := strconv.ParseUint(fields[1], 10, 64)
		if perr != nil {
			continue
		}
		values[strings.TrimSuffix(fields[0], ":")] = v * 1024
	}
	total = values["MemTotal"]
	if total == 0 {
		return 0, 0, 0, 0, fmt.Errorf("MemTotal is missing from /proc/meminfo")
	}
	available = values["MemAvailable"]
	if available == 0 {
		// Pre-3.14 kernels have no MemAvailable; this is the usual estimate.
		available = values["MemFree"] + values["Buffers"] + values["Cached"]
	}
	if available > total {
		available = total
	}
	return total, available, values["SwapTotal"], values["SwapFree"], nil
}

// parseDiskstats sums sectors read and written, in bytes. include filters the
// devices: without it, partitions and their parent disks are both counted.
func parseDiskstats(text string, include func(string) bool) (read, written uint64) {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		name := fields[2]
		if include != nil && !include(name) {
			continue
		}
		// Fields 5 and 9 are sectors read and written; the kernel counts them
		// in 512-byte units regardless of the device's logical block size.
		rs, err1 := strconv.ParseUint(fields[5], 10, 64)
		ws, err2 := strconv.ParseUint(fields[9], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		read += rs * 512
		written += ws * 512
	}
	return read, written
}

// parseNetDev sums received and transmitted bytes over all interfaces except
// loopback, which would count local traffic twice.
func parseNetDev(text string) (rx, tx uint64) {
	for i, line := range strings.Split(text, "\n") {
		if i < 2 {
			continue // two header lines
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if name := strings.TrimSpace(parts[0]); name == "" || name == "lo" {
			continue
		}
		fields := strings.Fields(parts[1])
		if len(fields) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(fields[0], 10, 64)
		t, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rx += r
		tx += t
	}
	return rx, tx
}

func parseLoadavg(text string) float64 {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return v
}

func parseUptime(text string) float64 {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return v
}
