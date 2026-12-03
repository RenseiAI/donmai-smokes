package smokes

// step59_antigravity_harness_test.go — Antigravity harness smoke lane, run
// against the scripted stand-in in testdata/fake-agy (proven on its own in
// step59_antigravity_fake_agent_test.go). No Google account, no network and
// no real program are involved: the lane builds the runner from the sibling
// source, installs the stand-in under the name `agy` in a directory of its
// own on the child PATH, and drives `donmai agent run` as a black box.
//
// # Which runner
//
// Like every other harness lane here, the runner is built from the sibling
// donmai checkout (harness.RequireDonmaiBinary), not taken from the released
// version pinned in go.mod. The lane runs only when that checkout registers
// the Antigravity provider in `donmai agent run`; a checkout without it
// DECLINES (recorded in the liveness ledger, never a silent pass). Declining
// is the honest state until the runner exposes the adapter in the shipped
// binary.
//
// # What it asserts today, and what waits
//
// The adapter drives one Headless turn: spawn, prompt, streamed updates,
// cancel on stop, one terminal event, typed quota and suspension conditions,
// sign-in required, and permission requests refused below the bypass level.
// Those are asserted here. Steering, resume and usage reading are not in the
// runner yet; each has a named test that declines with the one capability it
// waits for, and turns on by removing that decline.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	afh "github.com/RenseiAI/donmai-smokes/harness"
)

// antigravityRegistrationMarker is the import path that appears in the
// runner's `agent run` provider list once the adapter is reachable from the
// shipped binary.
const antigravityRegistrationMarker = "provider/harness/antigravity"

// antigravityStageBudgetSeconds bounds each session: the stand-in answers at
// once, so a session that outlives this has hung.
const antigravityStageBudgetSeconds = 60

// antigravityRunResult is the slice of the agent-run Result JSON this lane
// asserts on.
type antigravityRunResult struct {
	Status      string `json:"status"`
	Error       string `json:"error"`
	FailureMode string `json:"failureMode"`
	WorkResult  string `json:"workResult"`
	Summary     string `json:"summary"`

	// SteeringTriggered is set when the runner steered the session after
	// its turn ended without the work it owes (it woke the session).
	SteeringTriggered bool `json:"steeringTriggered"`

	ResolverDecisions []struct {
		Kind        string `json:"kind"`
		Field       string `json:"field"`
		SelectedRef string `json:"selectedRef"`
	} `json:"resolverDecisions"`
}

type antigravityFixture struct {
	donmaiBinary string
	daemonSrv    *httptest.Server
	sessionID    string
	wtParent     string
	home         string
	fakeBinDir   string
	agy          fakeAgyDir

	statusMu sync.Mutex
	statuses [][]byte
}

