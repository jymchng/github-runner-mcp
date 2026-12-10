// Package networking reports resource usage of the workspace machine.
package networking

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// ResourceUsage is a point-in-time resource snapshot.
type ResourceUsage struct {
	// Process (this MCP server) RSS in MiB.
	ServerRSSMiB float64 `json:"server_rss_mib"`
	// Host memory in MiB (total/available where discoverable).
	HostTotalMiB     float64 `json:"host_total_mib,omitempty"`
	HostAvailableMiB float64 `json:"host_available_mib,omitempty"`
	// Workspace filesystem usage in MiB.
	DiskTotalMiB float64 `json:"disk_total_mib,omitempty"`
	DiskFreeMiB  float64 `json:"disk_free_mib,omitempty"`
	Goroutines   int     `json:"goroutines"`
	NumCPU       int     `json:"num_cpu"`
}

// GetResourceUsage collects a snapshot. Values that cannot be discovered on the
// current platform are omitted (zero) rather than invented.
func GetResourceUsage(workspaceRoot string) ResourceUsage {
	u := ResourceUsage{
		Goroutines: runtime.NumGoroutine(),
		NumCPU:     runtime.NumCPU(),
	}
	if rss := selfRSSMiB(); rss > 0 {
		u.ServerRSSMiB = rss
	}
	total, avail, ok := hostMemoryMiB()
	if ok {
		u.HostTotalMiB = total
		u.HostAvailableMiB = avail
	}
	if total, free, err := diskUsage(workspaceRoot); err == nil {
		u.DiskTotalMiB = total
		u.DiskFreeMiB = free
	}
	return u
}

// selfRSSMiB reads VmRSS from /proc/self/status (Linux).
func selfRSSMiB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseFloat(fields[1], 64)
				if err == nil {
					return kb / 1024
				}
			}
		}
	}
	return 0
}

// hostMemoryMiB parses /proc/meminfo (Linux).
func hostMemoryMiB() (total, avail float64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = kb / 1024
		case "MemAvailable:":
			avail = kb / 1024
		}
	}
	return total, avail, total > 0
}

// diskUsage stats the filesystem containing root.
func diskUsage(root string) (total, free float64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(root, &st); err != nil {
		return 0, 0, fmt.Errorf("statfs: %w", err)
	}
	bsize := float64(st.Bsize)
	total = float64(st.Blocks) * bsize / (1024 * 1024)
	free = float64(st.Bavail) * bsize / (1024 * 1024)
	return total, free, nil
}
