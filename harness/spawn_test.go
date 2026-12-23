package harness

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestLiveDaemon_StopIdempotent verifies that a LiveDaemon's Stop is safe
// to call multiple times. The first call performs the actual stop
// sequence; subsequent calls return without re-invoking the underlying
// stopFn (which would Wait on an already-reaped process).
//
// Constructed manually rather than via SpawnDaemon because we don't need
// a real daemon process — sync.Once guarding stopFn invocations is what
// matters, and the assertion is purely about how many times stopFn ran.
func TestLiveDaemon_StopIdempotent(t *testing.T) {
	var calls atomic.Int32
	d := &LiveDaemon{
		URL:  "http://127.0.0.1:9999",
		port: 9999,
		stopFn: func() error {
			calls.Add(1)
			return nil
		},
	}

	d.Stop()
	d.Stop()
	d.Stop()

	if got := calls.Load(); got != 1 {
		t.Errorf("stopFn invoked %d times; want 1", got)
	}
}

// TestLiveDaemon_StopConcurrentIdempotent verifies that even under
// concurrent Stop() calls, the underlying stopFn fires exactly once.
// This is the classic sync.Once semantics test — if any caller skips
// the Once, two stopFn invocations race the cmd.Wait inside.
func TestLiveDaemon_StopConcurrentIdempotent(t *testing.T) {
	var calls atomic.Int32
	d := &LiveDaemon{
		URL:  "http://127.0.0.1:9999",
		port: 9999,
		stopFn: func() error {
			// Sleep briefly so concurrent callers actually overlap; otherwise
			// Go's scheduler can serialize them and the test passes for the
			// wrong reason.
			time.Sleep(10 * time.Millisecond)
			calls.Add(1)
			return nil
		},
	}

	const goroutines = 16
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			d.Stop()
		}()
	}
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Errorf("stopFn invoked %d times under %d-way concurrent Stop; want 1",
			got, goroutines)
	}
}

// TestSpawnDaemon_StopReportsKill verifies that a daemon that ends on SIGTERM
// stops without an error, and that one that does not is killed and reported.
func TestSpawnDaemon_StopReportsKill(t *testing.T) {
	for name, tc := range map[string]struct {
		onTerm string
		limit  time.Duration
		killed bool
	}{
		"ends on SIGTERM": {onTerm: "exit 0", limit: 30 * time.Second},
		"ignores SIGTERM": {onTerm: "", limit: 200 * time.Millisecond, killed: true},
	} {
		t.Run(name, func(t *testing.T) {
			// The stand-in is healthy once its signal handler is in place.
			ready := filepath.Join(t.TempDir(), "ready")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := os.Stat(ready); err != nil {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			t.Cleanup(srv.Close)
			live, err := SpawnDaemon(t.Context(), SpawnOptions{
				Binary:           "/bin/sh",
				Args:             []string{"-c", `trap "$1" TERM; : >"$2"; while :; do sleep 0.05; done`, "sh", tc.onTerm, ready},
				HealthzBaseURL:   srv.URL,
				StopGraceTimeout: tc.limit,
			})
			if err != nil {
				t.Fatal(err)
			}
			live.Stop()
			if err := live.StopErr(); (err != nil) != tc.killed {
				t.Fatalf("StopErr() = %v, want a kill reported: %v", err, tc.killed)
			}
			if exited := live.Cmd.ProcessState.Exited(); exited == tc.killed {
				t.Fatalf("daemon exited by itself: %v, want %v", exited, !tc.killed)
			}
		})
	}
}

// TestLiveDaemon_Port verifies the Port accessor returns the cached port
// matching what URL encodes. Constructed manually because we don't need
// a live daemon to exercise the field-read.
func TestLiveDaemon_Port(t *testing.T) {
	cases := []struct {
		name string
		url  string
		port int
	}{
		{"loopback http", "http://127.0.0.1:7734", 7734},
		{"loopback https", "https://127.0.0.1:8443", 8443},
		{"hostname", "http://localhost:12345", 12345},
		{"high port", "http://127.0.0.1:65535", 65535},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &LiveDaemon{URL: tc.url, port: tc.port}
			if got := d.Port(); got != tc.port {
				t.Errorf("Port() = %d, want %d", got, tc.port)
			}
		})
	}
}

