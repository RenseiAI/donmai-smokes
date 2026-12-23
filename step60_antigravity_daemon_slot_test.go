package smokes

// step60_antigravity_daemon_slot_test.go — the daemon's Antigravity login
// observation, driven through the local control API (/api/daemon/*) against
// the scripted stand-in in testdata/fake-agy.
//
// The daemon learns the host's Antigravity sign-in only by running the
// program's usage form (`-p "/usage" --output-format json`). How often that
// may happen is the whole contract: nothing at daemon start, one read at a
// time, at most one start per five minutes except a local rescan, never
// again after the program refused the account unless a local rescan asks
// for a retry (at most once per five minutes), never while daemon.yaml
// disables the item, and every read ends with the daemon. The stand-in
// claims one report file per launch, so the number of report files is the
// number of times the daemon started the program; every assertion here is a
// run count from those files, the item and mark the daemon reports, or both.
//
// # Which runner
//
// The runner is built from the sibling donmai checkout like every other
// live-daemon lane. A checkout whose `host observations` has no
// --retry-refused flag has no Antigravity slot; the lane DECLINES (recorded
// in the liveness ledger, never a silent pass).
//
// # Time
//
// The daemon allows one observations scan a minute, and the five-minute read
// gap is persisted. Each case runs its own daemon in its own state home, in
// parallel, so the lane waits at most about one scan interval. Two
// preconditions that would otherwise cost five minutes of waiting (a
// refusal in force whose last program start lies outside the gap) are
// written into the state home before the daemon starts, in the persisted
// form the daemon documents (<state home>/antigravity/login-refused.json).
// The refusal the program itself reports is asserted separately.
//
// # Not driven here
//
// A control plane's observations.scan, an Antigravity session start and the
// periodic read's first read (one interval, at least five minutes, after
// start) cannot be driven through the local API within a smoke's budget;
// they are covered by the runner's own tests. That a periodic interval does
// not read at start is asserted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	afh "github.com/RenseiAI/donmai-smokes/harness"
)

// antigravitySlotMarker is the CLI flag that exists only in a runner with
// the Antigravity observation slot.
const antigravitySlotMarker = "--retry-refused"

// antigravitySlotSettle is how long the lane waits before counting runs that
// must not have happened, so a read started in the background is seen.
const antigravitySlotSettle = 2 * time.Second

// slotItem is the slice of an observed item this lane asserts on.
type slotItem struct {
	Kind      string `json:"kind"`
	ItemKey   string `json:"itemKey"`
	Slot      string `json:"slot"`
	Readiness struct {
		State   string   `json:"state"`
		Reasons []string `json:"reasons"`
	} `json:"readiness"`
	Attributes struct {
		Harness    string `json:"harness"`
		Provider   string `json:"provider"`
		Allowances []struct {
			Windows []struct {
				ID string `json:"id"`
			} `json:"windows"`
		} `json:"allowances"`
	} `json:"attributes"`
}

