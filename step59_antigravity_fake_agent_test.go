package smokes

// step59_antigravity_fake_agent_test.go — the scripted stand-in for the
// Antigravity command-line program, proven on its own.
//
// testdata/fake-agy is a small program that speaks the Agent Client Protocol
// over standard input and output and answers the documented usage command
// form, so the harness lane in step59_antigravity_harness_test.go never needs
// a Google account, a network, or the real program. This file builds it and
// drives every scripted case over raw JSON-RPC, with no runner in between:
// each case's wire behaviour is pinned here, so a lane that is later turned
// on (steering, resume, usage reading) meets a stand-in that already does
// what the lane expects of it. These tests need only the Go toolchain.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeAgyDir is a directory holding a built fake program installed as `agy`,
// with its script file beside it.
type fakeAgyDir struct {
	dir string
}

func (d fakeAgyDir) program() string { return filepath.Join(d.dir, "agy") }

// report decodes what the fake program recorded about its own run.
func (d fakeAgyDir) report(t *testing.T) fakeAgyReport {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.dir, "fake-agy.report")) //nolint:gosec // G304: the test's own directory.
	if err != nil {
		t.Fatalf("read the fake program's report: %v", err)
	}
	var r fakeAgyReport
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("decode the fake program's report: %v\n%s", err, b)
	}
	return r
}

// reports returns the report of every launch of the program, in launch
// order: fake-agy.report, then fake-agy.report.2, .3 and so on.
func (d fakeAgyDir) reports(t *testing.T) []fakeAgyReport {
	t.Helper()
	var out []fakeAgyReport
	for n := 1; ; n++ {
		name := "fake-agy.report"
		if n > 1 {
			name = fmt.Sprintf("%s.%d", name, n)
		}
		b, err := os.ReadFile(filepath.Join(d.dir, name)) //nolint:gosec // G304: the test's own directory.
		if err != nil {
			return out
		}
		var r fakeAgyReport
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatalf("decode %s: %v\n%s", name, err, b)
		}
		out = append(out, r)
	}
}

// fakeAgyReport mirrors the report the fake program writes.
type fakeAgyReport struct {
	PID          int               `json:"pid"`
	Argv         []string          `json:"argv"`
	Cwd          string            `json:"cwd"`
	Env          map[string]bool   `json:"env"`
	AgyEnv       []string          `json:"agyEnv"`
	ClientInfo   map[string]string `json:"clientInfo"`
	Methods      []string          `json:"methods"`
	Prompts      []string          `json:"prompts"`
	Cancels      int               `json:"cancels"`
	Permission   []string          `json:"permission"`
	Authenticate []string          `json:"authenticate"`
	Children     []int             `json:"children"`
}

// installFakeAgy builds the fake program into a fresh directory under the
// test's temporary space, names it `agy`, and writes the scripted case beside
// it. The directory is absolute and lies outside any session working
// directory, which is what the adapter requires of the program it launches.
func installFakeAgy(t *testing.T, script string) fakeAgyDir {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, "agy"), "./testdata/fake-agy") //nolint:gosec // fixed arguments.
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the fake program: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "fake-agy.script"), []byte(script+"\n"), 0o600); err != nil {
		t.Fatalf("write the fake program's script: %v", err)
	}
	return fakeAgyDir{dir: dir}
}

// acpWire is a minimal JSON-RPC client over the fake program's pipes.
type acpWire struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin interface{ Write([]byte) (int, error) }

	mu      sync.Mutex
	nextID  int
	pending map[int]chan json.RawMessage
	notes   chan wireNote
	// onRequest answers a request the program makes of the client.
	onRequest func(method string, params json.RawMessage) any
}

type wireNote struct {
	Method string
	Params json.RawMessage
}

