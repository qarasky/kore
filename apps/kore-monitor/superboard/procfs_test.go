package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const meminfoFixture = `MemTotal:       16384000 kB
MemFree:          524288 kB
MemAvailable:    8192000 kB
Buffers:          131072 kB
`

const netDevFixture = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:   10000      20    0    0    0     0          0         0    10000      20    0    0    0     0       0          0
  eth0: 1234567    9000    0    0    0     0          0         0   7654321    8000    0    0    0     0       0          0
`

func TestParseMeminfoAndNetDev(t *testing.T) {
	got, err := parseMeminfo(strings.NewReader(meminfoFixture))
	if err != nil || got.total != 16384000*1024 || !got.hasAvailable || got.available != 8192000*1024 {
		t.Fatalf("parseMeminfo = %+v, err=%v", got, err)
	}
	if _, err := parseMeminfo(strings.NewReader("MemTotal: 1024 kB\n")); err == nil {
		t.Fatal("expected error without MemAvailable")
	}
	if _, err := parseMeminfo(strings.NewReader("MemAvailable: 256 kB\n")); err == nil {
		t.Fatal("expected error without MemTotal")
	}

	ifaces, err := parseNetDev(strings.NewReader(netDevFixture))
	if err != nil || len(ifaces) != 2 || ifaces[1].Iface != "eth0" || ifaces[1].RxBytes != 1234567 || ifaces[1].TxBytes != 7654321 {
		t.Fatalf("parseNetDev = %+v, err=%v", ifaces, err)
	}
}

func TestProcParsersHonourHostProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("direct /proc parsing is Linux-only")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "meminfo"), []byte(meminfoFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "net", "dev"), []byte(netDevFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_PROC", root)

	m, err := readVirtualMemory()
	if err != nil || m.Total != 16384000*1024 || m.Used != (16384000-8192000)*1024 || m.Percent < 49.9 || m.Percent > 50.1 {
		t.Fatalf("readVirtualMemory = %+v, err=%v", m, err)
	}
	ifaces, err := readNetInterfaces()
	if err != nil || len(ifaces) != 2 || ifaces[1].Iface != "eth0" {
		t.Fatalf("readNetInterfaces = %+v, err=%v", ifaces, err)
	}
}
