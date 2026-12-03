package main

// Direct /proc parsers for the per-second path.
//
// gopsutil's mem.VirtualMemory and net.IOCounters read the same files but
// allocate a struct per line and, for interfaces, carry packet, error and
// fifo counters the payload never uses. Parsing only the fields the agent
// sends keeps the 1 Hz path small; the gopsutil calls stay as the fallback on
// non-Linux hosts and for kernels too old to expose MemAvailable.
//
// HOST_PROC is honoured everywhere, like gopsutil did, so an agent reading a
// host's /proc from inside a container keeps working.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
)

// hostProcPath returns a file under HOST_PROC (default /proc).
func hostProcPath(name string) string {
	root := os.Getenv("HOST_PROC")
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(root, name)
}

// meminfoStats is the subset of /proc/meminfo the memory card needs.
type meminfoStats struct {
	total        uint64
	available    uint64
	hasAvailable bool
}

// parseMeminfo reads only MemTotal and MemAvailable. Both are required: an
// old kernel without MemAvailable returns an error and the caller falls back
// to gopsutil, which knows the pre-3.14 estimation, rather than inventing a
// number here.
func parseMeminfo(r io.Reader) (meminfoStats, error) {
	var out meminfoStats
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		switch key {
		case "MemTotal":
			v, err := parseMeminfoBytes(value)
			if err != nil {
				return out, fmt.Errorf("meminfo MemTotal: %w", err)
			}
			out.total = v
		case "MemAvailable":
			v, err := parseMeminfoBytes(value)
			if err != nil {
				return out, fmt.Errorf("meminfo MemAvailable: %w", err)
			}
			out.available = v
			out.hasAvailable = true
		}
		if out.total > 0 && out.hasAvailable {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	if out.total == 0 {
		return out, fmt.Errorf("meminfo: MemTotal missing")
	}
	if !out.hasAvailable {
		return out, fmt.Errorf("meminfo: MemAvailable missing")
	}
	return out, nil
}

// parseMeminfoBytes converts a "12345 kB" value to bytes.
func parseMeminfoBytes(value string) (uint64, error) {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty value")
	}
	kb, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, err
	}
	return kb * 1024, nil
}

// readMeminfoFile reads and converts one meminfo file. Used is total minus
// available, matching gopsutil (and free(1)): page cache is not "used".
func readMeminfoFile(path string) (Mem, error) {
	f, err := os.Open(path)
	if err != nil {
		return Mem{}, err
	}
	defer f.Close()

	stats, err := parseMeminfo(f)
	if err != nil {
		return Mem{}, err
	}
	available := stats.available
	if available > stats.total {
		available = stats.total
	}
	used := stats.total - available
	return Mem{
		Total:   stats.total,
		Used:    used,
		Percent: float64(used) / float64(stats.total) * 100,
	}, nil
}

// readVirtualMemory prefers /proc/meminfo on Linux and falls back to gopsutil
// elsewhere (or when the file lacks the fields the fast parser needs).
func readVirtualMemory() (Mem, error) {
	if runtime.GOOS == "linux" {
		if m, err := readMeminfoFile(hostProcPath("meminfo")); err == nil {
			return m, nil
		}
	}
	vm, err := mem.VirtualMemory()
	if err != nil {
		return Mem{}, err
	}
	return Mem{Total: vm.Total, Used: vm.Used, Percent: vm.UsedPercent}, nil
}

// parseNetDev reads only the RX and TX byte columns from /proc/net/dev.
// Loopback filtering stays in collectNet, so the parsed list is lossless.
func parseNetDev(r io.Reader) ([]NetInterface, error) {
	var out []NetInterface
	scanner := bufio.NewScanner(r)
	line := 0
	for scanner.Scan() {
		line++
		if line <= 2 {
			continue // two header lines
		}
		text := scanner.Text()
		separator := strings.LastIndexByte(text, ':')
		if separator < 0 {
			continue
		}
		iface := strings.TrimSpace(text[:separator])
		if iface == "" {
			continue
		}
		// receive: bytes packets errs drop fifo frame compressed multicast
		// transmit: bytes packets errs drop fifo colls carrier compressed
		fields := strings.Fields(text[separator+1:])
		if len(fields) < 9 {
			continue
		}
		rx, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("net/dev %s rx: %w", iface, err)
		}
		tx, err := strconv.ParseUint(fields[8], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("net/dev %s tx: %w", iface, err)
		}
		out = append(out, NetInterface{Iface: iface, RxBytes: rx, TxBytes: tx})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// readNetDevFile reads one /proc/net/dev file.
func readNetDevFile(path string) ([]NetInterface, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseNetDev(f)
}

// readNetInterfaces prefers /proc/net/dev on Linux and falls back to
// gopsutil elsewhere.
func readNetInterfaces() ([]NetInterface, error) {
	if runtime.GOOS == "linux" {
		if interfaces, err := readNetDevFile(hostProcPath("net/dev")); err == nil {
			return interfaces, nil
		}
	}
	counters, err := net.IOCounters(true)
	if err != nil {
		return nil, err
	}
	out := make([]NetInterface, 0, len(counters))
	for _, c := range counters {
		out = append(out, NetInterface{Iface: c.Name, RxBytes: c.BytesRecv, TxBytes: c.BytesSent})
	}
	return out, nil
}