func (it slotItem) windowIDs() []string {
	var ids []string
	for _, a := range it.Attributes.Allowances {
		for _, w := range a.Windows {
			ids = append(ids, w.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

type slotMark struct {
	Kind    string `json:"kind"`
	ItemKey string `json:"itemKey"`
	Slot    string `json:"slot"`
	New     bool   `json:"new"`
	Enabled bool   `json:"enabled"`
	Refused bool   `json:"refused"`
}

// slotResult is the body of the observations read and scan endpoints.
type slotResult struct {
	Report struct {
		Items []slotItem `json:"items"`
	} `json:"report"`
	Marks []slotMark `json:"marks"`
	raw   string
}

// antigravity returns the Antigravity login item and its mark.
func (r slotResult) antigravity() (slotItem, slotMark, bool) {
	for _, it := range r.Report.Items {
		if it.Attributes.Harness != "antigravity" {
			continue
		}
		for _, m := range r.Marks {
			if m.ItemKey == it.ItemKey && m.Slot == it.Slot {
				return it, m, true
			}
		}
		return it, slotMark{}, true
	}
	return slotItem{}, slotMark{}, false
}

// others returns every item that is not the Antigravity login.
func (r slotResult) others() []slotItem {
	var out []slotItem
	for _, it := range r.Report.Items {
		if it.Attributes.Harness != "antigravity" {
			out = append(out, it)
		}
	}
	return out
}

// slotLane is one case: its own stand-in directory, state home and daemon.
type slotLane struct {
	t      *testing.T
	binary string
	agy    fakeAgyDir
	home   string
	daemon *afh.LiveDaemon
	logs   *afh.LogTail
}

// TestAntigravityDaemonSlot builds the runner once, declines when it has no
// Antigravity slot, then runs each case against its own daemon in parallel.
func TestAntigravityDaemonSlot(t *testing.T) {
	afh.SkipIfShort(t, "end-to-end live-daemon test")
	afh.SkipIfKnob(t, afh.SkipLiveDaemonEnv, "operator opted out of the live-daemon smoke")

	binary, srcDir := afh.RequireDonmaiBinary(t, afh.LiveBinaryOptions{
		SourceDir:  inFlightSourceDir(),
		OutputPath: filepath.Join(t.TempDir(), "donmai"),
		Env:        append(os.Environ(), "GOWORK="),
	})
	help := observationsHelp(t, binary)
	if !strings.Contains(help, antigravitySlotMarker) {
		afh.DeclineLive(t, "donmai checkout at %q has no Antigravity observation slot "+
			"(`donmai host observations --help` lacks %s) — point %s at a checkout that has it",
			srcDir, antigravitySlotMarker, inFlightSourceDirEnv)
	}
	base := installFakeAgy(t, "usage-valid")

	newLane := func(t *testing.T, script string) *slotLane {
		t.Helper()
		return &slotLane{t: t, binary: binary, agy: copyFakeAgy(t, base, script), home: afh.RemovableTempDir(t)}
	}

	t.Run("start reads nothing; a local scan reads once", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			script     string
			state      string
			reasons    []string
			windows    []string
			wantMarked bool
		}{
			{script: "usage-valid", state: "ready", windows: []string{"default-five-hour", "default-weekly"}},
			{script: "usage-signin-required", state: "unavailable", reasons: []string{"login_refused"}},
			{script: "usage-garbage", state: "unknown"},
		}
		for _, tc := range cases {
			t.Run(tc.script, func(t *testing.T) {
				t.Parallel()
				l := newLane(t, tc.script)
				// A periodic interval is set: it must not read at start either.
				l.start(slotYAML(l.agy.program(), "    usageReadIntervalSeconds: 300\n", ""))
				time.Sleep(antigravitySlotSettle)
				if n := l.runs(); n != 0 {
					t.Fatalf("the program ran %d times at daemon start; want 0\n%s", n, l.logs.String())
				}
				l.read()
				if n := l.runs(); n != 0 {
					t.Fatalf("reading the observations ran the program %d times; want 0", n)
				}

				res := l.scan(false)
				if n := l.runs(); n != 1 {
					t.Fatalf("one local scan ran the program %d times; want 1\n%s", n, res.raw)
				}
				l.assertLaunches()
				it, mark, ok := res.antigravity()
				if !ok {
					t.Fatalf("the scan reports no Antigravity login\n%s", res.raw)
				}
				if it.Kind != "subscription-login" || it.Attributes.Provider != "google-antigravity" || it.Slot != "default" {
					t.Errorf("item kind=%q provider=%q slot=%q; want subscription-login google-antigravity default\n%s",
						it.Kind, it.Attributes.Provider, it.Slot, res.raw)
				}
				if it.Readiness.State != tc.state || !slices.Equal(it.Readiness.Reasons, tc.reasons) {
					t.Errorf("readiness = %s %v; want %s %v\n%s", it.Readiness.State, it.Readiness.Reasons, tc.state, tc.reasons, res.raw)
				}
				if got := it.windowIDs(); !slices.Equal(got, tc.windows) {
					t.Errorf("windows = %v; want %v (that read's windows)\n%s", got, tc.windows, res.raw)
				}
				if mark.Refused || !mark.Enabled {
					t.Errorf("mark = %+v; want enabled and not refused", mark)
				}
			})
		}
	})

	t.Run("a refused account is not read again by a plain rescan", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ script, condition string }{
			{"usage-suspended", "suspended"},
			{"usage-verification-required", "verification_required"},
			{"usage-subscription-required", "subscription_required"},
		} {
			t.Run(tc.condition, func(t *testing.T) {
				t.Parallel()
				l := newLane(t, tc.script)
				l.start(slotYAML(l.agy.program(), "", ""))
				res := l.scan(false)
				if n := l.runs(); n != 1 {
					t.Fatalf("the first scan ran the program %d times; want 1", n)
				}
				l.assertLaunches()
				l.assertRefused(res)
				raw, err := os.ReadFile(filepath.Join(l.home, ".donmai", "antigravity", "login-refused.json")) //nolint:gosec // G304: the lane's own state home.
				if err != nil || !strings.Contains(string(raw), `"condition":"`+tc.condition+`"`) {
					t.Errorf("persisted refusal = %s (%v); want condition %s", raw, err, tc.condition)
				}
				res = l.scan(false)
				if n := l.runs(); n != 1 {
					t.Fatalf("a plain local rescan ran a refused account's program: %d runs in all; want 1", n)
				}
				l.assertRefused(res)
			})
		}
	})

	t.Run("a retry runs once per five minutes", func(t *testing.T) {
		t.Parallel()
		l := newLane(t, "usage-suspended")
		l.seedRefusal(time.Now().Add(-10 * time.Minute))
		l.start(slotYAML(l.agy.program(), "", ""))
		res := l.scan(true)
		if n := l.runs(); n != 1 {
			t.Fatalf("a retry ran the program %d times; want 1", n)
		}
		l.assertLaunches()
		// The program refused again: the refusal stands.
		l.assertRefused(res)
		res = l.scan(true)
		if n := l.runs(); n != 1 {
			t.Fatalf("a second retry inside five minutes ran the program: %d runs in all; want 1", n)
		}
		l.assertRefused(res)
	})

	t.Run("the refusal and the read gap survive a restart", func(t *testing.T) {
		t.Parallel()
		l := newLane(t, "usage-suspended")
		yaml := slotYAML(l.agy.program(), "", "")
		l.start(yaml)
		l.scan(false)
		if n := l.runs(); n != 1 {
			t.Fatalf("the first scan ran the program %d times; want 1", n)
		}
		// The scan rate limit is the daemon process's own; the refusal and
		// the last program start are persisted in the state home.
		l.restart(yaml)
		res := l.scan(false)
		if n := l.runs(); n != 1 {
			t.Fatalf("a plain rescan after a restart ran a refused account's program: %d runs in all; want 1", n)
		}
		l.assertRefused(res)
		// A retry inside five minutes of the refusing read does not run
		// either, after a second restart.
		l.restart(yaml)
		res = l.scan(true)
		if n := l.runs(); n != 1 {
			t.Fatalf("a retry inside five minutes of the last start, after a restart, ran the program: %d runs in all; want 1", n)
		}
		l.assertRefused(res)
	})

	t.Run("a disabled item is never read", func(t *testing.T) {
		t.Parallel()
		l := newLane(t, "usage-valid")
		// A refusal whose retry would run, so only the disabled item stops it.
		l.seedRefusal(time.Now().Add(-10 * time.Minute))
		disabled := "observations:\n  items:\n    - kind: subscription-login\n      slot: default\n      harness: antigravity\n      disabled: true\n"
		l.start(slotYAML(l.agy.program(), "", disabled))
		for _, retry := range []bool{true, false} {
			res := l.scan(retry)
			if n := l.runs(); n != 0 {
				t.Fatalf("a local scan (retryRefused=%v) of a disabled item ran the program %d times; want 0", retry, n)
			}
			it, mark, ok := res.antigravity()
			if !ok {
				t.Fatalf("the disabled item is not listed (retryRefused=%v)\n%s", retry, res.raw)
			}
			if mark.Enabled || !mark.Refused {
				t.Errorf("mark = %+v; want disabled and refused", mark)
			}
			if len(it.windowIDs()) != 0 {
				t.Errorf("the disabled item reports windows %v; want none (no read)", it.windowIDs())
			}
		}
	})

	t.Run("a hung program times out only its own item", func(t *testing.T) {
		t.Parallel()
		l := newLane(t, "usage-hang")
		// A second home for a Codex login gives the report one more item,
		// which must not inherit the Antigravity timeout.
		other := filepath.Join(t.TempDir(), "codex-home")
		if err := os.MkdirAll(other, 0o700); err != nil {
			t.Fatal(err)
		}
		l.start(slotYAML(l.agy.program(), "", fmt.Sprintf("quotaProbeHomes:\n  codex:\n    - %q\n", other)))
		before := l.read()
		if len(before.others()) == 0 {
			t.Fatalf("the report holds no item besides the Antigravity login; the case needs one\n%s", before.raw)
		}
		started := time.Now()
		res := l.scan(false)
		t.Logf("the scan with a hung program returned after %s", time.Since(started).Round(time.Second))
		if n := l.runs(); n != 1 {
			t.Fatalf("the scan ran the program %d times; want 1", n)
		}
		it, _, ok := res.antigravity()
		if !ok || it.Readiness.State != "unknown" || !slices.Equal(it.Readiness.Reasons, []string{"scan_timeout"}) {
			t.Errorf("hung item = %+v; want unknown [scan_timeout]\n%s", it.Readiness, res.raw)
		}
		after := res.others()
		if len(after) != len(before.others()) {
			t.Errorf("other items: %d before the scan, %d after\n%s", len(before.others()), len(after), res.raw)
		}
		for _, o := range after {
			if slices.Contains(o.Readiness.Reasons, "scan_timeout") {
				t.Errorf("the %s item at slot %s timed out with the Antigravity read: %+v", o.Attributes.Harness, o.Slot, o.Readiness)
			}
		}
		r := l.agy.reports(t)[0]
		if len(r.Children) != 1 {
			t.Errorf("the hung program recorded children %v; want the one it started", r.Children)
		}
		// The scan's deadline kills the read's whole process group, and the
		// read removes its usage directory when it ends: both hold while the
		// daemon still runs.
		for _, pid := range append([]int{r.PID}, r.Children...) {
			if !waitProcessGone(pid, 10*time.Second) {
				t.Errorf("process %d of the hung read is still running 10s after the scan returned", pid)
			}
		}
		if !waitPathGone(r.Cwd, 10*time.Second) {
			t.Errorf("the read's usage directory %s outlived the read by 10s", r.Cwd)
		}
		l.daemon.Stop()
		for _, pid := range append([]int{r.PID}, r.Children...) {
			if !waitProcessGone(pid, 10*time.Second) {
				t.Errorf("process %d of the hung read is still running after the daemon stopped", pid)
			}
		}
		if _, err := os.Stat(r.Cwd); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the read's usage directory %s outlived the daemon (%v)", r.Cwd, err)
		}
	})

	t.Run("the CLI retries only with --rescan", func(t *testing.T) {
		t.Parallel()
		l := newLane(t, "usage-valid")
		l.seedRefusal(time.Now().Add(-10 * time.Minute))
		l.start(slotYAML(l.agy.program(), "", ""))

		out, err := l.cli("host", "observations", "--retry-refused")
		if err == nil || !strings.Contains(out, "--retry-refused needs --rescan") {
			t.Errorf("`host observations --retry-refused` = %v; want it refused for lacking --rescan\n%s", err, out)
		}
		plain := time.Now()
		out, err = l.cli("host", "observations", "--rescan")
		if err != nil || !strings.Contains(out, "REFUSED") || !strings.Contains(out, "--rescan --retry-refused") {
			t.Errorf("`host observations --rescan` = %v; want the login marked REFUSED and the retry named\n%s", err, out)
		}
		if n := l.runs(); n != 0 {
			t.Fatalf("the program ran %d times before any retry; want 0\n%s", n, out)
		}
		// The CLI does not wait out the daemon's one scan a minute.
		if wait := time.Until(plain.Add(61 * time.Second)); wait > 0 {
			t.Logf("the daemon allows one scan a minute; waiting %s", wait.Round(time.Second))
			time.Sleep(wait)
		}
		out, err = l.cli("host", "observations", "--rescan", "--retry-refused")
		if err != nil {
			t.Fatalf("`host observations --rescan --retry-refused`: %v\n%s\n%s", err, out, l.logs.String())
		}
		if n := l.runs(); n != 1 {
			t.Fatalf("one retry through the CLI ran the program %d times; want 1\n%s", n, out)
		}
		l.assertLaunches()
		// The program answered with a report: the refusal is lifted.
		var line string
		for _, ln := range strings.Split(out, "\n") {
			if strings.Contains(ln, "antigravity/google-antigravity") {
				line = ln
			}
		}
		if !strings.Contains(line, "ready") || strings.Contains(line, "REFUSED") {
			t.Errorf("antigravity line = %q; want ready and not REFUSED\n%s", line, out)
		}
		if _, err := os.Stat(filepath.Join(l.home, ".donmai", "antigravity", "login-refused.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the persisted refusal outlived a retry that read a report (%v)", err)
		}
	})
}

