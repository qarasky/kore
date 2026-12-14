package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestContainerDisplayNameHandlesIncompleteEntries(t *testing.T) {
	cases := []struct {
		name string
		item dockerListItem
		want string
	}{
		{"normal name loses the slash", dockerListItem{ID: "0123456789ab", Names: []string{"/web"}}, "web"},
		{"no names falls back to the id prefix", dockerListItem{ID: "0123456789ab"}, "0123456789ab"},
		{"empty name string falls back", dockerListItem{ID: "0123456789ab", Names: []string{""}}, "0123456789ab"},
		// The audit's fixture: an id shorter than the usual 12-char prefix
		// used to slice out of range and panic.
		{"short id is used whole", dockerListItem{ID: "abc"}, "abc"},
		{"no id at all still yields a label", dockerListItem{}, "unknown"},
	}
	for _, tc := range cases {
		if got := containerDisplayName(tc.item); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// dockerFixtureSocket serves the docker API over a unix socket, returning
// the given containers list. The inspect endpoint answers with a minimal
// record; the stats endpoint 404s (running containers degrade to no stats).
// The socket lives in its own short temp dir: unix socket paths are limited
// to ~104 bytes on macOS, and testing.TempDir() paths are too long there.
func dockerFixtureSocket(t *testing.T, list []map[string]any) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "dsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	path := filepath.Join(dir, "s.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) > len("/v1.43/containers/") && r.URL.Path[len(r.URL.Path)-5:] == "/json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"State":{"Status":"exited","StartedAt":"0001-01-01T00:00:00Z"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return path
}