// setupAntigravityFixture locates the runner source, declines when it does
// not register the adapter, builds the runner, installs the stand-in with the
// given scripted case, and stands up the daemon-control fixture.
func setupAntigravityFixture(t *testing.T, name, script string) *antigravityFixture {
	t.Helper()

	afh.SkipIfShort(t, "end-to-end agent-run smoke")
	afh.SkipIfKnob(t, afh.SkipLiveDaemonEnv, "operator opted out of live-process smokes")
	afh.SkipIfToolMissing(t, "git", "the bare fixture repo this smoke clones is created with git")

	// Locate first, probe second, build third (AGENTS.md).
	srcDir := afh.RequireDonmaiSourceAt(t, inFlightSourceDir())
	registration, err := os.ReadFile(filepath.Join(srcDir, "afcli", "agent_run.go")) //nolint:gosec // G304: the located checkout.
	if err != nil {
		t.Fatalf("read the runner's agent-run provider list at %s: %v", srcDir, err)
	}
	if !strings.Contains(string(registration), antigravityRegistrationMarker) {
		afh.DeclineLive(t, "donmai checkout at %q does not register the Antigravity provider in "+
			"`agent run` (afcli/agent_run.go lacks %s) — point %s at a checkout that does",
			srcDir, antigravityRegistrationMarker, inFlightSourceDirEnv)
	}

	donmaiBinary, _ := afh.RequireDonmaiBinary(t, afh.LiveBinaryOptions{
		SourceDir:  srcDir,
		OutputPath: filepath.Join(t.TempDir(), "donmai"),
	})

	agy := installFakeAgy(t, script)
	sessionRepo := afh.MakeBareFixtureRepo(t, "antigravity-harness-repo-"+name)
	sessionID := "smoke-antigravity-" + name

	f := &antigravityFixture{agy: agy}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/sessions/"+sessionID+"/status" {
			f.recordStatus(r)
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/daemon/sessions/"+sessionID {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId":       sessionID,
				"issueIdentifier": "SMOKE-ANTIGRAVITY",
				"title":           "antigravity harness smoke",
				"body":            "Run the tests and report. Do not change any file.",
				"workType":        "development",
				"repository":      sessionRepo,
				"ref":             "main",
				"branch":          "agent/" + sessionID,
				"workerId":        "smoke-worker",
				"authToken":       "smoke-token",
				"platformUrl":     srv.URL,
				"resolvedProfile": map[string]any{"harness": "antigravity", "model": "fake-model"},
				"stageBudget":     map[string]any{"maxDurationSeconds": antigravityStageBudgetSeconds},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "refreshed": true})
	}))
	t.Cleanup(srv.Close)

	fakeBinDir := t.TempDir()
	writeBackstopGhShimStep20(t, fakeBinDir)

	f.donmaiBinary = donmaiBinary
	f.daemonSrv = srv
	f.sessionID = sessionID
	f.wtParent = t.TempDir()
	f.home = removableTempDir(t)
	f.fakeBinDir = fakeBinDir
	return f
}

func (f *antigravityFixture) recordStatus(r *http.Request) {
	var body json.RawMessage
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		return
	}
	var status struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &status) != nil || status.Status == "running" {
		return
	}
	f.statusMu.Lock()
	f.statuses = append(f.statuses, body)
	f.statusMu.Unlock()
}

// ambientKeyPlaceholder is the value of the key variables the lane puts in
// the runner's own environment. They are not keys; the lane asserts the
// program never sees them on host sign-in.
const ambientKeyPlaceholder = "ambient-placeholder-not-a-key"

// command builds the runner invocation. The program is found the way a
// person's install is: `agy` on an absolute PATH directory. The runner's own
// environment carries a home and configuration location, which the program
// inherits; the lane sets no variable for the session itself, and puts two
// key variables in the runner's environment to prove they stop there.
func (f *antigravityFixture) command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(
		ctx, f.donmaiBinary, //nolint:gosec // binary + flags are test-controlled.
		"agent", "run",
		"--session-id", f.sessionID,
		"--daemon-url", f.daemonSrv.URL,
		"--worktree-dir", f.wtParent,
	)
	path := []string{f.fakeBinDir, f.agy.dir, "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	cmd.Env = []string{
		"PATH=" + strings.Join(path, string(os.PathListSeparator)),
		"HOME=" + f.home,
		"XDG_CONFIG_HOME=" + filepath.Join(f.home, ".config"),
		"DONMAI_STATE_HOME=" + f.home,
		"GEMINI_API_KEY=" + ambientKeyPlaceholder,
		"GOOGLE_API_KEY=" + ambientKeyPlaceholder,
		"NO_COLOR=1",
	}
	return cmd
}

func (f *antigravityFixture) run(t *testing.T, ctx context.Context) (res antigravityRunResult, stdout, stderr string) {
	t.Helper()
	cmd := f.command(ctx)
	var out, errBuf strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	_ = cmd.Run() // a refused or failed session exits non-zero; the Result JSON says why.
	stdout, stderr = out.String(), errBuf.String()
	if detail := afh.ExplainAdaptationDenial(stdout + stderr); detail != "" {
		t.Fatalf("the session was denied before spawn, so the program was never reached.\n\n%s\n"+
			"--- stdout ---\n%s\n--- stderr ---\n%s", detail, stdout, stderr)
	}
	if err := afh.JSONUnmarshal(stdout, &res); err != nil {
		t.Fatalf("decode agent-run Result JSON: %v\n--- stdout ---\n%s\n--- stderr ---\n%s", err, stdout, stderr)
	}
	return res, stdout, stderr
}