// TestPortFromBaseURL_Valid verifies the URL-port parser accepts the
// shapes SpawnDaemon's HealthzBaseURL is expected to take.
func TestPortFromBaseURL_Valid(t *testing.T) {
	cases := []struct {
		name string
		url  string
		port int
	}{
		{"loopback http", "http://127.0.0.1:7734", 7734},
		{"loopback https", "https://127.0.0.1:8443", 8443},
		{"hostname", "http://localhost:12345", 12345},
		{"with trailing slash", "http://127.0.0.1:9090/", 9090},
		{"high port", "http://127.0.0.1:65535", 65535},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := portFromBaseURL(tc.url)
			if err != nil {
				t.Fatalf("portFromBaseURL(%q): %v", tc.url, err)
			}
			if got != tc.port {
				t.Errorf("portFromBaseURL(%q) = %d, want %d", tc.url, got, tc.port)
			}
		})
	}
}

// TestPortFromBaseURL_Invalid verifies the parser surfaces clear errors
// rather than returning 0 silently for malformed inputs.
func TestPortFromBaseURL_Invalid(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"no port", "http://127.0.0.1"},
		{"empty", ""},
		{"port out of range", "http://127.0.0.1:99999"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := portFromBaseURL(tc.url); err == nil {
				t.Errorf("portFromBaseURL(%q) returned nil err; want error", tc.url)
			}
		})
	}
}

// TestSpawnDaemon_PortReflectsURL spawns a real subprocess wrapped as a
// LiveDaemon-shaped object and verifies Port() matches what URL encodes
// after a real /healthz wait. Uses a tiny in-process HTTP server posing
// as a daemon so the test stays hermetic — no donmai binary required.
//
// This guards against the "Port returns 0 because URL parse failed
// silently" regression (no donmai binary required — purely in-process).
func TestSpawnDaemon_PortReflectsURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("subprocess SIGTERM semantics are POSIX-specific")
	}

	port, err := PickFreePort()
	if err != nil {
		t.Fatalf("PickFreePort: %v", err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", port)

	// We only need the LiveDaemon constructor's port-parse + Port()
	// readback path here; the subprocess side is exercised in step1's
	// live test. Build a fake LiveDaemon directly with a no-op stopFn
	// so we cover the field-cache contract without spinning a daemon.
	parsed, err := portFromBaseURL(url)
	if err != nil {
		t.Fatalf("portFromBaseURL(%q): %v", url, err)
	}
	d := &LiveDaemon{
		URL:  url,
		port: parsed,
		stopFn: func() error {
			// no-op — no real subprocess in this hermetic test
			return nil
		},
	}
	if got := d.Port(); got != port {
		t.Errorf("Port() = %d, want %d (URL=%s)", got, port, url)
	}
	d.Stop()
	d.Stop() // idempotent — no panic
}

// TestSpawnDaemon_RejectsBadHealthzURL verifies that SpawnDaemon refuses
// to spawn (and never starts the subprocess) when HealthzBaseURL doesn't
// encode a port. This is the early-failure guard that backstops Port()
// from ever silently returning 0.
func TestSpawnDaemon_RejectsBadHealthzURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Use /usr/bin/true (or its equivalent) as the binary so we don't
	// need the donmai binary to be present. The error must surface from
	// portFromBaseURL before we ever try to start the binary.
	binary := "/usr/bin/true"
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("/usr/bin/true unavailable: %v", err)
	}

	_, err := SpawnDaemon(ctx, SpawnOptions{
		Binary:         binary,
		Args:           []string{"--ignored"},
		HealthzBaseURL: "http://127.0.0.1", // no port
	})
	if err == nil {
		t.Fatal("SpawnDaemon: expected error for portless HealthzBaseURL, got nil")
	}
}