func startACP(t *testing.T, d fakeAgyDir, onRequest func(method string, params json.RawMessage) any) *acpWire {
	t.Helper()
	cmd := exec.Command(d.program(), "acp", "--log-file", filepath.Join(d.dir, "agy-acp.log")) //nolint:gosec // the test built it.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the fake program: %v", err)
	}
	w := &acpWire{t: t, cmd: cmd, stdin: stdin, pending: map[int]chan json.RawMessage{}, notes: make(chan wireNote, 256), onRequest: onRequest}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	go w.read(bufio.NewScanner(stdout))
	return w
}

func (w *acpWire) read(sc *bufio.Scanner) {
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "":
			var id int
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			body := m.Result
			if m.Error != nil {
				body = json.RawMessage(`{"error":` + string(m.Error) + `}`)
			}
			w.mu.Lock()
			ch := w.pending[id]
			delete(w.pending, id)
			w.mu.Unlock()
			if ch != nil {
				ch <- body
			}
		case m.ID != nil:
			var reply any
			if w.onRequest != nil {
				reply = w.onRequest(m.Method, m.Params)
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": reply})
			_, _ = w.stdin.Write(append(b, '\n'))
		default:
			w.notes <- wireNote{Method: m.Method, Params: m.Params}
		}
	}
}

// start sends a request without waiting; the answer arrives on the channel.
func (w *acpWire) start(method string, params any) chan json.RawMessage {
	w.mu.Lock()
	w.nextID++
	id := w.nextID
	ch := make(chan json.RawMessage, 1)
	w.pending[id] = ch
	w.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := w.stdin.Write(append(b, '\n')); err != nil {
		w.t.Fatalf("write %s: %v", method, err)
	}
	return ch
}

func (w *acpWire) notify(method string, params any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if _, err := w.stdin.Write(append(b, '\n')); err != nil {
		w.t.Fatalf("write %s: %v", method, err)
	}
}

func (w *acpWire) wait(ch chan json.RawMessage, what string) json.RawMessage {
	w.t.Helper()
	select {
	case body := <-ch:
		return body
	case <-time.After(20 * time.Second):
		w.t.Fatalf("no answer to %s within 20s", what)
		return nil
	}
}

func (w *acpWire) call(method string, params any) json.RawMessage {
	w.t.Helper()
	return w.wait(w.start(method, params), method)
}

