package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// DefaultStopGraceTimeout is longer than a daemon needs to stop when its
// drainTimeoutSeconds is 5 and a session still runs: 5 s wait for the session,
// up to 10 s for it to end after SIGTERM, 3 s to clean up and 0.5 s to close the
// HTTP server. A daemon killed earlier leaves its session processes behind, and
// they go on writing in its HOME while the test removes it.
const DefaultStopGraceTimeout = 20 * time.Second

// SpawnOptions configures SpawnDaemon.
type SpawnOptions struct {
	// Binary is the absolute path of the daemon-bearing executable
	// (e.g. the result of BuildBinary on donmai's ./cmd/donmai).
	// Required.
	Binary string

	// Args are the daemon-run arguments passed after the binary.
	// Required (typically []string{"daemon", "run", "--port", "<n>",
	// "--skip-wizard"}).
	Args []string

	// Env is the environment passed to the spawned process. If nil,
	// SpawnDaemon supplies a hermetic default scoped to HomeDir.
	// Callers wanting custom env (e.g. DONMAI_DAEMON_FORCE_STUB=1)
	// should build their own slice and pass it here.
	Env []string

	// HomeDir is the isolated HOME the daemon should read/write under.
	// Used when Env is nil to construct the default hermetic env. Also
	// used to scope XDG_CONFIG_HOME and the daemon's log directory.
	// Typical value is t.TempDir().
	HomeDir string

	// LogSink, when non-nil, receives the daemon's combined stdout+stderr.
	// Pass a *LogTail to retain the trailing N bytes for failure-mode
	// diagnostics. If nil, daemon output is discarded — useful when the
	// caller only cares about /healthz reaching 200.
	LogSink io.Writer

	// HealthzBaseURL is the base URL SpawnDaemon polls /healthz against.
	// Required (typically "http://127.0.0.1:<port>" using PickFreePort).
	HealthzBaseURL string

	// HealthzTimeout caps how long SpawnDaemon waits for /healthz to
	// return 200 before declaring the daemon dead. Zero defaults to 30s.
	HealthzTimeout time.Duration

	// StopGraceTimeout caps how long the returned LiveDaemon.Stop waits
	// after SIGTERM before sending SIGKILL. Zero defaults to
	// DefaultStopGraceTimeout.
	StopGraceTimeout time.Duration
}

// LiveDaemon wraps a spawned daemon child process under harness control.
// Callers MUST call Stop (typically via defer) to clean up the subprocess.
//
// Stop is idempotent: the first call performs the actual SIGTERM/wait/SIGKILL
// sequence; subsequent calls are no-ops. This lets test code call Stop
// explicitly (e.g. for graceful-shutdown subtests) AND register it via
// t.Cleanup without a hand-rolled boolean guard.
//
// Port reports the daemon's bound TCP port, parsed once from URL at
// construction time. Consumers that previously parsed the port out of
// URL by hand should call Port() instead.
type LiveDaemon struct {
	// Cmd is the exec.Cmd handle for the running daemon process.
	Cmd *exec.Cmd

	// URL is the base URL the daemon is bound to (matches
	// SpawnOptions.HealthzBaseURL).
	URL string

	// port is parsed from URL at construction. Cached so Port() is a
	// pure field read with no string-parsing on hot paths.
	port int

	// controlTokenFile is where the spawned daemon keeps its control-API
	// bearer token, resolved from the exact env it was started with. The
	// file itself is read lazily per request (see NewRequest); a daemon
	// that predates the token never writes it.
	controlTokenFile string

	// stopOnce guards the actual stop sequence so Stop is safe to call
	// multiple times; subsequent calls return without side effects.
	stopOnce sync.Once

	// stopFn performs the underlying SIGTERM/wait/SIGKILL. Captured at
	// construction; invoked exactly once via stopOnce.Do. It returns an
	// error when the daemon did not stop on its own.
	stopFn func() error

	// stopErr is the result of stopFn.
	stopErr error
}

// Stop sends SIGTERM and waits up to StopGraceTimeout for a graceful exit,
// then SIGKILLs if the process is still running. Safe to call multiple
// times; only the first call performs the underlying stop sequence,
// subsequent calls are no-ops. StopErr reports whether SIGKILL was needed.
func (d *LiveDaemon) Stop() {
	d.stopOnce.Do(func() {
		if d.stopFn != nil {
			d.stopErr = d.stopFn()
		}
	})
}

// StopErr stops the daemon if Stop has not run yet. It returns an error when
// the daemon did not stop in time and was killed.
func (d *LiveDaemon) StopErr() error {
	d.Stop()
	return d.stopErr
}

// StopOnCleanup stops the daemon when the test ends and fails the test when the
// daemon had to be killed, also when the test itself called Stop before.
func (d *LiveDaemon) StopOnCleanup(t testing.TB) {
	t.Helper()
	t.Cleanup(func() {
		if err := d.StopErr(); err != nil {
			t.Errorf("stop daemon: %v", err)
		}
	})
}

// Port returns the daemon's bound TCP port, parsed from URL at construction
// time. Returns 0 if the URL did not encode a port (in practice unreachable
// because SpawnDaemon validates HealthzBaseURL parses successfully before
// returning a LiveDaemon).
func (d *LiveDaemon) Port() int {
	return d.port
}

// ControlTokenFile returns the path of the spawned daemon's control-token
// file ("" when the daemon env resolves none). Pass it as
// HermeticRunOptions.ControlTokenFile so a CLI subprocess with its own HOME
// authenticates its mutating calls against this daemon. The file may not
// exist: a daemon that predates the control token never writes one.
func (d *LiveDaemon) ControlTokenFile() string {
	return d.controlTokenFile
}