// assertAdapterLaunchShape checks what the adapter did at the process edge,
// from the stand-in's own record: the documented subcommand and log flag
// only, no sign-in or storage flag, no bypass flag below the bypass level,
// no variable the adapter must never add, and an honest client identity.
func assertAdapterLaunchShape(t *testing.T, r fakeAgyReport) {
	t.Helper()
	if len(r.Argv) == 0 || r.Argv[0] != "acp" {
		t.Errorf("program argv = %v; want the acp subcommand first", r.Argv)
	}
	for _, arg := range r.Argv {
		switch arg {
		case "--login", "--gemini-dir", "--app-data-dir", "--dangerously-skip-permissions":
			t.Errorf("program argv carries %s below the bypass level: %v", arg, r.Argv)
		}
	}
	for name, present := range r.Env {
		if present && (name == "SSH_CONNECTION" || name == "SSH_CLIENT" || name == "GEMINI_HOME") {
			t.Errorf("the program's environment gained %s", name)
		}
	}
	if len(r.AgyEnv) != 0 {
		t.Errorf("the program's environment carries program-prefixed variables: %v", r.AgyEnv)
	}
	for _, name := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if r.Env[name] {
			t.Errorf("the program's environment carries the key variable %s", name)
		}
	}
	name := strings.ToLower(r.ClientInfo["name"])
	if name == "" {
		t.Errorf("initialize carried no client name: %v", r.ClientInfo)
	}
	for _, other := range []string{"zed", "agy", "antigravity", "gemini", "gemini-cli", "vscode", "cursor"} {
		if name == other {
			t.Errorf("initialize presented another product's name %q", name)
		}
	}
}

// processGone reports whether pid no longer names a running process.
func processGone(pid int) bool {
	return pid <= 0 || syscall.Kill(pid, 0) != nil
}

// waitProcessGone polls until pid is gone or the wait ends.
func waitProcessGone(pid int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return processGone(pid)
}

// usageForm is the one other way the program is ever launched: the documented
// usage command, with no other flag.
var usageForm = []string{"-p", "/usage", "--output-format", "json"}

// assertLaunchForm accepts exactly two launch forms, the session form (the acp
// subcommand, checked in full by assertAdapterLaunchShape) and the usage form,
// and fails on anything else. A sign-in or storage flag fails either way.
func assertLaunchForm(t *testing.T, r fakeAgyReport) {
	t.Helper()
	if problem := launchFormProblem(r.Argv); problem != "" {
		t.Errorf("program argv %v: %s", r.Argv, problem)
		return
	}
	if r.Argv[0] == "acp" {
		assertAdapterLaunchShape(t, r)
	}
}

// launchFormProblem names what is wrong with a program's argv, or returns "".
func launchFormProblem(argv []string) string {
	for _, arg := range argv {
		switch arg {
		case "--login", "--logout", "--gemini-dir", "--app-data-dir", "--dangerously-skip-permissions":
			return "carries the forbidden flag " + arg
		}
	}
	switch {
	case strings.Join(argv, "\x00") == strings.Join(usageForm, "\x00"):
		return ""
	case len(argv) > 0 && argv[0] == "acp":
		return ""
	default:
		return fmt.Sprintf("is neither the session form (acp first) nor exactly the usage form %v", usageForm)
	}
}

// assertLaterLaunches checks what must hold if the runner starts the program
// again after the session's own turn (it may, for instance, try to resume):
// each later launch is in one of the two permitted forms, received no prompt
// (the program does not advertise session loading, so a refused resume never
// prompts it), and its process is gone. Whether a later launch exists is
// runner policy and is not asserted; the count is logged.
func assertLaterLaunches(t *testing.T, f *antigravityFixture) {
	t.Helper()
	all := f.agy.reports(t)
	t.Logf("launches of the program: %d", len(all))
	if len(all) < 2 {
		return
	}
	for i, r := range all[1:] {
		t.Run(fmt.Sprintf("later_launch_%d", i+2), func(t *testing.T) {
			assertLaunchForm(t, r)
			if len(r.Prompts) != 0 {
				t.Errorf("prompts the later launch received = %q; want none", r.Prompts)
			}
			if !waitProcessGone(r.PID, 10*time.Second) {
				t.Errorf("the later launch (pid %d) is still running", r.PID)
			}
		})
	}
}