// observationsHelp returns `donmai host observations --help`.
func observationsHelp(t *testing.T, binary string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home := t.TempDir()
	cmd := exec.CommandContext(ctx, binary, "host", "observations", "--help") //nolint:gosec // the binary under test.
	cmd.Dir = home
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "NO_COLOR=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("`donmai host observations --help` exited: %v", err)
	}
	return string(out)
}

// waitPathGone polls until path no longer exists or the wait ends.
func waitPathGone(path string, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// copyFakeAgy installs a copy of the built stand-in under the name `agy` in a
// fresh directory with its own script, so each case counts its own launches.
func copyFakeAgy(t *testing.T, base fakeAgyDir, script string) fakeAgyDir {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	raw, err := os.ReadFile(base.program())
	if err != nil {
		t.Fatalf("read the built stand-in: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agy"), raw, 0o700); err != nil { //nolint:gosec // G306: an executable fixture in the test's own directory.
		t.Fatalf("install the stand-in: %v", err)
	}
	d := fakeAgyDir{dir: dir}
	d.setScript(t, script)
	return d
}

// setScript changes the case the stand-in answers at its next launch.
func (d fakeAgyDir) setScript(t *testing.T, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.dir, "fake-agy.script"), []byte(script+"\n"), 0o600); err != nil {
		t.Fatalf("write the stand-in's script: %v", err)
	}
}

