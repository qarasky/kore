package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

type liveCollector struct {
	mu          sync.RWMutex
	host        Host
	started     time.Time
	disk        []Disk
	gpu         GPU
	docker      []Container
	dockerError string
	// dockerAt is when the container list was last collected *completely*.
	// The payload carries it so a stale list is not mistaken for current
	// health: a slow or stalling daemon used to leave old container states
	// published under every fresh sample's timestamp with nothing to say so.
	dockerAt         time.Time
	cpuTemp, memTemp float64
	// cpu is the 30-second average utilization, refreshed from cumulative
	// CPU-time counters (/proc/stat deltas) every cpuSampleInterval. Pushes
	// go out every second carrying the current average: a one-second 95%
	// spike reads as ~3%, not 95%, because the number is the interval mean.
	cpu CPU
	// cpuPrev holds the counters the cached average was computed from, so
	// the next refresh covers exactly the elapsed interval.
	cpuPrevTotal   cpuCounter
	cpuPrevPerCore []cpuCounter
	cpuPrevTime    time.Time
	cpuReady       bool
	// updates caches pending OS update counts, refreshed every few hours.
	// Nil means unknown (unsupported distro or failed check): the board
	// shows nothing rather than a wrong "fully updated".
	updates *Updates
	// smart caches disk health, refreshed every few hours. Nil until the
	// first worker run; available:false is explicit when smartctl is absent.
	smart *SMART
	// collectedAt is the last good refresh of each slow collector.
	collectedAt CollectedAt
}

// collectorLog keeps the live collectors' persistent failures to one
// journal line per episode.
var collectorLog episodeLog

// collectedNow is the timestamp format for CollectedAt: second precision is
// plenty for collectors that refresh every 5s to 6h.
func collectedNow() time.Time {
	return time.Now().UTC().Truncate(time.Second)
}

// runCollector runs one collector pass, turning a panic into a logged error.
//
// Collectors parse data from outside the process (daemon responses, sysfs,
// helper binaries). A malformed response must degrade that collector — the
// audit's empty `Names` list panicked the Docker collector, and a goroutine
// panic terminates the whole agent, stopping all host telemetry — never
// take the process down.
func runCollector(name string, collect func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("%s: collector panic: %v", name, recovered)
			stats.recordCollectorError(name)
		}
	}()
	collect()
}

func refreshLoop(ctx context.Context, interval time.Duration, name string, collect func()) {
	runCollector(name, collect)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCollector(name, collect)
		}
	}
}

func newLiveCollector(ctx context.Context) (*liveCollector, error) {
	h, err := collectHost()
	if err != nil {
		return nil, err
	}
	c := &liveCollector{host: h, started: time.Now(), dockerError: "Collector initializing"}
	// Prime the cumulative counters once. The first 30s refresh diffs
	// against this reading, so it covers time since startup.
	if total, perCore, err := readCPUCounters(); err == nil {
		c.cpuPrevTotal, c.cpuPrevPerCore, c.cpuPrevTime, c.cpuReady = total, perCore, time.Now(), false
	} else {
		log.Printf("warning: cpu counters unavailable: %v", err)
	}
	// Populate an initial reading without blocking startup: a short window
	// beats an empty card, and the 30s average takes over on first refresh.
	// Failure here is not fatal; sample() falls back to the same quick read.
	if pct, perCore, cores, err := sampleCPUInterval(cpuQuickInterval); err == nil {
		if total, coresNow, err := readCPUCounters(); err == nil {
			c.mu.Lock()
			c.cpu = CPU{Percent: pct, Cores: cores, PerCore: perCore}
			c.cpuPrevTotal, c.cpuPrevPerCore, c.cpuPrevTime, c.cpuReady = total, coresNow, time.Now(), true
			c.mu.Unlock()
		}
	} else {
		log.Printf("warning: initial cpu sample unavailable: %v", err)
	}
	go refreshLoop(ctx, 30*time.Second, "disk", func() {
		disks, err := collectDisk()
		if err != nil {
			collectorLog.fail("disk", "disk: %v (repeats suppressed)", err)
			return
		}
		collectorLog.ok("disk", "disk: recovered")
		c.mu.Lock()
		c.disk = disks
		c.collectedAt.Disk = collectedNow()
		c.mu.Unlock()
	})
	go refreshLoop(ctx, 30*time.Second, "temp", func() {
		// One sysfs scan serves both sensors: reading every hwmon file
		// twice per tick was the expensive part of this collector.
		cpuTemp, memTemp := collectTemps()
		c.mu.Lock()
		c.cpuTemp, c.memTemp = cpuTemp, memTemp
		c.mu.Unlock()
	})
	go refreshLoop(ctx, 5*time.Second, "gpu", func() {
		gpu := collectGPU()
		c.mu.Lock()
		c.gpu = gpu
		if gpu.Available {
			c.collectedAt.GPU = collectedNow()
		}
		c.mu.Unlock()
	})
	go refreshLoop(ctx, 10*time.Second, "docker", func() {
		containers, err := collectDocker()
		if err != nil {
			collectorLog.fail("docker", "docker: %v (repeats suppressed until it recovers)", err)
		} else {
			collectorLog.ok("docker", "docker: recovered")
		}
		c.applyDocker(containers, err)
	})
	go refreshLoop(ctx, updatesInterval, "updates", func() {
		updates, err := collectUpdates()
		if err != nil {
			logUpdatesWarning(err)
			return
		}
		c.mu.Lock()
		c.updates = updates
		c.collectedAt.Updates = collectedNow()
		c.mu.Unlock()
	})
	go refreshLoop(ctx, smartRefreshInterval, "smart", func() {
		c.mu.RLock()
		prev := c.smart
		c.mu.RUnlock()
		smart := collectSMART(prev)
		c.mu.Lock()
		c.smart = smart
		if smart.Available {
			c.collectedAt.Smart = collectedNow()
		}
		c.mu.Unlock()
	})
	return c, nil
}