// TestAntigravityHarnessSmoke_StubAgent_CompletedTurn drives one whole turn:
// spawn the program, prompt it, read its streamed updates through to the one
// terminal result, with a permission request in the middle that the session
// refuses (it runs below the bypass level), then teardown.
func TestAntigravityHarnessSmoke_StubAgent_CompletedTurn(t *testing.T) {
	f := setupAntigravityFixture(t, "completedturn", "turn")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)

	if res.Status != "completed" {
		t.Fatalf("status = %q (failureMode=%q error=%q); want completed\n--- stdout ---\n%s\n--- stderr ---\n%s",
			res.Status, res.FailureMode, res.Error, stdout, stderr)
	}

	// Launch by name: the session named the harness and nothing inferred it.
	var explicit bool
	for _, d := range res.ResolverDecisions {
		if d.Field == "harness" && d.Kind == "explicit" && d.SelectedRef == "harness:antigravity@harness/v2" {
			explicit = true
		}
	}
	if !explicit {
		t.Errorf("resolver decisions = %+v; want an explicit harness decision for antigravity", res.ResolverDecisions)
	}

	r := f.agy.report(t)
	// Spawn and prompt: the protocol conversation ran in order, once.
	if got := strings.Join(r.Methods, ","); got != "initialize,session/new,session/prompt" {
		t.Errorf("protocol methods = %s; want initialize,session/new,session/prompt", got)
	}
	if len(r.Prompts) != 1 || !strings.Contains(r.Prompts[0], "Run the tests and report") {
		t.Errorf("prompts the program received = %q; want the session prompt once", r.Prompts)
	}
	// Permission denial: below the bypass level the request is refused,
	// never allowed.
	if len(r.Permission) != 1 {
		t.Fatalf("permission answers the program saw = %v; want exactly one", r.Permission)
	}
	if r.Permission[0] == "allow" {
		t.Errorf("the permission request was allowed below the bypass level")
	}
	assertAdapterLaunchShape(t, r)
	// Teardown: the program exits with its session; nothing is left running.
	if !waitProcessGone(r.PID, 10*time.Second) {
		t.Errorf("the program (pid %d) is still running after the session ended", r.PID)
	}
	assertLaterLaunches(t, f)
	// The program's own working directory was the session worktree, not the
	// directory holding the program.
	if r.Cwd == "" || strings.HasPrefix(r.Cwd, f.agy.dir) {
		t.Errorf("program working directory = %q; want the session worktree outside %s", r.Cwd, f.agy.dir)
	}
}

