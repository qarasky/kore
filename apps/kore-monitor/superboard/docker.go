package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The agent only reads; it never creates, starts, or stops anything, which
// is worth stating because the socket is root-equivalent and whoever audits
// this will ask.
//
// The system socket and the rootless sockets under /run/user are vars, not
// consts, only so tests can point discovery at a temp dir.
var (
	defaultSocketPath  = "/var/run/docker.sock"
	rootlessSocketGlob = "/run/user/*/docker.sock"
)

// dockerCollectionWorkers bounds how many containers are inspected at once.
// The per-request timeout is 10s and a pass used to walk containers
// sequentially (inspect, then stats): ten running containers against a
// stalling daemon kept one pass busy for roughly 200 seconds while the 10s
// refresh loop republished the previous snapshot under a fresh timestamp.
const dockerCollectionWorkers = 4

// dockerCollectionBudget bounds one whole collection pass. A daemon that
// cannot answer inside it is not providing current data; the collector keeps
// the previous snapshot and says how old it is rather than pretending.
// Variable so tests can shrink it.
var dockerCollectionBudget = 20 * time.Second

// dockerInspectRefreshInterval is how often inspect metadata is re-read even
// when nothing the list response shows has changed. Ports and the start time
// are fixed for a container's lifetime; health is carried by the list
// response's Status, so a change there (starting -> healthy, healthy ->
// unhealthy) triggers a fresh inspect. The periodic refresh covers a daemon
// that changes something without reflecting it in the list.
const dockerInspectRefreshInterval = 5 * time.Minute

// Docker polling backs off when no daemon is reachable, the way gpuHealth
// backs off from a broken nvidia-smi: otherwise discovery globs
// /run/user/*/docker.sock and scans $PATH for the CLI every ten seconds
// forever. A host with no Docker installed at all is not failing; like a
// host without nvidia-smi it only waits dockerMissingRecheck before looking
// again, so Docker installed later is picked up within minutes.
const (
	dockerBackoffAfterFailures = 3
	dockerBackoffInterval      = 5 * time.Minute
	dockerMissingRecheck       = 10 * time.Minute
)

// dockerHealth tracks consecutive failures, the current backoff and the
// socket that worked last, so subsequent polls can try it first and the
// "using X over empty Y" line is logged only when the choice changes.
var dockerHealth = struct {
	mu          sync.Mutex
	consecutive int
	nextAttempt time.Time
	lastErr     error
	socket      string
	// missing: the last pass found no Docker installed at all (no socket,
	// no CLI). That is a host without Docker, not a failing collector.
	missing bool
	// seen: a daemon answered at least once in this run. Docker that then
	// disappears is reported as a failure, never as "not installed".
	seen bool
}{}

// dockerClientCache keeps one client (and with it one connection pool) per
// socket path. Rebuilding the transport every ten seconds threw away the
// keep-alive connections, so every poll paid a fresh Unix-socket dial for the
// list plus one per worker.
const dockerClientCacheSize = 8

var dockerClients = struct {
	mu     sync.Mutex
	byPath map[string]*dockerClient
}{byPath: make(map[string]*dockerClient)}

// dockerClientFor returns the persistent client for a socket path, creating
// it on first use. Evicted clients close their idle connections.
func dockerClientFor(socketPath string) *dockerClient {
	dockerClients.mu.Lock()
	defer dockerClients.mu.Unlock()

	if client, ok := dockerClients.byPath[socketPath]; ok {
		return client
	}
	if len(dockerClients.byPath) >= dockerClientCacheSize {
		for path, old := range dockerClients.byPath {
			old.http.CloseIdleConnections()
			pruneDockerInspectCache(path, nil)
			delete(dockerClients.byPath, path)
			break
		}
	}
	client := newDockerClient(socketPath)
	dockerClients.byPath[socketPath] = client
	return client
}

// dockerAttemptDue reports whether the daemon should be polled now.
func dockerAttemptDue() bool {
	dockerHealth.mu.Lock()
	defer dockerHealth.mu.Unlock()
	return !time.Now().Before(dockerHealth.nextAttempt)
}

// dockerPreferredSocket is the socket that answered last, tried before full
// discovery while it keeps working.
func dockerPreferredSocket() string {
	dockerHealth.mu.Lock()
	defer dockerHealth.mu.Unlock()
	return dockerHealth.socket
}