// refreshCPU recomputes the cached 30s average from cumulative counters.
// It covers exactly the wall time since the previous refresh, so the number
// is the interval mean even when ticks drift by seconds.
//
// The live path no longer runs this on a goroutine: sample() already reads
// the counters for the payload snapshot and hands them to
// refreshCPUFromCounters, so the 30s average costs no extra /proc read and no
// extra wakeup.
func (c *liveCollector) refreshCPU() {
	total, perCore, err := readCPUCounters()
	if err != nil {
		collectorLog.fail("cpu", "cpu: %v (repeats suppressed)", err)
		return
	}
	collectorLog.ok("cpu", "cpu: recovered")
	c.refreshCPUFromCounters(total, perCore, time.Now())
}

// refreshCPUFromCounters updates the cached 30s average when a full sampling
// interval has elapsed since the counters it was computed from. The elapsed
// wall time is the measurement window, so a late or early tick still yields
// the interval mean.
func (c *liveCollector) refreshCPUFromCounters(total cpuCounter, perCore []cpuCounter, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.cpuPrevTime.IsZero() {
		c.cpuPrevTotal, c.cpuPrevPerCore, c.cpuPrevTime = total, perCore, now
		return
	}
	elapsed := now.Sub(c.cpuPrevTime)
	if elapsed < cpuSampleInterval {
		return
	}

	// The first average after a startup where the quick initial sample
	// failed uses the primed counters from ~30s ago, so a full interval of
	// CPU time is not discarded.
	percent := cpuPercent(c.cpuPrevTotal, total)
	perCorePct := perCorePercents(c.cpuPrevPerCore, perCore)
	if len(perCorePct) == 0 {
		perCorePct = []float64{percent}
	}
	c.cpu = CPU{Percent: percent, Cores: len(perCorePct), PerCore: perCorePct}
	c.cpuPrevTotal, c.cpuPrevPerCore, c.cpuPrevTime, c.cpuReady = total, perCore, now, true
}

// cachedCPU returns the current 30s average when one exists.
func (c *liveCollector) cachedCPU() (CPU, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.cpuReady || len(c.cpu.PerCore) == 0 {
		return CPU{}, false
	}
	out := c.cpu
	out.Temp = c.cpuTemp
	return out, true
}

// applyDocker stores one collection result.
//
// A failed or incomplete pass keeps the previous list and says how old it is
// instead of publishing an empty (or half-collected) list as current: the
// board should show "containers as of 4m ago" rather than "no containers",
// and never fresh-looking old health.
func (c *liveCollector) applyDocker(containers []Container, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err != nil {
		c.dockerError = err.Error()
		if !c.dockerAt.IsZero() {
			c.dockerError += fmt.Sprintf(" (showing containers from %s ago)", time.Since(c.dockerAt).Round(time.Second))
		}
		return
	}

	c.docker = containers
	c.dockerError = ""
	c.dockerAt = time.Now()
}

func (c *liveCollector) sample() (*Payload, error) {
	cpuVal, ok := c.cachedCPU()
	if !ok {
		// No 30s average yet (first seconds after startup, or a test
		// collector built without newLiveCollector): take a quick
		// counter-based reading so the push still carries real per-core
		// data without blocking the loop for a second.
		percent, perCore, cores, err := sampleCPUInterval(cpuQuickInterval)
		if err != nil {
			return nil, fmt.Errorf("cpu: %w", err)
		}
		c.mu.RLock()
		temp := c.cpuTemp
		c.mu.RUnlock()
		cpuVal = CPU{Percent: percent, Cores: cores, PerCore: perCore, Temp: temp}
	}
	// Raw cumulative counters ride every push: the server derives its own
	// windowed percentages from consecutive snapshots. The same read feeds
	// the cached 30s average, so there is no second /proc/stat read and no
	// separate refresh goroutine. Omitted when the read fails, and the
	// server falls back to the compat percent above.
	if total, perCore, err := readCPUCounters(); err == nil {
		stats.recordCollectorRecovered("cpu")
		cpuVal.Counters = cpuCountersSnapshot(total, perCore)
		if n := len(cpuVal.Counters.PerCore); n > 0 {
			cpuVal.Cores = n
		}
		c.refreshCPUFromCounters(total, perCore, time.Now())
	} else {
		stats.recordCollectorError("cpu")
	}
	memory, err := readVirtualMemory()
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	h := c.host
	h.Uptime += uint64(time.Since(c.started).Seconds())
	// Temp rides along from the slow sensor worker; the cached average
	// deliberately does not carry its own copy.
	cpuVal.Temp = c.cpuTemp
	memory.Temp = c.memTemp
	payload := &Payload{V: payloadVersion, Host: h,
		CPU:  cpuVal,
		Mem:  memory,
		Disk: c.disk, GPU: c.gpu, Docker: c.docker, DockerError: c.dockerError, DockerAt: c.dockerAt,
		Updates: c.updates, Agent: agentInfoSnapshot(),
		Load: collectLoad(), Net: collectNet(), DiskIO: collectDiskIO(),
		Smart: c.smart}
	if at := c.collectedAt; at != (CollectedAt{}) {
		payload.CollectedAt = &at
	}
	stampSample(payload)
	return payload, nil
}