// TestAntigravityHarnessSmoke_StubAgent_Teardown stops the runner mid-turn and
// asserts the program was told to cancel and does not outlive the session.
func TestAntigravityHarnessSmoke_StubAgent_Teardown(t *testing.T) {
	f := setupAntigravityFixture(t, "teardown", "cancel")

	cmd := f.command(context.Background())
	if err := cmd.Start(); err != nil {
		t.Fatalf("start donmai agent run: %v", err)
	}
	// Wait until the program is mid-turn (it has seen the prompt).
	deadline := time.Now().Add(2 * time.Minute)
	var pid int
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(filepath.Join(f.agy.dir, "fake-agy.report")); err == nil { //nolint:gosec // G304: the test's own directory.
			var r fakeAgyReport
			if json.Unmarshal(b, &r) == nil && len(r.Prompts) > 0 {
				pid = r.PID
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if pid == 0 {
		_ = cmd.Process.Kill()
		t.Fatal("the program never received the prompt within 2m")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal donmai agent run: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("donmai agent run did not exit within 60s of SIGINT (mid-turn teardown hung)")
	}
	if !waitProcessGone(pid, 15*time.Second) {
		t.Errorf("the program (pid %d) is still running after teardown", pid)
	}
	if r := f.agy.report(t); r.Cancels < 1 {
		t.Errorf("the program saw %d session/cancel; want at least one before teardown", r.Cancels)
	}
}

// TestAntigravityHarnessSmoke_StubAgent_Refusals asserts each refusal ends the
// session with no completed work, names its kind, and is never retried.
func TestAntigravityHarnessSmoke_StubAgent_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		script string
		// wantKind is the phrase the failure report must carry.
		wantKind string
		// noAuthenticate asserts the program was never asked to sign in.
		noAuthenticate bool
	}{
		{name: "sign-in required", script: "auth", wantKind: "host_login_missing", noAuthenticate: true},
		{name: "quota notice", script: "quota", wantKind: "usage limit"},
		{name: "quota error", script: "quota-error", wantKind: "usage limit"},
		{name: "suspension notice", script: "suspended", wantKind: "suspended"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupAntigravityFixture(t, strings.ReplaceAll(tc.script, "-", ""), tc.script)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			res, stdout, stderr := f.run(t, ctx)

			if res.Status == "completed" {
				t.Fatalf("a %s ended as completed\n--- stdout ---\n%s", tc.name, stdout)
			}
			report := strings.ToLower(res.Error + " " + res.FailureMode + " " + stdout + " " + stderr)
			if !strings.Contains(report, tc.wantKind) {
				t.Errorf("the failure report never names %q\nstatus=%q failureMode=%q error=%q\n--- stderr ---\n%s",
					tc.wantKind, res.Status, res.FailureMode, res.Error, stderr)
			}
			t.Logf("%s: status=%q failureMode=%q error=%q", tc.name, res.Status, res.FailureMode, res.Error)
			r := f.agy.report(t)
			if len(r.Prompts) > 1 {
				t.Errorf("the program received %d prompts; a refusal must not be retried", len(r.Prompts))
			}
			if tc.noAuthenticate && len(r.Authenticate) != 0 {
				t.Errorf("the session called authenticate %v for a personal sign-in; it must never", r.Authenticate)
			}
			if strings.Contains(stdout+stderr, "--login") {
				t.Errorf("the output points at a login flag")
			}
			if !waitProcessGone(r.PID, 10*time.Second) {
				t.Errorf("the program (pid %d) is still running after the refusal", r.PID)
			}
		})
	}
}

// TestAntigravityHarnessSmoke_StubAgent_DeniedToolCall: the program asks
// permission for a tool the session's default deny list names. The request is
// answered with a reject option, never allow, and the turn goes on to its
// end.
func TestAntigravityHarnessSmoke_StubAgent_DeniedToolCall(t *testing.T) {
	f := setupAntigravityFixture(t, "deniedtool", "denied-tool")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)

	if res.Status != "completed" {
		t.Fatalf("status = %q (failureMode=%q error=%q); the turn must go on after a denied call\n--- stdout ---\n%s\n--- stderr ---\n%s",
			res.Status, res.FailureMode, res.Error, stdout, stderr)
	}
	r := f.agy.report(t)
	if len(r.Permission) != 1 || r.Permission[0] != "deny" {
		t.Errorf("permission answers the program saw = %v; want [deny] (the reject option)", r.Permission)
	}
	assertAdapterLaunchShape(t, r)
	assertLaterLaunches(t, f)
}

// TestAntigravityHarnessSmoke_StubAgent_MissingCapability: every session the
// runner composes appends instructions, which reach the program only when it
// advertises the system prompt append. A program that leaves it out must be
// refused before it is ever prompted, and stopped.
func TestAntigravityHarnessSmoke_StubAgent_MissingCapability(t *testing.T) {
	f := setupAntigravityFixture(t, "nocapability", "no-system-prompt")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)

	if res.Status == "completed" {
		t.Fatalf("a program without the system prompt append capability completed a session\n--- stdout ---\n%s", stdout)
	}
	if res.FailureMode != "spawn-failed" {
		t.Errorf("failureMode = %q; want spawn-failed (the refusal comes before any turn)\nerror=%q\n--- stderr ---\n%s", res.FailureMode, res.Error, stderr)
	}
	r := f.agy.report(t)
	if len(r.Prompts) != 0 {
		t.Errorf("the program received %d prompts; a refused session is never prompted", len(r.Prompts))
	}
	if !waitProcessGone(r.PID, 10*time.Second) {
		t.Errorf("the program (pid %d) is still running after the refusal", r.PID)
	}
}