// untilText collects updates until one message chunk contains want, and
// returns the update kinds seen on the way, in order.
func (w *acpWire) untilText(want string) []string {
	w.t.Helper()
	var kinds []string
	deadline := time.After(20 * time.Second)
	for {
		select {
		case n := <-w.notes:
			var p struct {
				Update struct {
					Kind    string `json:"sessionUpdate"`
					Content struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"update"`
			}
			_ = json.Unmarshal(n.Params, &p)
			kinds = append(kinds, p.Update.Kind)
			if strings.Contains(p.Update.Content.Text, want) {
				return kinds
			}
		case <-deadline:
			w.t.Fatalf("no update containing %q within 20s; saw %v", want, kinds)
			return kinds
		}
	}
}

func (w *acpWire) handshake() {
	w.t.Helper()
	w.call("initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "smoke-client", "version": "0.0.1"},
	})
}

func promptParams(sid, text string) map[string]any {
	return map[string]any{"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": text}}}
}

func stopReason(t *testing.T, body json.RawMessage) string {
	t.Helper()
	var r struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode a turn answer: %v\n%s", err, body)
	}
	return r.StopReason
}

func errorCode(t *testing.T, body json.RawMessage) int {
	t.Helper()
	var r struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode an error answer: %v\n%s", err, body)
	}
	return r.Error.Code
}

func rejectingClient(method string, params json.RawMessage) any {
	if method == "session/request_permission" {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "deny"}}
	}
	return nil
}

func TestFakeAgy_NormalTurnWithToolCallAndPermissionRequest(t *testing.T) {
	d := installFakeAgy(t, "turn")
	var asked []string
	var mu sync.Mutex
	w := startACP(t, d, func(method string, params json.RawMessage) any {
		mu.Lock()
		asked = append(asked, method)
		mu.Unlock()
		return rejectingClient(method, params)
	})
	w.handshake()
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}}), &created); err != nil || created.SessionID == "" {
		t.Fatalf("session/new gave no session id: %v", err)
	}
	answer := w.start("session/prompt", promptParams(created.SessionID, "run the tests"))
	kinds := w.untilText("WORK_RESULT:passed")
	if got := stopReason(t, w.wait(answer, "session/prompt")); got != "end_turn" {
		t.Fatalf("stop reason = %q, want end_turn", got)
	}
	want := []string{"agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "agent_message_chunk"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("update kinds = %v, want %v", kinds, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != "session/request_permission" {
		t.Fatalf("requests the program made of the client = %v, want one permission request", asked)
	}
	r := d.report(t)
	if len(r.Permission) != 1 || r.Permission[0] != "deny" {
		t.Fatalf("permission outcomes seen by the program = %v, want [deny]", r.Permission)
	}
	if r.ClientInfo["name"] != "smoke-client" {
		t.Fatalf("client identity the program saw = %v", r.ClientInfo)
	}
	if got := strings.Join(r.Methods, ","); got != "initialize,session/new,session/prompt" {
		t.Fatalf("methods = %s", got)
	}
}

func TestFakeAgy_SteerDuringATurn(t *testing.T) {
	d := installFakeAgy(t, "steer")
	w := startACP(t, d, rejectingClient)
	w.handshake()
	w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})
	first := w.start("session/prompt", promptParams("fake-session-1", "start"))
	w.untilText("working")
	second := w.start("session/prompt", promptParams("fake-session-1", "use the other file"))
	w.untilText("steered: use the other file")
	if got := stopReason(t, w.wait(second, "the steering prompt")); got != "end_turn" {
		t.Fatalf("steering prompt stop reason = %q", got)
	}
	w.untilText("after steer: use the other file")
	if got := stopReason(t, w.wait(first, "the first prompt")); got != "end_turn" {
		t.Fatalf("first prompt stop reason = %q", got)
	}
	if r := d.report(t); len(r.Prompts) != 2 {
		t.Fatalf("prompts the program saw = %v, want two", r.Prompts)
	}
}

func TestFakeAgy_CancelEndsTheTurn(t *testing.T) {
	d := installFakeAgy(t, "cancel")
	w := startACP(t, d, rejectingClient)
	w.handshake()
	w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})
	answer := w.start("session/prompt", promptParams("fake-session-1", "go"))
	w.untilText("working")
	w.notify("session/cancel", map[string]any{"sessionId": "fake-session-1"})
	if got := stopReason(t, w.wait(answer, "the cancelled prompt")); got != "cancelled" {
		t.Fatalf("stop reason after cancel = %q, want cancelled", got)
	}
	if r := d.report(t); r.Cancels != 1 {
		t.Fatalf("cancels the program counted = %d, want 1", r.Cancels)
	}
}

func TestFakeAgy_ResumeLoadsTheStoredSession(t *testing.T) {
	d := installFakeAgy(t, "resume")
	w := startACP(t, d, rejectingClient)
	var init struct {
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(w.call("initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]any{"name": "smoke-client", "version": "0.0.1"}}), &init); err != nil {
		t.Fatal(err)
	}
	if !init.AgentCapabilities.LoadSession {
		t.Fatal("the resume case does not advertise session loading")
	}
	w.call("session/load", map[string]any{"sessionId": "stored-9", "cwd": d.dir, "mcpServers": []any{}})
	w.untilText("earlier answer")
	answer := w.start("session/prompt", promptParams("stored-9", "continue"))
	w.untilText("resumed stored-9")
	if got := stopReason(t, w.wait(answer, "the resumed prompt")); got != "end_turn" {
		t.Fatalf("stop reason = %q", got)
	}
}

func TestFakeAgy_AuthRequired(t *testing.T) {
	d := installFakeAgy(t, "auth")
	w := startACP(t, d, rejectingClient)
	var init struct {
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	if err := json.Unmarshal(w.call("initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]any{"name": "smoke-client", "version": "0.0.1"}}), &init); err != nil {
		t.Fatal(err)
	}
	if len(init.AuthMethods) != 2 {
		t.Fatalf("advertised sign-in methods = %+v, want two", init.AuthMethods)
	}
	if code := errorCode(t, w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})); code != -32000 {
		t.Fatalf("session/new error code = %d, want -32000", code)
	}
}

func TestFakeAgy_NoticesAndRefusals(t *testing.T) {
	cases := []struct {
		script   string
		wantText string // a message carrying this text, or ""
		wantErr  int    // an error answer with this code, or 0
	}{
		{script: "quota", wantText: "RESOURCE_EXHAUSTED:"},
		{script: "quota-error", wantErr: -32603},
		{script: "suspended", wantText: "disabled in this account for violation of Terms of Service"},
	}
	for _, tc := range cases {
		t.Run(tc.script, func(t *testing.T) {
			d := installFakeAgy(t, tc.script)
			w := startACP(t, d, rejectingClient)
			w.handshake()
			w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})
			answer := w.start("session/prompt", promptParams("fake-session-1", "go"))
			if tc.wantText != "" {
				w.untilText(tc.wantText)
				if got := stopReason(t, w.wait(answer, "the prompt")); got != "end_turn" {
					t.Fatalf("stop reason = %q, want end_turn", got)
				}
				return
			}
			if code := errorCode(t, w.wait(answer, "the prompt")); code != tc.wantErr {
				t.Fatalf("error code = %d, want %d", code, tc.wantErr)
			}
		})
	}
}

func TestFakeAgy_UsageOutput(t *testing.T) {
	cases := []struct {
		script    string
		wantValid bool
	}{
		{script: "usage-valid", wantValid: true},
		{script: "usage-garbage", wantValid: false},
	}
	for _, tc := range cases {
		t.Run(tc.script, func(t *testing.T) {
			d := installFakeAgy(t, tc.script)
			out, err := exec.Command(d.program(), usageForm...).Output() //nolint:gosec // the test built it.
			if err != nil {
				t.Fatalf("run the usage form: %v", err)
			}
			var parsed struct {
				Quota map[string]struct {
					Remaining float64 `json:"remaining_fraction"`
				} `json:"quota"`
			}
			err = json.Unmarshal(out, &parsed)
			if tc.wantValid {
				if err != nil || len(parsed.Quota) != 2 || parsed.Quota["default-weekly"].Remaining == 0 || parsed.Quota["default-five-hour"].Remaining == 0 {
					t.Fatalf("valid usage output did not parse as a report: err=%v out=%s", err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("garbage usage output parsed as JSON: %s", out)
			}
		})
	}
}

// TestFakeAgy_UsageErrorAnswers pins each error answer of the usage form:
// one JSON error object on standard output and exit status 1, carrying the
// signal that names the case (the code, the provider's reason or the
// message).
func TestFakeAgy_UsageErrorAnswers(t *testing.T) {
	cases := []struct {
		script     string
		wantCode   int
		wantReason string // a details reason, or ""
		wantText   string // a substring of the message
	}{
		{script: "usage-signin-required", wantCode: -32000, wantText: "Authentication required"},
		{script: "usage-suspended", wantCode: 403, wantReason: "TOS_VIOLATION", wantText: "disabled in this account for violation of Terms of Service"},
		{script: "usage-verification-required", wantCode: 403, wantReason: "VALIDATION_REQUIRED", wantText: "Verify your account"},
		{script: "usage-subscription-required", wantCode: 403, wantText: "SUBSCRIPTION_REQUIRED:"},
	}
	for _, tc := range cases {
		t.Run(tc.script, func(t *testing.T) {
			d := installFakeAgy(t, tc.script)
			out, err := exec.Command(d.program(), usageForm...).Output() //nolint:gosec // the test built it.
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("exit = %v, want status 1", err)
			}
			var answer struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Details []struct {
						Reason string `json:"reason"`
					} `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(out, &answer); err != nil {
				t.Fatalf("the answer is not one JSON object: %v\n%s", err, out)
			}
			if answer.Error.Code != tc.wantCode || !strings.Contains(answer.Error.Message, tc.wantText) {
				t.Fatalf("answer = %s, want code %d and a message carrying %q", out, tc.wantCode, tc.wantText)
			}
			reason := ""
			if len(answer.Error.Details) > 0 {
				reason = answer.Error.Details[0].Reason
			}
			if reason != tc.wantReason {
				t.Fatalf("details reason = %q, want %q", reason, tc.wantReason)
			}
			if all := d.reports(t); len(all) != 1 || strings.Join(all[0].Argv, " ") != strings.Join(usageForm, " ") {
				t.Fatalf("reports = %+v, want one launch in the usage form", all)
			}
		})
	}
}

// TestFakeAgy_UsageHangStartsAChildAndNeverAnswers: the hung usage case
// prints nothing, records the one process it started, and is still running
// after a wait. The test runs it in a process group of its own and kills the
// group, as a reader at its deadline would, then checks both are gone.
func TestFakeAgy_UsageHangStartsAChildAndNeverAnswers(t *testing.T) {
	d := installFakeAgy(t, "usage-hang")
	cmd := exec.Command(d.program(), usageForm...) //nolint:gosec // the test built it.
	var out strings.Builder
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the usage form: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	killGroup := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	t.Cleanup(killGroup)

	var child int
	deadline := time.Now().Add(20 * time.Second)
	for child == 0 && time.Now().Before(deadline) {
		if all := d.reports(t); len(all) == 1 && len(all[0].Children) == 1 {
			child = all[0].Children[0]
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if child == 0 {
		t.Fatal("the hung case recorded no child process within 20s")
	}
	select {
	case err := <-exited:
		t.Fatalf("the hung case exited (%v); want it still running", err)
	case <-time.After(2 * time.Second):
	}
	if out.Len() != 0 {
		t.Fatalf("the hung case answered %q; want nothing", out.String())
	}
	if processGone(child) {
		t.Fatalf("the child process %d is not running", child)
	}
	killGroup()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the hung case outlived the kill of its process group")
	}
	if !waitProcessGone(child, 10*time.Second) {
		t.Fatalf("the child process %d outlived the kill of its process group", child)
	}
}

func TestFakeAgy_UnscriptedCaseFailsLoudly(t *testing.T) {
	d := installFakeAgy(t, "no-such-case")
	w := startACP(t, d, rejectingClient)
	w.handshake()
	w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})
	body := w.call("session/prompt", promptParams("fake-session-1", "go"))
	if code := errorCode(t, body); code != -32603 {
		t.Fatalf("an unscripted case answered %s, want an internal error", body)
	}
	if err := exec.Command(d.program(), "-p", "/usage", "--output-format", "json").Run(); err == nil { //nolint:gosec // the test built it.
		t.Fatal("an unscripted usage case exited zero")
	}
}