// slotYAML is a daemon.yaml with no control plane that points the daemon at
// the stand-in. antigravityExtra goes under harness.antigravity; extra is
// appended at the top level.
func slotYAML(program, antigravityExtra, extra string) string {
	return fmt.Sprintf(`apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: smoke-antigravity-slot
orchestrator:
  url: http://127.0.0.1:1
autoUpdate:
  channel: stable
  schedule: manual
harness:
  antigravity:
    binaryPath: %q
%s%s`, program, antigravityExtra, extra)
}

// seedRefusal writes a refusal in force, refused at at, in the form the
// daemon persists it, with no recorded program start.
func (l *slotLane) seedRefusal(at time.Time) {
	l.t.Helper()
	dir := filepath.Join(l.home, ".donmai", "antigravity")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		l.t.Fatal(err)
	}
	body := fmt.Sprintf(`{"version":1,"condition":"suspended","refusedAt":%q}`, at.UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "login-refused.json"), []byte(body), 0o600); err != nil {
		l.t.Fatal(err)
	}
}

// start writes daemon.yaml and starts the daemon in the lane's state home.
func (l *slotLane) start(yaml string) {
	l.t.Helper()
	dir := filepath.Join(l.home, ".donmai")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "daemon.yaml"), []byte(yaml), 0o600); err != nil {
		l.t.Fatal(err)
	}
	port, err := afh.PickFreePort()
	if err != nil {
		l.t.Fatalf("pick a free port: %v", err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	l.logs = afh.NewLogTail(64 * 1024)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	live, err := afh.SpawnDaemon(ctx, afh.SpawnOptions{
		Binary: l.binary,
		Args:   []string{"daemon", "run", "--port", fmt.Sprint(port), "--skip-wizard"},
		Env: []string{
			"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
			"HOME=" + l.home,
			"XDG_CONFIG_HOME=" + filepath.Join(l.home, ".config"),
			"DONMAI_DAEMON_URL=" + url,
			"DONMAI_DAEMON_FORCE_STUB=1",
			"DONMAI_STATE_HOME=" + l.home,
			"NO_COLOR=1",
		},
		HomeDir: l.home, LogSink: l.logs, HealthzBaseURL: url,
		HealthzTimeout: 30 * time.Second,
	})
	if err != nil {
		l.t.Fatalf("start the daemon: %v\n--- daemon log tail ---\n%s", err, l.logs.String())
	}
	live.StopOnCleanup(l.t)
	l.daemon = live
}

// restart stops the daemon and starts another in the same state home.
func (l *slotLane) restart(yaml string) {
	l.t.Helper()
	l.daemon.Stop()
	l.start(yaml)
}

// runs is how many times the program was started, after the settle wait.
func (l *slotLane) runs() int {
	l.t.Helper()
	time.Sleep(antigravitySlotSettle)
	return len(l.agy.reports(l.t))
}

// assertLaunches checks every launch was exactly the documented usage form,
// run outside the stand-in's own directory, and that its usage directory is
// gone.
func (l *slotLane) assertLaunches() {
	l.t.Helper()
	for i, r := range l.agy.reports(l.t) {
		if problem := launchFormProblem(r.Argv); problem != "" || strings.Join(r.Argv, " ") != strings.Join(usageForm, " ") {
			l.t.Errorf("launch %d argv = %q; want exactly the usage form %q", i+1, r.Argv, usageForm)
		}
		if r.Cwd == "" || strings.HasPrefix(r.Cwd, l.agy.dir) || strings.HasPrefix(r.Cwd, l.home) {
			l.t.Errorf("launch %d ran in %q; want a daemon-owned usage directory", i+1, r.Cwd)
		}
		if _, err := os.Stat(r.Cwd); !errors.Is(err, os.ErrNotExist) {
			l.t.Errorf("launch %d's usage directory %s outlived its read (%v)", i+1, r.Cwd, err)
		}
	}
}

// assertRefused checks the login reports a refused account.
func (l *slotLane) assertRefused(res slotResult) {
	l.t.Helper()
	it, mark, ok := res.antigravity()
	if !ok {
		l.t.Fatalf("no Antigravity login in the report\n%s", res.raw)
	}
	if it.Readiness.State != "unavailable" || !slices.Equal(it.Readiness.Reasons, []string{"login_refused"}) {
		l.t.Errorf("readiness = %s %v; want unavailable [login_refused]\n%s", it.Readiness.State, it.Readiness.Reasons, res.raw)
	}
	if ids := it.windowIDs(); len(ids) != 0 {
		l.t.Errorf("a refused login reports windows %v; want none", ids)
	}
	if !mark.Refused {
		l.t.Errorf("mark = %+v; want refused", mark)
	}
}

// read returns the current observations without scanning.
func (l *slotLane) read() slotResult {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := l.daemon.NewRequest(ctx, http.MethodGet, "/api/daemon/observations", nil)
	if err != nil {
		l.t.Fatal(err)
	}
	status, res := l.do(req)
	if status != http.StatusOK {
		l.t.Fatalf("GET /api/daemon/observations = %d\n%s", status, res.raw)
	}
	return res
}

// scan runs one local rescan of the subscription logins. The daemon allows
// one scan a minute: a refusal for that reason is waited out once, by the
// time the daemon names.
func (l *slotLane) scan(retryRefused bool) slotResult {
	l.t.Helper()
	body := fmt.Sprintf(`{"kinds":["subscription-login"],"retryRefused":%t}`, retryRefused)
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		req, err := l.daemon.NewRequest(ctx, http.MethodPost, "/api/daemon/observations/scan", strings.NewReader(body))
		if err != nil {
			cancel()
			l.t.Fatal(err)
		}
		status, res := l.do(req)
		cancel()
		if status == http.StatusOK {
			return res
		}
		var limited struct {
			Reason     string `json:"reason"`
			RetryAfter int    `json:"retryAfterSeconds"`
		}
		_ = json.Unmarshal([]byte(res.raw), &limited)
		if status != http.StatusTooManyRequests || limited.Reason != "scan_rate_limited" || attempt > 0 || limited.RetryAfter > 90 {
			l.t.Fatalf("POST /api/daemon/observations/scan = %d\n%s\n--- daemon log tail ---\n%s", status, res.raw, l.logs.String())
		}
		l.t.Logf("the daemon allows one scan a minute; waiting %ds", limited.RetryAfter+1)
		time.Sleep(time.Duration(limited.RetryAfter+1) * time.Second)
	}
}

func (l *slotLane) do(req *http.Request) (int, slotResult) {
	l.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatalf("%s %s: %v\n--- daemon log tail ---\n%s", req.Method, req.URL.Path, err, l.logs.String())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		l.t.Fatalf("read %s: %v", req.URL.Path, err)
	}
	res := slotResult{raw: string(raw)}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &res); err != nil {
			l.t.Fatalf("decode %s: %v\n%s", req.URL.Path, err, raw)
		}
	}
	return resp.StatusCode, res
}

// cli runs the built CLI against the lane's daemon.
func (l *slotLane) cli(args ...string) (string, error) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args = append(args, "--host", "127.0.0.1", "--port", fmt.Sprint(l.daemon.Port()))
	return afh.RunHermeticAgainstDaemon(ctx, afh.HermeticRunOptions{
		Binary: l.binary, Args: args, HomeDir: l.t.TempDir(),
		DaemonURLEnvVar: "DONMAI_DAEMON_URL", DaemonURL: l.daemon.URL,
		ControlTokenFile: l.daemon.ControlTokenFile(),
	})
}