// A case that waits for runner behaviour the binary under test does not have
// declines (recorded in the liveness ledger) naming what it waits for;
// removing the decline turns it on. An opt-out (-short, the live-process
// knob) is recorded as an opt-out first, so a short run is never reported as
// a decline.

func declineUntil(t *testing.T, waitsFor string) {
	t.Helper()
	afh.SkipIfShort(t, "end-to-end agent-run smoke")
	afh.SkipIfKnob(t, afh.SkipLiveDaemonEnv, "operator opted out of live-process smokes")
	afh.DeclineLive(t, "%s", waitsFor)
}

// TestAntigravityHarnessSmoke_StubAgent_MissingCapabilityTypedRefusal: the
// refusal above, read as a typed one: a delivery-unsupported denial naming
// the channel, reported as spawn-failed, the program stopped, no retry.
func TestAntigravityHarnessSmoke_StubAgent_MissingCapabilityTypedRefusal(t *testing.T) {
	f := setupAntigravityFixture(t, "nocapabilitytyped", "no-system-prompt")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)
	if res.FailureMode != "spawn-failed" || !strings.Contains(res.Error, "prompt adaptation denied (delivery_unsupported, channel=") {
		t.Fatalf("failureMode=%q error=%q; want spawn-failed carrying the delivery_unsupported denial and its channel\n--- stdout ---\n%s\n--- stderr ---\n%s",
			res.FailureMode, res.Error, stdout, stderr)
	}
	// The program is stopped first and nothing is retried: one launch only,
	// which never got past initialize.
	all := f.agy.reports(t)
	if len(all) != 1 {
		t.Fatalf("launches of the program = %d; want exactly one (a refusal is never retried)", len(all))
	}
	if got := strings.Join(all[0].Methods, ","); got != "initialize" {
		t.Errorf("protocol methods = %s; want initialize only", got)
	}
	if len(all[0].Prompts) != 0 {
		t.Errorf("the program received %d prompts; want none", len(all[0].Prompts))
	}
	if !waitProcessGone(all[0].PID, 10*time.Second) {
		t.Errorf("the program (pid %d) is still running after the refusal", all[0].PID)
	}
}

// TestAntigravityHarnessSmoke_StubAgent_Steer sends a second prompt into a
// turn that is still running and expects the program to answer it within the
// same turn. Steering has three outcomes with fixed notice phrases: delivered,
// "message not delivered" and "message delivery unknown"; this case drives the
// delivered one.
func TestAntigravityHarnessSmoke_StubAgent_Steer(t *testing.T) {
	declineUntil(t, "waits for an `agent run` input that delivers a message into a running turn: the only mid-turn injection is the token-budget wrap-up, which needs token counts the program never reports, and steering after a turn ends is the wake covered by the Resume case")
	f := setupAntigravityFixture(t, "steer", "steer")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)
	if res.Status != "completed" {
		t.Fatalf("status = %q; want completed\n--- stdout ---\n%s\n--- stderr ---\n%s", res.Status, stdout, stderr)
	}
	r := f.agy.report(t)
	if len(r.Prompts) != 2 {
		t.Fatalf("prompts the program received = %q; want the session prompt and one steering prompt", r.Prompts)
	}
	for _, phrase := range []string{"message not delivered", "message delivery unknown"} {
		if strings.Contains(stdout+stderr, phrase) {
			t.Errorf("a delivered steering message reported %q", phrase)
		}
	}
}

