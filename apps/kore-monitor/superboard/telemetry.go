package main

import (
	"sync"
	"sync/atomic"
	"time"
)

// Agent self-telemetry: what the running process knows about its own health.
//
// Telegraf's internal input plugin is the precedent (gather_errors,
// metrics_dropped, ...): a monitoring agent should report its own failures,
// because otherwise a broken collector writes to journald and nobody reads
// it. The board then cannot tell "collector failing" from "quiet host".
//
// Counters are cumulative since process start and reset on restart, so they
// describe the current agent's behaviour. Types are atomic: collectors run in
// independent goroutines. Collector counts are per failure *episode* and the
// push counter counts lost samples, not retried attempts, so a recovered
// agent's numbers stop moving (see the record* helpers below).

// agentStarted approximates process start; it anchors the uptime field.
var agentStarted = time.Now()

// maxErrorLength bounds the last push-failure reason that travels in every
// payload. Counters say "something happened"; the string says what, and a
// runaway error message must not bloat the payload forever.
const maxErrorLength = 200

type telemetry struct {
	samplesDropped atomic.Uint64
	failedPushes   atomic.Uint64
	cpuErrors      atomic.Uint64
	gpuErrors      atomic.Uint64
	diskErrors     atomic.Uint64
	dockerErrors   atomic.Uint64
	updatesErrors  atomic.Uint64
	loadErrors     atomic.Uint64
	netErrors      atomic.Uint64
	diskioErrors   atomic.Uint64
	smartErrors    atomic.Uint64
	sampleErrors   atomic.Uint64
	pushErrors     atomic.Uint64
	lastError      atomic.Pointer[string]

	// collectorFailing tracks which collectors are in a failing episode, so
	// repeat failures count once per episode instead of once per tick.
	collectorMu      sync.Mutex
	collectorFailing map[string]bool
	// collectorFailingBits mirrors the map for the healthy path:
	// recordCollectorRecovered runs every tick per collector, and checking
	// one atomic word lets it return without the mutex when nothing is
	// failing (which is almost always).
	collectorFailingBits atomic.Uint64
}

// collectorErrorCounter ties one collector name to its bit in
// collectorFailingBits and its cumulative episode counter. A static table
// replaces the switch in the failure path and the map literal
// agentInfoSnapshot used to build on every 1 Hz push.
type collectorErrorCounter struct {
	name  string
	bit   uint64
	count *atomic.Uint64
}

var collectorErrorCounters = [...]collectorErrorCounter{
	{"cpu", 1 << 0, &stats.cpuErrors},
	{"disk", 1 << 1, &stats.diskErrors},
	{"diskio", 1 << 2, &stats.diskioErrors},
	{"docker", 1 << 3, &stats.dockerErrors},
	{"gpu", 1 << 4, &stats.gpuErrors},
	{"load", 1 << 5, &stats.loadErrors},
	{"net", 1 << 6, &stats.netErrors},
	{"push", 1 << 7, &stats.pushErrors},
	{"sample", 1 << 8, &stats.sampleErrors},
	{"smart", 1 << 9, &stats.smartErrors},
	{"updates", 1 << 10, &stats.updatesErrors},
}

var collectorByName = func() map[string]*collectorErrorCounter {
	m := make(map[string]*collectorErrorCounter, len(collectorErrorCounters))
	for i := range collectorErrorCounters {
		m[collectorErrorCounters[i].name] = &collectorErrorCounters[i]
	}
	return m
}()

// stats is the process-wide self-report. Package-level on purpose: the
// collector functions are package functions, not methods on liveCollector.
var stats telemetry

// recordDrop counts one sample lost before delivery: a buffer eviction when
// the byte cap is hit, a failed or corrupt buffer write, or a superseded
// sample in the fallback in-memory queue.
func (t *telemetry) recordDrop() {
	t.samplesDropped.Add(1)
}

// recordPushRetry records a delivery failure that will be retried: the
// reason is remembered (the board shows it while it is current), but the
// failure counter is left alone. Retried-and-delivered is not a failure, and
// counting every attempt made the counter climb on every backend restart,
// tunnel blip or transient 5xx while no sample was actually lost.
func (t *telemetry) recordPushRetry(err error) {
	msg := err.Error()
	if len(msg) > maxErrorLength {
		msg = msg[:maxErrorLength]
	}
	t.lastError.Store(&msg)
}

// recordPushLost counts one sample that delivery lost for good: a payload the
// server permanently refused (quarantined) or a failed push in the fallback
// in-memory queue, where the sample is consumed and replaced.
func (t *telemetry) recordPushLost(err error) {
	t.failedPushes.Add(1)
	t.recordPushRetry(err)
}

// recordPushOk clears the last-error string: the most recent state of the
// push pipeline is what an operator needs, not ancient history.
func (t *telemetry) recordPushOk() {
	t.lastError.Store(nil)
}

// recordCollectorError counts one collector failure *episode* by name: the
// first failure after a healthy period. A collector that keeps failing (the
// host's nvidia-smi driver mismatch, a missing helper) is one problem,
// not a per-tick event — the old counter grew every five seconds and made the
// board's warning line climb forever. The count rises again only when a
// collector recovered and failed anew.
//
// The names are fixed so the payload map stays small and the board can label
// them.
func (t *telemetry) recordCollectorError(name string) {
	entry, ok := collectorByName[name]
	if !ok {
		return
	}

	t.collectorMu.Lock()
	if t.collectorFailing == nil {
		t.collectorFailing = make(map[string]bool)
	}
	if t.collectorFailing[name] {
		t.collectorMu.Unlock()
		return
	}
	t.collectorFailing[name] = true
	// Set the bit before releasing the mutex: recovery checks it without
	// the lock, and must never miss an episode the map already records.
	t.collectorFailingBits.Or(entry.bit)
	t.collectorMu.Unlock()

	entry.count.Add(1)
}

// recordCollectorRecovered marks a collector healthy again, so its next
// failure counts as a new episode. Collectors call it on their success path
// every tick, so the common case (not failing) is one atomic load and no
// lock.
func (t *telemetry) recordCollectorRecovered(name string) {
	entry, ok := collectorByName[name]
	if !ok {
		return
	}
	if t.collectorFailingBits.Load()&entry.bit == 0 {
		return
	}

	t.collectorMu.Lock()
	if t.collectorFailing != nil {
		delete(t.collectorFailing, name)
	}
	t.collectorFailingBits.And(^entry.bit)
	t.collectorMu.Unlock()
}

// agentInfoSnapshot assembles the self-report that rides every payload.
// Only nonzero collector counters are included, so a healthy agent's block
// stays tiny.
func agentInfoSnapshot() *AgentInfo {
	info := &AgentInfo{
		Version:        version,
		Uptime:         uint64(time.Since(agentStarted).Seconds()),
		SamplesDropped: stats.samplesDropped.Load(),
		FailedPushes:   stats.failedPushes.Load(),
	}
	if p := stats.lastError.Load(); p != nil {
		info.LastError = *p
	}
	info.ClockSkewSeconds = clock.reportSeconds()

	// No collector has failed yet: leave the map nil instead of allocating
	// two maps per 1 Hz push. Only nonzero counters are included, so a
	// healthy agent's block stays tiny.
	var errors map[string]uint64
	for i := range collectorErrorCounters {
		if v := collectorErrorCounters[i].count.Load(); v > 0 {
			if errors == nil {
				errors = make(map[string]uint64, 4)
			}
			errors[collectorErrorCounters[i].name] = v
		}
	}
	info.CollectorErrors = errors

	return info
}
