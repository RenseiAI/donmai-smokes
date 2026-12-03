// Command fake-agy is a scripted stand-in for the Antigravity command-line
// program, used by the smoke lane so no Google account is ever involved. It
// speaks the Agent Client Protocol (JSON-RPC over standard input and output)
// as `agy acp`, and answers the documented usage form
// `agy -p "/usage" --output-format json`.
//
// The test builds it and installs the result under the name `agy`, in a
// directory of its own. Two files beside the installed program carry the
// test's side of the conversation, so nothing depends on the environment the
// runner hands the child:
//
//	fake-agy.script   one line, the scripted case (see below)
//	fake-agy.report   written after every message: what the first launch saw.
//	                  A later launch (a second session start, or the usage
//	                  form) never overwrites it: it claims fake-agy.report.2,
//	                  then .3, and so on, in launch order.
//
// Scripted cases:
//
//	turn           thought, message, a tool call, a permission request, the tool
//	               result, then a final message carrying the work verdict marker
//	steer          answers "working", then waits for a second prompt in the same
//	               turn and answers it ("steered: <text>")
//	cancel         answers "working", then waits for session/cancel
//	resume         advertises session loading; session/load replays one message
//	               and the following prompt answers naming the loaded session
//	denied-tool    a tool call named AskUserQuestion with a permission request, then
//	               a final message saying how the request was answered
//	no-system-prompt  like turn, but the program leaves out the system prompt
//	               append capability at initialize
//	auth           advertises sign-in methods; session/new fails -32000
//	quota          a quota notice as message text, then end_turn
//	quota-error    an error answer carrying a quota code
//	suspended      a suspension notice as message text, then end_turn
//	usage-valid    (headless -p /usage) a recognizable usage report
//	usage-garbage  (headless -p /usage) output that is not a usage report
//	usage-signin-required        (headless -p /usage) the sign-in required
//	               error answer, exit 1
//	usage-suspended              (headless -p /usage) the account suspended
//	               error answer, exit 1
//	usage-verification-required  (headless -p /usage) the account
//	               verification required error answer, exit 1
//	usage-subscription-required  (headless -p /usage) the subscription
//	               required error answer, exit 1
//	usage-hang     (headless -p /usage) starts one child process, records its
//	               process id in the report, and never answers
//
// Every launch claims its own report file, so the number of report files is
// the number of times the program was started.
//
// The shapes of the steer, resume and usage cases follow the protocol and the
// documented command form; the real program's exact output for them has not
// been observed here, so they are the fixture's own assumption.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// WorkVerdictMarker ends the final message of a completed turn so the runner
// reads the session as finished.
const workVerdictMarker = "WORK_RESULT:passed"

type report struct {
	PID        int               `json:"pid"`
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd"`
	Env        map[string]bool   `json:"env"`
	AgyEnv     []string          `json:"agyEnv"`
	ClientInfo map[string]string `json:"clientInfo"`
	Methods    []string          `json:"methods"`
	Prompts    []string          `json:"prompts"`
	Cancels    int               `json:"cancels"`
	// Permission holds the option id the client chose for each permission
	// request, or "cancelled".
	Permission   []string `json:"permission"`
	Authenticate []string `json:"authenticate"`
	// Children holds the process id of each process this launch started
	// (the usage-hang case starts one).
	Children []int `json:"children,omitempty"`
}

var watchedEnv = []string{
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION", "GOOGLE_GENAI_USE_VERTEXAI", "SSH_CONNECTION", "SSH_CLIENT", "GEMINI_HOME",
}

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type agent struct {
	script string
	dir    string
	report string
	out    io.Writer
	wmu    sync.Mutex

	mu      sync.Mutex
	nextID  int
	waiting map[string]chan json.RawMessage
	rep     report
	cancel  chan struct{}
	steer   chan string
	loaded  string
}

func main() { os.Exit(run()) }