// TestAntigravityHarnessSmoke_StubAgent_Resume: the session's turn ends
// without the work it owes, so the runner steers it. The program advertises
// session loading, so the runner wakes the session by resume: a second launch
// loads the stored program session and prompts it with the directive.
func TestAntigravityHarnessSmoke_StubAgent_Resume(t *testing.T) {
	f := setupAntigravityFixture(t, "resume", "resume")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)
	if res.Status != "completed" {
		t.Fatalf("status = %q (failureMode=%q error=%q); want completed\n--- stdout ---\n%s\n--- stderr ---\n%s",
			res.Status, res.FailureMode, res.Error, stdout, stderr)
	}
	if !res.SteeringTriggered {
		t.Errorf("steeringTriggered = false; the runner should have steered the session")
	}
	all := f.agy.reports(t)
	t.Logf("launches of the program: %d", len(all))
	if len(all) < 2 {
		t.Fatalf("launches of the program = %d; want the session and its wake", len(all))
	}
	if got := strings.Join(all[0].Methods, ","); got != "initialize,session/new,session/prompt" {
		t.Errorf("first launch methods = %s; want initialize,session/new,session/prompt", got)
	}
	wake := all[1]
	if got := strings.Join(wake.Methods, ","); got != "initialize,session/load,session/prompt" {
		t.Errorf("wake launch methods = %s; want initialize,session/load,session/prompt (a load, not a new session)", got)
	}
	assertLaunchForm(t, wake)
	if len(wake.Prompts) != 1 {
		t.Errorf("prompts the wake received = %d; want one (the directive)", len(wake.Prompts))
	}
	// The program saw the stored session id: it names the one the first
	// launch created.
	if !strings.Contains(res.Summary, "resumed fake-session-1") {
		t.Errorf("summary = %q; want the resumed turn's answer naming the stored session", res.Summary)
	}
	for _, r := range all {
		if !waitProcessGone(r.PID, 10*time.Second) {
			t.Errorf("launch (pid %d) is still running after the session ended", r.PID)
		}
	}
}

// TestAntigravityHarnessSmoke_StubAgent_WakeWithoutSessionLoading: the same
// steering when the program does not advertise session loading. The wake is
// refused and the session's own result stands. Whether the refusal costs a
// second launch (to ask the program again what it supports) or none is runner
// policy, so the case holds under both: there is at most one later launch,
// and if there is one it got initialize only, was never prompted, has the
// session form, and is gone.
func TestAntigravityHarnessSmoke_StubAgent_WakeWithoutSessionLoading(t *testing.T) {
	f := setupAntigravityFixture(t, "nowake", "turn")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	res, stdout, stderr := f.run(t, ctx)
	if res.Status != "completed" {
		t.Fatalf("status = %q; want completed\n--- stdout ---\n%s\n--- stderr ---\n%s", res.Status, stdout, stderr)
	}
	all := f.agy.reports(t)
	t.Logf("launches of the program: %d", len(all))
	if len(all) < 1 || len(all) > 2 {
		t.Fatalf("launches of the program = %d; want the session's own launch and at most one later launch", len(all))
	}
	if got := strings.Join(all[0].Methods, ","); got != "initialize,session/new,session/prompt" {
		t.Errorf("first launch methods = %s; want initialize,session/new,session/prompt", got)
	}
	for _, later := range all[1:] {
		if got := strings.Join(later.Methods, ","); got != "initialize" {
			t.Errorf("later launch methods = %s; want initialize only (no load without the capability)", got)
		}
		if len(later.Argv) == 0 || later.Argv[0] != "acp" {
			t.Errorf("later launch argv = %v; want the session form", later.Argv)
		}
	}
	assertLaterLaunches(t, f)
}

// TestAntigravityHarnessSmoke_StubAgent_UsageReading expects the usage read
// to run exactly the documented command form. The adapter reads usage today
// only through its Go interface; no `agent run` surface reaches it.
func TestAntigravityHarnessSmoke_StubAgent_UsageReading(t *testing.T) {
	for _, script := range []string{"usage-valid", "usage-garbage"} {
		t.Run(script, func(t *testing.T) {
			declineUntil(t, "waits for a runner surface that reads usage (the adapter offers it only as a Go interface)")
			f := setupAntigravityFixture(t, script, script)

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			f.run(t, ctx)
			r := f.agy.report(t)
			want := []string{"-p", "/usage", "--output-format", "json"}
			if strings.Join(r.Argv, " ") != strings.Join(want, " ") {
				t.Fatalf("program argv = %q; want exactly the documented usage form %q", r.Argv, want)
			}
		})
	}
}