// dockerForgetSocket drops a remembered socket (it failed): the next poll
// runs full discovery again.
func dockerForgetSocket(socketPath string) {
	dockerHealth.mu.Lock()
	if dockerHealth.socket == socketPath {
		dockerHealth.socket = ""
	}
	dockerHealth.mu.Unlock()
}

// dockerClearSocket forgets the remembered socket whatever it was.
func dockerClearSocket() {
	dockerHealth.mu.Lock()
	dockerHealth.socket = ""
	dockerHealth.mu.Unlock()
}

// dockerSelectSocket remembers the socket containers came from and logs only
// when that choice changes. The old code logged every pass on a rootless
// host, where an empty system daemon is discovered before the real one.
func dockerSelectSocket(socketPath string, containers int, emptyFirst string) {
	dockerHealth.mu.Lock()
	changed := dockerHealth.socket != socketPath
	dockerHealth.socket = socketPath
	dockerHealth.mu.Unlock()

	if !changed || containers == 0 {
		return
	}
	if emptyFirst != "" && emptyFirst != socketPath {
		log.Printf("docker: using %s (%d containers) over empty %s", socketPath, containers, emptyFirst)
	} else {
		log.Printf("docker: using %s (%d containers)", socketPath, containers)
	}
}

// dockerNoteFailure records one failed pass and backs off after a few in a
// row. The last error is kept so a backed-off pass still reports why.
func dockerNoteFailure(err error) {
	dockerHealth.mu.Lock()
	defer dockerHealth.mu.Unlock()
	dockerHealth.consecutive++
	dockerHealth.lastErr = err
	dockerHealth.missing = false
	if dockerHealth.consecutive >= dockerBackoffAfterFailures {
		dockerHealth.nextAttempt = time.Now().Add(dockerBackoffInterval)
	}
}

// dockerNoteSuccess clears the failure episode and the backoff.
func dockerNoteSuccess() {
	dockerHealth.mu.Lock()
	dockerHealth.consecutive = 0
	dockerHealth.nextAttempt = time.Time{}
	dockerHealth.lastErr = nil
	dockerHealth.missing = false
	dockerHealth.seen = true
	dockerHealth.mu.Unlock()
}

// dockerNoteMissing handles a host with no Docker installed: not a failure,
// so no error counter and no dockerError, but discovery waits
// dockerMissingRecheck before globbing sockets and scanning $PATH again. The
// first such pass is logged once, so the journal says why there are no
// containers.
func dockerNoteMissing() {
	dockerHealth.mu.Lock()
	first := !dockerHealth.missing
	dockerHealth.consecutive = 0
	dockerHealth.lastErr = nil
	dockerHealth.missing = true
	dockerHealth.nextAttempt = time.Now().Add(dockerMissingRecheck)
	dockerHealth.mu.Unlock()

	stats.recordCollectorRecovered("docker")
	if first {
		log.Printf("docker: not installed (no socket, no CLI), checking again every %s", dockerMissingRecheck)
	}
}

// dockerKnownMissing reports whether the last pass found no Docker installed.
func dockerKnownMissing() bool {
	dockerHealth.mu.Lock()
	defer dockerHealth.mu.Unlock()
	return dockerHealth.missing
}

// errDockerCLIMissing is collectDockerPS's answer when there is no docker
// binary on $PATH at all, as opposed to a CLI that is there but fails.
var errDockerCLIMissing = errors.New("docker CLI not installed")