func run() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake-agy: cannot find itself:", err)
		return 2
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	reportPath := claimReport(dir)
	raw, _ := os.ReadFile(filepath.Join(dir, "fake-agy.script")) //nolint:gosec // beside the program, written by the test.
	a := &agent{
		script:  strings.TrimSpace(string(raw)),
		dir:     dir,
		report:  reportPath,
		out:     os.Stdout,
		waiting: map[string]chan json.RawMessage{},
		cancel:  make(chan struct{}),
		steer:   make(chan string, 4),
	}
	a.rep.PID = os.Getpid()
	a.rep.Argv = append([]string{}, os.Args[1:]...)
	a.rep.Cwd, _ = os.Getwd()
	a.rep.Env = map[string]bool{}
	for _, k := range watchedEnv {
		_, a.rep.Env[k] = os.LookupEnv(k)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AGY_") {
			a.rep.AgyEnv = append(a.rep.AgyEnv, k)
		}
	}
	a.save()

	if a.headlessUsage() {
		return a.usage()
	}
	for i, arg := range os.Args {
		if arg == "--log-file" && i+1 < len(os.Args) {
			_ = os.WriteFile(os.Args[i+1], []byte("fake-agy log\n"), 0o600) //nolint:gosec // where the caller asked the program to log.
		}
	}
	return a.serve()
}

// headlessUsage reports whether argv is the documented usage command form.
func (a *agent) headlessUsage() bool {
	var p, format bool
	for i, arg := range os.Args[1:] {
		switch {
		case arg == "-p" && i+2 < len(os.Args) && os.Args[i+2] == "/usage":
			p = true
		case arg == "--output-format" && i+2 < len(os.Args) && os.Args[i+2] == "json":
			format = true
		}
	}
	return p && format
}

// suspensionSentence is the provider's suspension notice.
const suspensionSentence = "This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product."

// usageErrors are the error answers of the usage form: what the program
// prints, with exit status 1, when it refuses the read.
var usageErrors = map[string]string{
	"usage-signin-required":       `{"error":{"code":-32000,"message":"Authentication required"}}`,
	"usage-suspended":             `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"` + suspensionSentence + `","details":[{"reason":"TOS_VIOLATION"}]}}`,
	"usage-verification-required": `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify your account to continue.","details":[{"reason":"VALIDATION_REQUIRED"}]}}`,
	"usage-subscription-required": `{"error":{"code":403,"message":"SUBSCRIPTION_REQUIRED: this account has no eligible subscription"}}`,
}

func (a *agent) usage() int {
	if answer, ok := usageErrors[a.script]; ok {
		fmt.Println(answer)
		return 1
	}
	switch a.script {
	case "usage-valid":
		fmt.Println(`{"quota":{"default-five-hour":{"remaining_fraction":0.88,"reset_in_seconds":9000},"default-weekly":{"remaining_fraction":0.97,"reset_in_seconds":400000}}}`)
		return 0
	case "usage-garbage":
		fmt.Println("usage: <<not a report>> ]]{")
		return 0
	case "usage-hang":
		return a.hang()
	default:
		fmt.Fprintf(os.Stderr, "fake-agy: no usage output scripted for %q\n", a.script)
		return 2
	}
}

// hang starts one child process (a ten-minute sleep with no standard
// streams), records its process id, and answers nothing while the child
// runs. Whoever stops the read must stop both: the program and the process
// it started.
func (a *agent) hang() int {
	child := exec.Command("/bin/sleep", "600") //nolint:gosec // fixed arguments.
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "fake-agy: cannot start the child process:", err)
		return 2
	}
	a.record(func(r *report) { r.Children = append(r.Children, child.Process.Pid) })
	_ = child.Wait()
	return 3
}