func TestFakeAgy_DeniedToolCallCarriesOnAfterTheAnswer(t *testing.T) {
	d := installFakeAgy(t, "denied-tool")
	var named string
	w := startACP(t, d, func(method string, params json.RawMessage) any {
		var p struct {
			ToolCall struct {
				Name string `json:"name"`
			} `json:"toolCall"`
		}
		_ = json.Unmarshal(params, &p)
		named = p.ToolCall.Name
		return rejectingClient(method, params)
	})
	w.handshake()
	w.call("session/new", map[string]any{"cwd": d.dir, "mcpServers": []any{}})
	answer := w.start("session/prompt", promptParams("fake-session-1", "go"))
	w.untilText("carrying on without asking; outcome: deny")
	if got := stopReason(t, w.wait(answer, "the prompt")); got != "end_turn" {
		t.Fatalf("stop reason = %q", got)
	}
	if named != "AskUserQuestion" {
		t.Fatalf("the permission request named tool %q, want AskUserQuestion", named)
	}
}

func TestFakeAgy_SystemPromptCapability(t *testing.T) {
	for script, want := range map[string]bool{"turn": true, "no-system-prompt": false} {
		t.Run(script, func(t *testing.T) {
			d := installFakeAgy(t, script)
			w := startACP(t, d, rejectingClient)
			var init struct {
				AgentCapabilities struct {
					SessionCapabilities struct {
						SystemPrompt *json.RawMessage `json:"systemPrompt"`
					} `json:"sessionCapabilities"`
				} `json:"agentCapabilities"`
			}
			body := w.call("initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]any{"name": "smoke-client", "version": "0.0.1"}})
			if err := json.Unmarshal(body, &init); err != nil {
				t.Fatal(err)
			}
			if got := init.AgentCapabilities.SessionCapabilities.SystemPrompt != nil; got != want {
				t.Fatalf("advertises the system prompt append = %v, want %v", got, want)
			}
		})
	}
}

func TestFakeAgy_LaterLaunchesKeepEarlierReports(t *testing.T) {
	d := installFakeAgy(t, "turn")
	first := startACP(t, d, rejectingClient)
	first.handshake()
	path := filepath.Join(d.dir, "fake-agy.report")
	before, err := os.ReadFile(path) //nolint:gosec // G304: the test's own directory.
	if err != nil {
		t.Fatal(err)
	}

	second := startACP(t, d, rejectingClient)
	second.handshake()
	if err := exec.Command(d.program(), "-p", "/usage", "--output-format", "json").Run(); err == nil { //nolint:gosec // the test built it.
		t.Fatal("the usage form with the turn script exited zero")
	}

	after, err := os.ReadFile(path) //nolint:gosec // G304: the test's own directory.
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("a later launch changed the first report:\nbefore %s\nafter  %s", before, after)
	}
	all := d.reports(t)
	if len(all) != 3 {
		t.Fatalf("reports = %d, want one per launch (3: two sessions and the usage form)", len(all))
	}
	if got := strings.Join(all[1].Methods, ","); got != "initialize" {
		t.Fatalf("second launch methods = %s, want initialize", got)
	}
	if len(all[2].Argv) == 0 || all[2].Argv[0] != "-p" {
		t.Fatalf("third launch argv = %v, want the usage form", all[2].Argv)
	}
	if all[0].PID == all[1].PID {
		t.Fatalf("two launches report the same process id %d", all[0].PID)
	}
}

func TestLaunchFormAcceptsExactlyTwoForms(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		ok   bool
	}{
		{"session form", []string{"acp", "--log-file", "x", "--sandbox"}, true},
		{"usage form", []string{"-p", "/usage", "--output-format", "json"}, true},
		{"usage form with a sign-in flag", []string{"-p", "/usage", "--output-format", "json", "--login"}, false},
		{"session form with a sign-in flag", []string{"acp", "--login"}, false},
		{"session form with a storage flag", []string{"acp", "--gemini-dir", "x"}, false},
		{"another prompt", []string{"-p", "hello"}, false},
		{"usage form with an extra flag", []string{"-p", "/usage", "--output-format", "json", "--verbose"}, false},
		{"no arguments", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := launchFormProblem(tc.argv) == ""; got != tc.ok {
				t.Fatalf("launchFormProblem(%v) accepted = %v, want %v", tc.argv, got, tc.ok)
			}
		})
	}
}