// slowDockerFixtureSocket serves a containers list whose per-container
// inspect requests take `delay` (or hang forever when `hang`), so the
// collection's parallelism and its overall deadline can be observed.
func slowDockerFixtureSocket(t *testing.T, count int, delay time.Duration, hang bool) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "dsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	path := filepath.Join(dir, "s.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	list := make([]map[string]any, 0, count)
	for i := 0; i < count; i++ {
		list = append(list, map[string]any{
			"Id":    fmt.Sprintf("%012d", i),
			"Names": []any{fmt.Sprintf("/c%d", i)},
			"Image": "img",
			"State": "exited", // exited: no stats request, inspect is the slow part
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, r *http.Request) {
		if hang {
			<-r.Context().Done()
			return
		}
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"State":{"Status":"exited","StartedAt":"0001-01-01T00:00:00Z"}}`))
	})

	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return path
}

// Ten containers with both operations stalling used to keep one pass busy for
// roughly 200 seconds (sequential, 10s per request). The pass runs its
// per-container work on a small pool now, so it finishes in roughly one
// per-request delay per batch.
func TestCollectDockerSocketInspectsContainersInParallel(t *testing.T) {
	path := slowDockerFixtureSocket(t, 8, 250*time.Millisecond, false)

	started := time.Now()
	containers, err := collectDockerSocket(path)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("collectDockerSocket: %v", err)
	}
	if len(containers) != 8 {
		t.Fatalf("got %d containers, want 8", len(containers))
	}
	// Serial would be ~2s; four workers need ~500ms.
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("collection took %s; per-container work is not parallel", elapsed)
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("collection took %s; the fixture delay did not apply", elapsed)
	}
}

// A daemon that lists containers and then never answers must not hold a pass
// (or the sample loop) open: the overall deadline cancels the requests and
// the collector reports failure, so the previous snapshot stays labeled.
func TestCollectDockerSocketRespectsTheCollectionBudget(t *testing.T) {
	original := dockerCollectionBudget
	dockerCollectionBudget = 400 * time.Millisecond
	t.Cleanup(func() { dockerCollectionBudget = original })

	path := slowDockerFixtureSocket(t, 6, 0, true)

	started := time.Now()
	_, err := collectDockerSocket(path)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected a timeout error from a hanging daemon")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("collection returned after %s; the budget did not apply", elapsed)
	}
	if !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("error %q should name the budget", err)
	}
}

// A failed or incomplete pass keeps the previous list and says how old it
// is; a successful pass replaces it and clears the note.
func TestApplyDockerKeepsLastGoodSnapshot(t *testing.T) {
	var collector liveCollector
	first := []Container{{Name: "web", State: "running"}}
	collector.applyDocker(first, nil)
	if collector.dockerError != "" || len(collector.docker) != 1 {
		t.Fatalf("successful pass not applied: %+v", collector.docker)
	}
	collectedAt := collector.dockerAt
	if collectedAt.IsZero() {
		t.Fatal("a successful pass must record its collection time")
	}

	time.Sleep(5 * time.Millisecond)
	collector.applyDocker(nil, errors.New("docker collection exceeded 20s"))
	if len(collector.docker) != 1 || collector.docker[0].Name != "web" {
		t.Fatal("a failed pass must keep the previous container list")
	}
	if collector.dockerAt != collectedAt {
		t.Fatal("a failed pass must not advance the collection time")
	}
	if !strings.Contains(collector.dockerError, "exceeded") || !strings.Contains(collector.dockerError, "ago") {
		t.Fatalf("error %q must name the failure and the age of the kept data", collector.dockerError)
	}
}

// TestCollectDockerSocketCachesInspectMetadata proves the per-container
// inspect call is skipped while the list state and status are unchanged, and
// runs again when the status (health, restart) changes.
func TestCollectDockerSocketCachesInspectMetadata(t *testing.T) {
	dir, err := os.MkdirTemp("", "dsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	listStatus := "Up 2 hours (healthy)"
	inspects := 0

	started := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.43/containers/json", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		status := listStatus
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"Id": "0123456789ab", "Names": []any{"/api"}, "Image": "img",
			"State": "running", "Status": status,
			"Ports": []any{},
		}})
	})
	mux.HandleFunc("/v1.43/containers/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/json") {
			mu.Lock()
			inspects++
			status := "healthy"
			if strings.Contains(listStatus, "(unhealthy)") {
				status = "unhealthy"
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"State":{"Status":"running","StartedAt":"` + started +
				`","Health":{"Status":"` + status + `"}},"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"8080"}]}}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	var newConns atomic.Int64
	server := &http.Server{
		Handler: mux,
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		},
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})

	first, err := collectDockerSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	// The human-readable uptime half of Status ages ("Up 2 hours" -> "Up 3
	// hours") and must not force an inspect; only the health marker matters.
	mu.Lock()
	listStatus = "Up 3 hours (healthy)"
	mu.Unlock()
	second, err := collectDockerSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterTwo := inspects
	mu.Unlock()
	if afterTwo != 1 {
		t.Fatalf("inspect calls = %d for two passes, want 1 (metadata is immutable)", afterTwo)
	}
	for i, containers := range [][]Container{first, second} {
		if len(containers) != 1 {
			t.Fatalf("pass %d: %d containers", i, len(containers))
		}
		c := containers[0]
		if c.Health != "healthy" {
			t.Fatalf("pass %d: health = %q", i, c.Health)
		}
		if len(c.Ports) != 1 || c.Ports[0] != "8080:80" {
			t.Fatalf("pass %d: ports = %v", i, c.Ports)
		}
		if c.Uptime < 7100 || c.Uptime > 7300 {
			t.Fatalf("pass %d: uptime = %d, want ~2h", i, c.Uptime)
		}
	}

	// A health transition is visible in the list Status and forces a fresh
	// inspect; the cached healthy reading must not survive it.
	mu.Lock()
	listStatus = "Up 2 hours (unhealthy)"
	mu.Unlock()
	third, err := collectDockerSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterThree := inspects
	mu.Unlock()
	if afterThree != 2 {
		t.Fatalf("inspect calls = %d after a status change, want 2", afterThree)
	}
	if third[0].Health != "unhealthy" {
		t.Fatalf("health after transition = %q, want unhealthy", third[0].Health)
	}
	if len(third[0].Ports) != 1 || third[0].Ports[0] != "8080:80" {
		t.Fatalf("ports after transition = %v", third[0].Ports)
	}

	// Age the entry past the refresh interval: even with nothing changed in
	// the list, the periodic refresh re-reads inspect.
	key := dockerInspectKey(path, "0123456789ab")
	dockerInspectCache.mu.Lock()
	meta := dockerInspectCache.last[key]
	meta.inspectedAt = time.Now().Add(-dockerInspectRefreshInterval - time.Second)
	dockerInspectCache.last[key] = meta
	dockerInspectCache.mu.Unlock()
	if _, err := collectDockerSocket(path); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterRefresh := inspects
	mu.Unlock()
	if afterRefresh != 3 {
		t.Fatalf("inspect calls = %d after the periodic refresh interval, want 3", afterRefresh)
	}

	// A restart resets the list's uptime to seconds; the cached start time
	// is now wrong and inspect must run again.
	mu.Lock()
	listStatus = "Up 5 seconds (unhealthy)"
	mu.Unlock()
	if _, err := collectDockerSocket(path); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterRestart := inspects
	mu.Unlock()
	if afterRestart != 4 {
		t.Fatalf("inspect calls = %d after a restart, want 4", afterRestart)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("accepted %d unix connections across 5 passes, want 1 (keep-alive)", got)
	}
}

func resetDockerFailuresForTest() {
	dockerHealth.mu.Lock()
	dockerHealth.consecutive = 0
	dockerHealth.nextAttempt = time.Time{}
	dockerHealth.lastErr = nil
	dockerHealth.socket = ""
	dockerHealth.missing = false
	dockerHealth.seen = false
	dockerHealth.mu.Unlock()
}

// isolateDockerDiscovery points every place the collector looks for Docker
// (the system socket, the rootless paths, $DOCKER_HOST and the CLI on $PATH)
// at dir, so a test sees only the Docker it builds there, not the dev box's.
func isolateDockerDiscovery(t *testing.T, dir string) {
	t.Helper()
	oldSocket, oldGlob := defaultSocketPath, rootlessSocketGlob
	defaultSocketPath = filepath.Join(dir, "docker.sock")
	rootlessSocketGlob = filepath.Join(dir, "user", "*", "docker.sock")
	t.Cleanup(func() { defaultSocketPath, rootlessSocketGlob = oldSocket, oldGlob })
	t.Setenv("DOCKER_HOST", "") // restores the original after the test
	os.Unsetenv("DOCKER_HOST")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	resetDockerFailuresForTest()
	t.Cleanup(resetDockerFailuresForTest)
}

// A host that never had Docker (services under systemd, no socket, no CLI)
// reports an empty container list, the way a host without nvidia-smi reports
// no GPU. It used to send "no docker access" forever, so the board showed
// "Container check failing" on a perfectly healthy server.
func TestCollectDockerReportsAHostWithoutDockerAsEmpty(t *testing.T) {
	isolateDockerDiscovery(t, t.TempDir())
	before := stats.dockerErrors.Load()

	for pass := 1; pass <= dockerBackoffAfterFailures+1; pass++ {
		containers, err := collectDocker()
		if err != nil {
			t.Fatalf("pass %d: a host without Docker must not be an error, got %v", pass, err)
		}
		if containers == nil || len(containers) != 0 {
			t.Fatalf("pass %d: containers = %#v, want an empty, non-nil list", pass, containers)
		}
	}
	if got := stats.dockerErrors.Load(); got != before {
		t.Fatalf("docker collector errors went %d -> %d on a host without Docker", before, got)
	}
	if dockerAttemptDue() {
		t.Fatal("a host without Docker must not rescan sockets and $PATH on every pass")
	}
}

// Only "never installed" is quiet. Docker that is present but unreachable,
// configured explicitly, or gone after this run saw it is still a failure.
func TestCollectDockerStillFailsWhenDockerIsBrokenRatherThanAbsent(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"socket file with no daemon behind it", func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "docker.sock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"explicit DOCKER_HOST that does not exist", func(t *testing.T, dir string) {
			t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "missing.sock"))
		}},
		{"daemon seen earlier in this run", func(t *testing.T, dir string) {
			dockerNoteSuccess()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			isolateDockerDiscovery(t, dir)
			tc.setup(t, dir)
			if _, err := collectDocker(); err == nil || !strings.Contains(err.Error(), "no docker access") {
				t.Fatalf("err = %v, want a no docker access failure", err)
			}
		})
	}
}

func TestDockerBacksOffAfterRepeatedFailures(t *testing.T) {
	resetDockerFailuresForTest()
	t.Cleanup(resetDockerFailuresForTest)
	t.Setenv("DOCKER_HOST", "unix:///tmp/does-not-exist-backoff.sock")

	for attempt := 1; attempt <= dockerBackoffAfterFailures; attempt++ {
		if _, err := collectDocker(); err == nil {
			t.Skip("docker unexpectedly reachable in test env")
		}
		if attempt < dockerBackoffAfterFailures && !dockerAttemptDue() {
			t.Fatalf("backed off after %d failures, want %d", attempt, dockerBackoffAfterFailures)
		}
	}
	if dockerAttemptDue() {
		t.Fatalf("%d consecutive failures must back the poll off", dockerBackoffAfterFailures)
	}
	err := dockerBackedOffError()
	if err == nil || !strings.Contains(err.Error(), "/tmp/does-not-exist-backoff.sock") {
		t.Fatalf("backed-off error %q should keep the last reason", err)
	}

	dockerNoteSuccess()
	if !dockerAttemptDue() {
		t.Fatal("a success must clear the backoff")
	}
}

// The audit's reproduction: a daemon response with an empty name list (and
// a short id) must degrade that entry, never panic the collector — this runs
// in a goroutine, and a panic there stops every host's telemetry.
func TestCollectDockerSocketSurvivesNamelessContainers(t *testing.T) {
	path := dockerFixtureSocket(t, []map[string]any{
		{"Id": "abc", "Names": []any{}, "Image": "img", "State": "exited"},
		{"Id": "0123456789ab", "Names": []any{"/web"}, "Image": "nginx", "State": "exited"},
	})

	containers, err := collectDockerSocket(path)
	if err != nil {
		t.Fatalf("collectDockerSocket: %v", err)
	}
	if len(containers) != 2 {
		t.Fatalf("got %d containers, want 2", len(containers))
	}
	if containers[0].Name != "abc" {
		t.Errorf("nameless container name = %q, want the id fallback %q", containers[0].Name, "abc")
	}
	if containers[1].Name != "web" {
		t.Errorf("named container name = %q, want %q", containers[1].Name, "web")
	}
}