// dockerNotInstalled reports whether a failed pass means this host has no
// Docker at all: no file at any discovery path and no CLI on $PATH. A socket
// file that exists but does not answer, an explicit DOCKER_HOST (configuration
// says Docker should be there) and a daemon this run has already seen all
// stay failures: Docker that is broken or vanished is news, Docker that was
// never installed is not.
func dockerNotInstalled(explicit bool, psErr error) bool {
	if explicit || !errors.Is(psErr, errDockerCLIMissing) {
		return false
	}
	dockerHealth.mu.Lock()
	seen := dockerHealth.seen
	dockerHealth.mu.Unlock()
	if seen {
		return false
	}
	for _, socketPath := range dockerSocketPaths() {
		// Lstat, not Stat: a dangling symlink is leftover configuration,
		// which is worth reporting rather than calling the host Docker-free.
		if _, err := os.Lstat(socketPath); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// dockerBackedOffError reports the cached reason while polling is paused.
func dockerBackedOffError() error {
	dockerHealth.mu.Lock()
	defer dockerHealth.mu.Unlock()
	wait := time.Until(dockerHealth.nextAttempt).Round(time.Second)
	if dockerHealth.lastErr != nil {
		return fmt.Errorf("%w (retrying in %s)", dockerHealth.lastErr, wait)
	}
	return fmt.Errorf("docker unavailable (retrying in %s)", wait)
}

// dockerSocketPaths are tried in order. DOCKER_HOST wins when set
// (unix:// only — TCP daemons are out of scope for v1); then the standard
// location, then the rootless one. A hardcoded single path is how agents go
// blind on rootless boxes while insisting everything is fine.
func dockerSocketPaths() []string {
	if host, ok := os.LookupEnv("DOCKER_HOST"); ok {
		if rest, found := strings.CutPrefix(host, "unix://"); found {
			return []string{rest}
		}
		log.Printf("warning: DOCKER_HOST %q is not a unix socket, ignoring", host)
	}

	paths := []string{defaultSocketPath}

	// Rootless daemons live under the user's runtime dir, not the system
	// path. This is the miss that blinds agents on exactly the kind of box
	// that runs rootless Docker: /var/run/docker.sock exists but belongs to
	// an empty system daemon.
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "docker.sock"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		rootless := filepath.Join(home, ".docker", "run", "docker.sock")
		if rootless != defaultSocketPath {
			paths = append(paths, rootless)
		}
	}
	if matches, err := filepath.Glob(rootlessSocketGlob); err == nil {
		paths = append(paths, matches...)
	}

	return paths
}

// dockerListItem is the subset of /containers/json we care about.
type dockerListItem struct {
	ID     string   `json:"Id"`
	Names  []string `json:"Names"`
	Image  string   `json:"Image"`
	State  string   `json:"State"`
	Status string   `json:"Status"`
	Ports  []struct {
		IP          string `json:"IP"`
		PrivatePort uint16 `json:"PrivatePort"`
		PublicPort  uint16 `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
}

// dockerInspect is the subset of /containers/{id}/json we care about.
type dockerInspect struct {
	Config struct {
		Healthcheck *struct{} `json:"Healthcheck"`
	} `json:"Config"`
	State struct {
		Status    string `json:"Status"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
	} `json:"NetworkSettings"`
}

// containerStatsRaw is the subset of /containers/{id}/stats we need. One
// one-shot read carries cumulative CPU counters and current memory; CPU
// percentage needs the delta against the previous read, which we keep
// ourselves because one-shot responses are ten seconds apart.
type containerStatsRaw struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64   `json:"system_cpu_usage"`
		OnlineCPUs  uint32   `json:"online_cpus"`
		PercpuUsage []uint64 `json:"percpu_usage"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// containerCPUSample is one cumulative CPU read for one container.
type containerCPUSample struct {
	total  uint64
	system uint64
}

// dockerStatsCache remembers the previous cumulative CPU counters per
// container so the next 10s refresh can compute a utilization percentage.
var dockerStatsCache = struct {
	mu   sync.Mutex
	last map[string]containerCPUSample
}{last: make(map[string]containerCPUSample)}

// dockerInspectCacheEntry is one container's inspect metadata plus the list
// fields it was read under. State and the list's health marker decide
// freshness together with a restart check and the periodic interval: the
// human-readable "Up 2 hours" half of Status changes as uptime grows and must
// not force a re-inspect.
type dockerInspectCacheEntry struct {
	state       string
	listHealth  string
	startedAt   string
	health      string
	ports       []string
	inspectedAt time.Time
}

// dockerInspectCache is keyed by socket path and container id: two daemons
// (a system and a rootless one, or DOCKER_HOST changing) can enumerate
// containers independently, and tests use throwaway sockets.
var dockerInspectCache = struct {
	mu   sync.Mutex
	last map[string]dockerInspectCacheEntry
}{last: make(map[string]dockerInspectCacheEntry)}

// dockerInspectKey scopes a container id to the daemon that reported it.
func dockerInspectKey(socketPath, id string) string {
	return socketPath + "\x00" + id
}

// dockerListHealth extracts Docker's health marker from a list Status
// ("Up 3 days (healthy)", "Up 2 minutes (health: starting)"). Empty means the
// container has no healthcheck or has not reported one yet.
func dockerListHealth(status string) string {
	switch {
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	default:
		return ""
	}
}

// dockerInspectCached returns the cached metadata when it is still safe to
// use: same list state and health marker, no sign of a restart, and the
// periodic refresh not yet due.
func dockerInspectCached(socketPath string, item dockerListItem) (dockerInspectCacheEntry, bool) {
	dockerInspectCache.mu.Lock()
	meta, ok := dockerInspectCache.last[dockerInspectKey(socketPath, item.ID)]
	dockerInspectCache.mu.Unlock()
	if !ok || meta.state != item.State || meta.listHealth != dockerListHealth(item.Status) {
		return dockerInspectCacheEntry{}, false
	}
	if meta.restarted(item.Status, time.Now()) {
		return dockerInspectCacheEntry{}, false
	}
	if time.Since(meta.inspectedAt) >= dockerInspectRefreshInterval {
		return dockerInspectCacheEntry{}, false
	}
	return meta, true
}

// restarted reports whether the list's "Up <duration>" is drastically
// younger than the cached start time. Docker's wording rounds and grows with
// the container, so normal ageing never looks like a restart; a restart drops
// it back to seconds. The 5-minute refresh bounds the error for restarts too
// short to tell apart.
func (meta dockerInspectCacheEntry) restarted(status string, now time.Time) bool {
	started, err := time.Parse(time.RFC3339, meta.startedAt)
	if err != nil || started.Year() < 1970 {
		// "0001-01-01T00:00:00Z" is Docker's zero value for a container
		// that never started; it carries no restart information.
		return false
	}
	expected := now.Sub(started).Seconds()
	if expected <= 0 {
		return false
	}
	listed := parseDockerUpTime(status)
	return listed > 0 && float64(listed)*2 < expected
}

// dockerStoreInspect records one successful inspect. Ports are parsed once
// here; the cached slice is copied before a caller appends to it.
func dockerStoreInspect(socketPath string, item dockerListItem, insp *dockerInspect) dockerInspectCacheEntry {
	meta := dockerInspectCacheEntry{
		state:       item.State,
		listHealth:  dockerListHealth(item.Status),
		startedAt:   insp.State.StartedAt,
		inspectedAt: time.Now(),
	}
	// Health is meaningful only while running: a stopped container keeps
	// its last health status, which would otherwise paint an exited box as
	// "unhealthy" instead of merely stopped.
	if insp.State.Status == "running" && insp.State.Health != nil {
		meta.health = insp.State.Health.Status
	}
	for containerPort, bindings := range insp.NetworkSettings.Ports {
		private := strings.Split(containerPort, "/")[0]
		if len(bindings) == 0 {
			meta.ports = append(meta.ports, private)
			continue
		}
		for _, b := range bindings {
			meta.ports = append(meta.ports, fmt.Sprintf("%s:%s", b.HostPort, private))
		}
	}

	dockerInspectCache.mu.Lock()
	dockerInspectCache.last[dockerInspectKey(socketPath, item.ID)] = meta
	dockerInspectCache.mu.Unlock()
	return meta
}

// pruneDockerInspectCache forgets containers that no longer appear on this
// socket, so the map cannot grow with container churn.
func pruneDockerInspectCache(socketPath string, seen map[string]bool) {
	prefix := socketPath + "\x00"
	dockerInspectCache.mu.Lock()
	defer dockerInspectCache.mu.Unlock()
	for key := range dockerInspectCache.last {
		if strings.HasPrefix(key, prefix) && !seen[strings.TrimPrefix(key, prefix)] {
			delete(dockerInspectCache.last, key)
		}
	}
}

// dockerStatsLog and dockerInspectLog log one failure per container per
// episode: a container that cannot be measured or inspected every ten
// seconds must not spam the journal, but the first occurrence (and the
// recovery) is worth seeing. Both are pruned with the stats cache, so
// container churn cannot grow them.
var (
	dockerStatsLog   episodeLog
	dockerInspectLog episodeLog
)

// containerCPUPercent converts two cumulative CPU reads into Docker's
// convention: percent of a single core, so a container using four cores
// reads 400%. A system counter that did not advance (no elapsed time) or a
// container counter that went backwards (restart) yields 0 — the caller
// treats "no valid delta" as unknown, never as a reading.
func containerCPUPercent(prevTotal, prevSystem, curTotal, curSystem uint64, cores int) float64 {
	if cores < 1 {
		cores = 1
	}
	if curSystem <= prevSystem || curTotal < prevTotal {
		return 0
	}
	return float64(curTotal-prevTotal) / float64(curSystem-prevSystem) * float64(cores) * 100
}

// containerMemoryUsage returns the container's working-set bytes and, when
// the limit is meaningful, the percentage of it. Docker's raw usage
// includes page cache; cache (cgroup v1) or inactive_file (cgroup v2) is
// subtracted, as docker stats does. A limit above 1<<60 is the cgroup v2
// "no limit" sentinel: a percentage against it would be meaningless.
func containerMemoryUsage(usage, limit uint64, stats map[string]uint64) (uint64, *float64) {
	cache := stats["cache"]
	if cache == 0 {
		cache = stats["inactive_file"]
	}
	used := uint64(0)
	if usage > cache {
		used = usage - cache
	}
	if limit > 0 && limit < 1<<60 {
		percent := float64(used) / float64(limit) * 100
		return used, &percent
	}
	return used, nil
}

// buildContainerStats turns one stats read into the payload block,
// computing CPU against the previous read and memory against the limit.
func buildContainerStats(id string, raw *containerStatsRaw) *ContainerStats {
	cores := int(raw.CPUStats.OnlineCPUs)
	if cores == 0 {
		cores = len(raw.CPUStats.PercpuUsage)
	}

	cur := containerCPUSample{
		total:  raw.CPUStats.CPUUsage.TotalUsage,
		system: raw.CPUStats.SystemUsage,
	}
	dockerStatsCache.mu.Lock()
	prev, ok := dockerStatsCache.last[id]
	dockerStatsCache.last[id] = cur
	dockerStatsCache.mu.Unlock()

	out := &ContainerStats{}
	if ok && cur.system > prev.system && cur.total >= prev.total {
		percent := containerCPUPercent(prev.total, prev.system, cur.total, cur.system, cores)
		out.CPUPercent = &percent
	}
	out.MemUsed, out.MemPercent = containerMemoryUsage(raw.MemoryStats.Usage, raw.MemoryStats.Limit, raw.MemoryStats.Stats)
	out.MemLimit = raw.MemoryStats.Limit
	return out
}

// pruneDockerStatsCache forgets containers that no longer appear, so the
// map cannot grow with churn.
func pruneDockerStatsCache(seen map[string]bool) {
	keep := func(id string) bool { return seen[id] }
	dockerStatsLog.prune(keep)
	dockerInspectLog.prune(keep)
	dockerStatsCache.mu.Lock()
	defer dockerStatsCache.mu.Unlock()
	for id := range dockerStatsCache.last {
		if !seen[id] {
			delete(dockerStatsCache.last, id)
		}
	}
}

// containerStats fetches one one-shot stats read for a container.
func (c *dockerClient) containerStats(ctx context.Context, id string) (*containerStatsRaw, error) {
	var stats containerStatsRaw
	if err := c.get(ctx, "/v1.43/containers/"+id+"/stats?stream=false&one-shot=true", &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

// containerUptime converts a Docker StartedAt timestamp (RFC3339) into
// seconds since start. 0 means unknown — never a wrong number.
func containerUptime(startedAt string) uint64 {
	if startedAt == "" {
		return 0
	}
	started, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		return 0
	}
	seconds := time.Since(started).Seconds()
	if seconds < 0 {
		return 0
	}
	return uint64(seconds)
}

// dockerClient talks to the daemon over its Unix socket with the standard
// library only. The full docker client library is a large dependency for two
// GET endpoints, and pinning its API version matrix is its own maintenance
// burden. If the surface ever grows past list + inspect, revisit.
//
// Clients are cached per socket (dockerClientFor): the transport owns the
// keep-alive pool, so reusing it lets the next poll reuse the connection
// instead of dialling the Unix socket for every request.
type dockerClient struct {
	http   *http.Client
	socket string
}

func newDockerClient(socketPath string) *dockerClient {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socketPath)
		},
		// Four workers fetch inspect and stats concurrently; without this
		// the transport keeps only two idle connections per host and
		// re-dials the rest every poll.
		MaxIdleConnsPerHost: dockerCollectionWorkers,
		IdleConnTimeout:     30 * time.Second,
	}

	return &dockerClient{
		http:   &http.Client{Transport: transport, Timeout: 10 * time.Second},
		socket: socketPath,
	}
}

func (c *dockerClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Every response is drained before its body is closed, error paths
	// included: an undrained body leaves the Unix-socket connection
	// unusable and the next poll dials again.
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("docker API %s: %s", path, resp.Status)
	}

	err = json.NewDecoder(resp.Body).Decode(out)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return err
}

// collectDocker lists containers with state, health, ports and uptime.
//
// Socket first: structured data, no CLI dependency. `docker ps` is the
// fallback when no socket is reachable — same daemon, same permissions, but
// worth trying because the failure modes differ (a missing CLI binary vs. a
// missing socket). Both paths answer "what is running, is it healthy, how
// long has it been up".
//
// No stats streaming in v1: per-container CPU/mem needs the stats endpoint
// held open per container, which is heavier on both ends.
//
// A host with no Docker installed at all returns an empty list and no error:
// "no Docker" is a fact about the host, like no GPU, not a failing check.
func collectDocker() ([]Container, error) {
	if !dockerAttemptDue() {
		// No daemon answered the last few passes, or the host has no
		// Docker: don't glob /run/user/*/docker.sock or scan $PATH for the
		// CLI every 10s. A failure keeps reporting its cached reason.
		if dockerKnownMissing() {
			return []Container{}, nil
		}
		return nil, dockerBackedOffError()
	}

	var errs []string
	var firstSuccess []Container
	firstPath := ""

	// The socket that answered last is tried before discovery, so a host
	// with Docker skips the glob and the $PATH scan entirely. DOCKER_HOST
	// is explicit configuration: when it is set, discovery (which returns
	// exactly that path) stays authoritative.
	_, explicit := os.LookupEnv("DOCKER_HOST")
	skipPath := ""
	if !explicit {
		if preferred := dockerPreferredSocket(); preferred != "" {
			skipPath = preferred
			containers, err := collectDockerSocket(preferred)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", preferred, err))
				dockerForgetSocket(preferred)
			} else if len(containers) > 0 {
				dockerNoteSuccess()
				dockerSelectSocket(preferred, len(containers), "")
				return containers, nil
			} else {
				firstSuccess, firstPath = containers, preferred
			}
		}
	}

	// Every reachable socket is queried: the first path in discovery order
	// is often an empty system daemon on rootless boxes, and "reachable"
	// must not win over "has containers". First non-empty success wins;
	// otherwise the first success stands; otherwise the ps fallback.
	for _, socketPath := range dockerSocketPaths() {
		if skipPath != "" && socketPath == skipPath {
			continue // already tried above
		}
		containers, err := collectDockerSocket(socketPath)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", socketPath, err))
			continue
		}
		if firstSuccess == nil {
			firstSuccess = containers
			firstPath = socketPath
		}
		if len(containers) > 0 {
			dockerNoteSuccess()
			dockerSelectSocket(socketPath, len(containers), firstPath)
			return containers, nil
		}
	}

	if firstSuccess != nil {
		dockerNoteSuccess()
		dockerSelectSocket(firstPath, 0, "")
		return firstSuccess, nil
	}

	containers, err := collectDockerPS()
	if err == nil {
		dockerNoteSuccess()
		dockerClearSocket()
		stats.recordCollectorRecovered("docker")
		return containers, nil
	}
	if dockerNotInstalled(explicit, err) {
		dockerClearSocket()
		dockerNoteMissing()
		return []Container{}, nil
	}
	errs = append(errs, fmt.Sprintf("docker ps: %v", err))

	err = fmt.Errorf("no docker access (%s)", strings.Join(errs, "; "))
	dockerNoteFailure(err)
	stats.recordCollectorError("docker")
	return nil, err
}

// containerDisplayName labels one list entry as well as the entry allows.
//
// The daemon is allowed to return an entry with an empty name list (the
// audit fixture returned Names: []) and ids are allowed to be shorter than
// the 12-character prefix Docker usually sends. Indexing or slicing blind
// panicked this collector, which runs in a goroutine, so one incomplete
// entry terminated the whole agent and every host's telemetry with it.
func containerDisplayName(item dockerListItem) string {
	if len(item.Names) > 0 && item.Names[0] != "" {
		return strings.TrimPrefix(item.Names[0], "/")
	}
	if len(item.ID) >= 12 {
		return item.ID[:12]
	}
	if item.ID != "" {
		return item.ID
	}
	return "unknown"
}

// collectDockerSocket lists containers and enriches them under one deadline.
//
// The whole pass is bounded (dockerCollectionBudget) and the per-container
// inspect/stats work runs on a small worker pool, so a stalling daemon costs
// one budget instead of 20s per container. Cancellation propagates into the
// in-flight requests: on expiry this returns an error and the collector keeps
// its previous snapshot rather than publishing a half-collected one as
// current.
func collectDockerSocket(socketPath string) ([]Container, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerCollectionBudget)
	defer cancel()

	client := dockerClientFor(socketPath)

	var list []dockerListItem
	if err := client.get(ctx, "/v1.43/containers/json?all=1", &list); err != nil {
		return nil, err
	}

	out := make([]Container, len(list))
	seen := make(map[string]bool, len(list))
	for _, item := range list {
		seen[item.ID] = true
	}

	// Each container's inspect and stats are independent; four workers keep
	// the deadline meaningful on a multi-container host while staying gentle
	// on the daemon.
	work := make(chan int)
	var wg sync.WaitGroup
	for worker := 0; worker < dockerCollectionWorkers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range work {
				out[index] = collectDockerContainer(ctx, client, list[index])
			}
		}()
	}
	for index := range list {
		work <- index
	}
	close(work)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("docker collection exceeded %s (%d containers listed)", dockerCollectionBudget, len(list))
	}

	pruneDockerInspectCache(socketPath, seen)
	pruneDockerStatsCache(seen)
	stats.recordCollectorRecovered("docker")

	if out == nil {
		out = []Container{}
	}

	return out, nil
}

// collectDockerContainer enriches one list entry: cached (or freshly
// inspected) metadata for health, ports and uptime, stats for a running
// container's CPU/memory. Failures degrade that container, never the whole
// list.
func collectDockerContainer(ctx context.Context, client *dockerClient, item dockerListItem) Container {
	name := containerDisplayName(item)
	c := Container{
		Name:  name,
		Image: item.Image,
		State: item.State,
	}

	meta, cached := dockerInspectCached(client.socket, item)
	if cached {
		dockerInspectLog.ok(item.ID, "")
	} else {
		var insp dockerInspect
		if err := client.get(ctx, "/v1.43/containers/"+item.ID+"/json", &insp); err != nil {
			dockerInspectLog.fail(item.ID, "warning: docker inspect %s failed (repeats suppressed): %v", name, err)
		} else {
			dockerInspectLog.ok(item.ID, "")
			meta = dockerStoreInspect(client.socket, item, &insp)
			cached = true
		}
	}

	if cached {
		if meta.state == "running" && meta.health != "" {
			c.Health = meta.health
		}
		// StartedAt is fixed for a container's lifetime; deriving uptime
		// from the cached value every tick keeps it accurate without
		// re-reading inspect.
		c.Uptime = containerUptime(meta.startedAt)
		c.Ports = append(c.Ports, meta.ports...)
	}

	// CPU/memory stats for running containers, best-effort: a container
	// that cannot be measured simply carries no stats block, and the
	// first failure per container is logged once.
	if item.State == "running" {
		if raw, err := client.containerStats(ctx, item.ID); err == nil {
			c.Stats = buildContainerStats(item.ID, raw)
			dockerStatsLog.ok(item.ID, "")
		} else {
			dockerStatsLog.fail(item.ID, "warning: docker stats %s failed (repeats suppressed): %v", name, err)
		}
	}

	// Fall back to the list-response ports when inspect gave nothing.
	if len(c.Ports) == 0 {
		for _, p := range item.Ports {
			if p.PublicPort != 0 {
				c.Ports = append(c.Ports, fmt.Sprintf("%d:%d", p.PublicPort, p.PrivatePort))
			} else {
				c.Ports = append(c.Ports, fmt.Sprintf("%d", p.PrivatePort))
			}
		}
	}

	c.Ports = dedupPorts(c.Ports)
	return c
}

// dedupPorts drops repeats while keeping order. Inspect reports one binding
// per family, so dual-stack publishes arrive twice ("3001:3001" over IPv4
// and IPv6) — the board should show the mapping once.
func dedupPorts(ports []string) []string {
	seen := make(map[string]bool, len(ports))
	out := ports[:0]
	for _, p := range ports {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// dockerPSFormat pins the columns we parse. An explicit template keeps new
// Docker versions from rearranging the human table out from under us.
const dockerPSFormat = "{{.ID}}|{{.Names}}|{{.Image}}|{{.State}}|{{.Status}}|{{.Ports}}"

// collectDockerPS shells out to the CLI and parses its table.
//
// Same daemon and same permissions as the socket, so this is not a privilege
// workaround — it is a second chance for environments where the socket path
// is exotic but the CLI knows where to look (DOCKER_HOST, contexts).
func collectDockerPS() ([]Container, error) {
	path, err := exec.LookPath("docker")
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errDockerCLIMissing
	}
	if err != nil {
		return nil, fmt.Errorf("docker CLI: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, err := boundedCommand(ctx, path, "ps", "--no-trunc", "--format", dockerPSFormat).Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}

	var containers []Container
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		containers = append(containers, parseDockerPSLine(line))
	}

	if containers == nil {
		containers = []Container{}
	}

	return containers, nil
}

// parseDockerPSLine parses one --format row: ID|Names|Image|State|Status|Ports.
//
// Status carries health in parentheses ("Up 3 days (healthy)") and uptime in
// words ("Up 3 days", "Up 5 minutes", "Created", "Exited (0) 2 hours ago").
// Health parsing is exact; uptime parsing is best-effort and yields 0 rather
// than a wrong number when the wording surprises us.
func parseDockerPSLine(line string) Container {
	fields := strings.SplitN(line, "|", 6)
	for len(fields) < 6 {
		fields = append(fields, "")
	}

	c := Container{
		Image: fields[2],
		State: fields[3],
	}

	if fields[1] != "" {
		c.Name = strings.TrimPrefix(strings.Split(fields[1], ",")[0], "/")
	} else if len(fields[0]) >= 12 {
		c.Name = fields[0][:12]
	} else {
		c.Name = fields[0]
	}

	status := fields[4]
	c.Health = dockerListHealth(status)

	c.Uptime = parseDockerUpTime(status)

	for _, p := range strings.Split(fields[5], ", ") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// "0.0.0.0:8080->80/tcp" becomes "8080:80".
		if arrow := strings.Index(p, "->"); arrow >= 0 {
			hostPart, containerPart := p[:arrow], p[arrow+2:]
			hostPort := hostPart[strings.LastIndex(hostPart, ":")+1:]
			containerPort := strings.Split(containerPart, "/")[0]
			c.Ports = append(c.Ports, fmt.Sprintf("%s:%s", hostPort, containerPort))
		} else {
			c.Ports = append(c.Ports, strings.Split(p, "/")[0])
		}
	}
	c.Ports = dedupPorts(c.Ports)

	return c
}

// parseDockerUpTime converts "Up ..." durations to seconds. Docker's wording
// is a small closed set (seconds/minutes/hours/days/weeks/months); anything
// else — Created, Restarting, Paused, Exited — is not "up" and yields 0.
func parseDockerUpTime(status string) uint64 {
	if !strings.HasPrefix(status, "Up ") {
		return 0
	}

	rest := strings.TrimPrefix(status, "Up ")
	// "3 days (healthy)" or "About an hour" — isolate the first two words.
	words := strings.Fields(rest)
	if len(words) == 0 {
		return 0
	}

	multipliers := map[string]uint64{
		"second": 1, "seconds": 1,
		"minute": 60, "minutes": 60,
		"hour": 3600, "hours": 3600,
		"day": 86400, "days": 86400,
		"week": 604800, "weeks": 604800,
		"month": 2592000, "months": 2592000,
	}

	amount := 0.0
	unit := ""
	if first := strings.ToLower(words[0]); first == "about" || first == "less" || first == "an" || first == "a" {
		// "About an hour", "Less than a second": find the unit word.
		amount = 1
		for _, w := range words {
			if _, ok := multipliers[strings.ToLower(w)]; ok {
				unit = w
				break
			}
		}
		if unit == "" {
			return 0
		}
	} else {
		n, err := strconv.ParseFloat(words[0], 64)
		if err != nil || len(words) < 2 {
			return 0
		}
		amount = n
		unit = words[1]
	}

	mult, ok := multipliers[strings.ToLower(unit)]
	if !ok {
		return 0
	}

	return uint64(amount * float64(mult))
}