// NewRequest builds a request against the daemon's /api/daemon/* control
// API. path is appended to URL; a non-nil body is sent as JSON. Every
// mutating (non-GET) request carries `Authorization: Bearer <token>` read
// from ControlTokenFile when the daemon minted one; GET requests and
// requests to a daemon without a token file carry no credential, exactly
// as before the control token existed. Build every mutating daemon call
// here rather than hand-building a request against URL.
func (d *LiveDaemon) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(d.URL, "/")+path, body)
	if err != nil {
		return nil, fmt.Errorf("build daemon request %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := AttachControlToken(req, d.controlTokenFile); err != nil {
		return nil, fmt.Errorf("daemon request %s %s: %w", method, path, err)
	}
	return req, nil
}

// SpawnDaemon spawns a daemon child process per the supplied SpawnOptions
// and returns a LiveDaemon once /healthz returns 200.
//
// The default hermetic env (when SpawnOptions.Env is nil) sets:
//
//	PATH=/usr/bin:/bin:/usr/sbin:/sbin
//	HOME=<HomeDir>
//	XDG_CONFIG_HOME=<HomeDir>/.config
//	NO_COLOR=1
//
// Callers needing custom env (DONMAI_DAEMON_FORCE_STUB=1, DONMAI_STATE_HOME=…,
// or any other daemon-specific knob) must construct the slice themselves
// and pass it via Env.
//
// On healthz timeout, SpawnDaemon stops the spawned process and returns
// an error that includes the daemon's log tail if a *LogTail was supplied
// as LogSink.
func SpawnDaemon(ctx context.Context, opts SpawnOptions) (*LiveDaemon, error) {
	if opts.Binary == "" {
		return nil, fmt.Errorf("SpawnDaemon: Binary is required")
	}
	if len(opts.Args) == 0 {
		return nil, fmt.Errorf("SpawnDaemon: Args is required")
	}
	if opts.HealthzBaseURL == "" {
		return nil, fmt.Errorf("SpawnDaemon: HealthzBaseURL is required")
	}

	// Parse the port out of HealthzBaseURL up front so we surface a clean
	// error early rather than leaving Port() returning 0 silently. Any
	// caller that supplied a malformed URL would already be broken
	// downstream when /healthz dialed it.
	port, err := portFromBaseURL(opts.HealthzBaseURL)
	if err != nil {
		return nil, fmt.Errorf("SpawnDaemon: parse port from HealthzBaseURL: %w", err)
	}

	healthzTimeout := opts.HealthzTimeout
	if healthzTimeout <= 0 {
		healthzTimeout = 30 * time.Second
	}
	stopGrace := opts.StopGraceTimeout
	if stopGrace <= 0 {
		stopGrace = DefaultStopGraceTimeout
	}

	// Use a plain exec.Command (not CommandContext) so SIGTERM goes
	// through the daemon's graceful drain path rather than a hard kill
	// from context cancellation. The healthz timeout below is the only
	// deadline applied to startup.
	cmd := exec.Command(opts.Binary, opts.Args...) //nolint:gosec

	if opts.Env != nil {
		cmd.Env = opts.Env
	} else if opts.HomeDir != "" {
		cmd.Env = []string{
			"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
			"HOME=" + opts.HomeDir,
			"XDG_CONFIG_HOME=" + filepath.Join(opts.HomeDir, ".config"),
			"NO_COLOR=1",
		}
	}

	if opts.LogSink != nil {
		cmd.Stdout = opts.LogSink
		cmd.Stderr = opts.LogSink
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start daemon binary %s: %w", opts.Binary, err)
	}

	stopFn := func() error {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
			// graceful exit
			return nil
		case <-time.After(stopGrace):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-done
			err := fmt.Errorf("daemon (pid %d) was still running %s after SIGTERM and was killed", cmd.Process.Pid, stopGrace)
			if tail, ok := opts.LogSink.(fmt.Stringer); ok {
				err = fmt.Errorf("%w\n--- daemon log tail ---\n%s", err, tail)
			}
			return err
		}
	}

	healthCtx, healthCancel := context.WithTimeout(ctx, healthzTimeout)
	defer healthCancel()
	if err := WaitForDaemonHealthz(healthCtx, opts.HealthzBaseURL); err != nil {
		// One-shot stop on the failure path; the LiveDaemon never escapes
		// to a caller, so no idempotency wrapper is needed here.
		return nil, errors.Join(fmt.Errorf("daemon /healthz never returned 200: %w", err), stopFn())
	}

	// The child sees cmd.Env, or this process's env when that is nil;
	// resolve the token path from the same view the daemon resolved it.
	daemonEnv := cmd.Env
	if daemonEnv == nil {
		daemonEnv = os.Environ()
	}

	return &LiveDaemon{
		Cmd:              cmd,
		URL:              opts.HealthzBaseURL,
		port:             port,
		controlTokenFile: ControlTokenFileFromEnv(daemonEnv),
		stopFn:           stopFn,
	}, nil
}

// portFromBaseURL parses the TCP port out of a base URL of the form
// "http://host:port" or "https://host:port". Returns an error if the URL
// is malformed or carries no port.
func portFromBaseURL(baseURL string) (int, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", baseURL, err)
	}
	portStr := u.Port()
	if portStr == "" {
		return 0, fmt.Errorf("URL %q has no port", baseURL)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0, fmt.Errorf("parse port %q: %w", portStr, err)
	}
	if port <= 0 || port > 65535 {
		return 0, fmt.Errorf("port %d out of range", port)
	}
	return port, nil
}