// claimReport reserves this launch's report file: fake-agy.report for the
// first launch, then fake-agy.report.2, .3 and so on. The reservation is an
// exclusive create, so launches that overlap never share a file.
func claimReport(dir string) string {
	for n := 1; ; n++ {
		path := filepath.Join(dir, "fake-agy.report")
		if n > 1 {
			path = fmt.Sprintf("%s.%d", path, n)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // beside the program.
		if err == nil {
			_, _ = f.WriteString("{}")
			_ = f.Close()
			return path
		}
		if !os.IsExist(err) || n > 1000 {
			return path
		}
	}
}

func (a *agent) save() {
	a.mu.Lock()
	b, _ := json.Marshal(a.rep)
	a.mu.Unlock()
	path := a.report
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil { //nolint:gosec // beside the program.
		_ = os.Rename(tmp, path) //nolint:gosec // as above.
	}
}

func (a *agent) record(f func(r *report)) {
	a.mu.Lock()
	f(&a.rep)
	a.mu.Unlock()
	a.save()
}

func (a *agent) serve() int {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var m message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "" && m.ID != nil:
			a.answer(m)
		case m.ID == nil:
			if m.Method == "session/cancel" {
				a.record(func(r *report) { r.Cancels++ })
				a.mu.Lock()
				select {
				case <-a.cancel:
				default:
					close(a.cancel)
				}
				a.mu.Unlock()
			}
		default:
			go a.request(m)
		}
	}
	return 0
}

// answer routes the client's reply to a request this program made.
func (a *agent) answer(m message) {
	var id string
	_ = json.Unmarshal(m.ID, &id)
	a.mu.Lock()
	ch := a.waiting[id]
	delete(a.waiting, id)
	a.mu.Unlock()
	if ch == nil {
		return
	}
	body := m.Result
	if m.Error != nil {
		body = m.Error
	}
	ch <- body
}

func (a *agent) send(v any) {
	b, _ := json.Marshal(v)
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_, _ = a.out.Write(append(b, '\n'))
}

func (a *agent) result(id json.RawMessage, v any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": v})
}

func (a *agent) fail(id json.RawMessage, code int, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg, "data": map[string]any{"detail": msg}}})
}

func (a *agent) update(sid string, u map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": u}})
}

func (a *agent) chunk(sid, id, text string) {
	a.update(sid, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": id, "content": map[string]any{"type": "text", "text": text}})
}

func (a *agent) ask(method string, params any) json.RawMessage {
	a.mu.Lock()
	a.nextID++
	id := fmt.Sprintf("agent-%d", a.nextID)
	ch := make(chan json.RawMessage, 1)
	a.waiting[id] = ch
	a.mu.Unlock()
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return <-ch
}

func (a *agent) request(m message) {
	a.record(func(r *report) { r.Methods = append(r.Methods, m.Method) })
	switch m.Method {
	case "initialize":
		var p struct {
			ClientInfo map[string]string `json:"clientInfo"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.record(func(r *report) { r.ClientInfo = p.ClientInfo })
		var methods []any
		if a.script == "auth" {
			methods = []any{
				map[string]any{"id": "oauth-personal", "name": "Log in with Google"},
				map[string]any{"id": "gemini-api-key", "name": "Key"},
			}
		}
		a.result(m.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession":         a.script == "resume",
				"promptCapabilities":  map[string]any{},
				"sessionCapabilities": a.sessionCapabilities(),
			},
			"authMethods": methods,
			"agentInfo":   map[string]any{"name": "fake-agy", "version": "0.0.1"},
		})
	case "authenticate":
		var p struct {
			MethodID string `json:"methodId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.record(func(r *report) { r.Authenticate = append(r.Authenticate, p.MethodID) })
		a.fail(m.ID, -32000, "Authentication required")
	case "session/new":
		if a.script == "auth" {
			a.fail(m.ID, -32000, "Authentication required")
			return
		}
		a.result(m.ID, map[string]any{"sessionId": "fake-session-1"})
	case "session/load":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.mu.Lock()
		a.loaded = p.SessionID
		a.mu.Unlock()
		a.chunk(p.SessionID, "history-1", "earlier answer")
		a.result(m.ID, map[string]any{})
	case "session/prompt":
		a.prompt(m)
	default:
		a.fail(m.ID, -32601, "method not found")
	}
}

// sessionCapabilities advertises the system prompt append every
// runner-composed session needs, except in the case that leaves it out.
func (a *agent) sessionCapabilities() map[string]any {
	if a.script == "no-system-prompt" {
		return map[string]any{}
	}
	return map[string]any{"systemPrompt": map[string]any{}}
}

func (a *agent) prompt(m message) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	text := ""
	if len(p.Prompt) > 0 {
		text = p.Prompt[0].Text
	}
	a.record(func(r *report) { r.Prompts = append(r.Prompts, text) })
	sid := p.SessionID
	end := func(reason string) { a.result(m.ID, map[string]any{"stopReason": reason}) }

	switch a.script {
	case "turn", "no-system-prompt":
		a.update(sid, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
		a.chunk(sid, "m1", "Looking at the file.")
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Run tests", "kind": "execute", "status": "pending", "rawInput": map[string]any{"command": "go test ./..."}})
		body := a.ask("session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  map[string]any{"toolCallId": "t1", "title": "Run tests"},
			"options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		})
		var ans struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(body, &ans)
		chosen := ans.Outcome.OptionID
		if chosen == "" {
			chosen = ans.Outcome.Outcome
		}
		a.record(func(r *report) { r.Permission = append(r.Permission, chosen) })
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "failed"})
		a.chunk(sid, "m2", "permission outcome: "+chosen+"\n\n"+workVerdictMarker+"\n")
		end("end_turn")
	case "denied-tool":
		a.chunk(sid, "m1", "Asking the person a question.")
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Ask a question", "kind": "other", "status": "pending", "name": "AskUserQuestion", "rawInput": map[string]any{"question": "which file?"}})
		body := a.ask("session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  map[string]any{"toolCallId": "t1", "title": "Ask a question", "kind": "other", "name": "AskUserQuestion", "rawInput": map[string]any{"question": "which file?"}},
			"options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		})
		var ans struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(body, &ans)
		chosen := ans.Outcome.OptionID
		if chosen == "" {
			chosen = ans.Outcome.Outcome
		}
		a.record(func(r *report) { r.Permission = append(r.Permission, chosen) })
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "failed"})
		a.chunk(sid, "m2", "carrying on without asking; outcome: "+chosen+"\n\n"+workVerdictMarker+"\n")
		end("end_turn")
	case "steer":
		a.mu.Lock()
		first := len(a.rep.Prompts) == 1
		a.mu.Unlock()
		if !first {
			a.steer <- text
			a.chunk(sid, "m2", "steered: "+text)
			end("end_turn")
			return
		}
		a.chunk(sid, "m1", "working")
		steered := <-a.steer
		a.chunk(sid, "m3", "after steer: "+steered+"\n\n"+workVerdictMarker+"\n")
		end("end_turn")
	case "cancel":
		a.chunk(sid, "m1", "working")
		<-a.cancel
		end("cancelled")
	case "resume":
		a.mu.Lock()
		loaded := a.loaded
		a.mu.Unlock()
		a.chunk(sid, "m1", "resumed "+loaded+"\n\n"+workVerdictMarker+"\n")
		end("end_turn")
	case "quota":
		a.chunk(sid, "m1", "RESOURCE_EXHAUSTED: You have exhausted your capacity on this model. Resets in 3h 10m.")
		end("end_turn")
	case "quota-error":
		a.fail(m.ID, -32603, "QUOTA_EXHAUSTED: usage limit reached")
	case "suspended":
		a.chunk(sid, "m1", suspensionSentence)
		end("end_turn")
	default:
		a.fail(m.ID, -32603, "fake-agy: no turn scripted for "+a.script)
	}
}
