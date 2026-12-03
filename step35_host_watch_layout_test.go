package smokes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	vt "github.com/charmbracelet/x/vt"
	"github.com/creack/pty"

	afh "github.com/RenseiAI/donmai-smokes/harness"
)

const (
	watchColumns = 120
	watchRows    = 36
)

type watchCapture struct {
	columns int
	mu      sync.Mutex
	raw     bytes.Buffer
	notify  chan struct{}
}

func (c *watchCapture) append(data []byte) {
	c.mu.Lock()
	_, _ = c.raw.Write(data)
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *watchCapture) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.raw.Bytes())
}

// watchScreen interprets the PTY transcript as a terminal does and returns the
// rows of the current screen. Searching the accumulated transcript would let a
// stale frame satisfy a check after a split or selection key. The renderer
// repaints with scroll regions (set region, scroll up/down inside it), so the
// transcript is replayed through a terminal emulator that implements them
// rather than a hand-rolled cursor model, which silently ignores them and
// reads the screen as it was before the scroll.
func watchScreen(raw []byte, columns int) []string {
	terminal := vt.NewEmulator(columns, watchRows)
	readerDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, terminal)
		close(readerDone)
	}()
	_, _ = terminal.Write(raw)
	lines := make([]string, terminal.Height())
	for row := range lines {
		var line strings.Builder
		for column := 0; column < terminal.Width(); column++ {
			cell := terminal.CellAt(column, row)
			if cell == nil {
				line.WriteByte(' ')
			} else if cell.Width > 0 {
				line.WriteString(cell.Content)
			}
		}
		lines[row] = strings.TrimRight(line.String(), " ")
	}
	// Read and Close in this dependency share an unsynchronized closed flag.
	// Stop the pipe reader first, then close the now-single-owner emulator.
	_ = terminal.InputPipe().(io.Closer).Close()
	<-readerDone
	_ = terminal.Close()
	return lines
}

func watchRow(lines []string, marker string) int {
	for row, line := range lines {
		if strings.Contains(line, marker) {
			return row
		}
	}
	return -1
}

func waitWatchScreen(c *watchCapture, predicate func([]string) bool) ([]string, bool) {
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for {
		lines := watchScreen(c.snapshot(), c.columns)
		if predicate(lines) {
			return lines, true
		}
		select {
		case <-c.notify:
		case <-deadline.C:
			return watchScreen(c.snapshot(), c.columns), false
		}
	}
}

// watchCheck collects what one look at the screen found wrong, worded as the
// test reports it.
type watchCheck struct {
	errors []string
	fatal  string
}

// Errorf records a problem after which the check goes on.
func (c *watchCheck) Errorf(format string, args ...any) {
	c.errors = append(c.errors, fmt.Sprintf(format, args...))
}

// Fatalf records a problem after which the check cannot go on; the check
// returns right after calling it.
func (c *watchCheck) Fatalf(format string, args ...any) {
	c.fatal = fmt.Sprintf(format, args...)
}

func (c *watchCheck) passed() bool { return len(c.errors) == 0 && c.fatal == "" }

// waitWatchChecked waits until check finds nothing wrong with the screen and
// returns that screen. The program writes a frame at once, but a terminal read
// can deliver part of it, so a screen that already shows what a wait looks for
// may still lack rows painted after it (the help line under the cards, the
// last line of an overlay). Every assertion on a screen therefore lives in the
// check of the wait that produced it, and runs on every screen until all of
// them hold. When the 8 s limit passes first, the check runs once more on the
// last screen and reports what it finds: each Errorf as a test error, then a
// Fatalf, if any, stops the test.
func waitWatchChecked(t *testing.T, c *watchCapture, check func(r *watchCheck, lines []string)) []string {
	t.Helper()
	lines, ok := waitWatchScreen(c, func(lines []string) bool {
		var r watchCheck
		check(&r, lines)
		return r.passed()
	})
	if ok {
		return lines
	}
	var r watchCheck
	check(&r, lines)
	for _, problem := range r.errors {
		t.Error(problem)
	}
	if r.fatal != "" {
		t.Fatal(r.fatal)
	}
	return lines
}

// The fleet fixture's two sessions; cards are named by issue id.
const watchIssueA, watchIssueB = "FIX-101", "FIX-202"

// watchFleetView is what the first fleet screen establishes for the steps
// after it: where the two cards sit and the row of the stream pane's title.
type watchFleetView struct {
	alpha, beta watchCardView
	title       int
}

// checkWatchFleet reads the first fleet screen (every session, --all): both
// cards on one grid row, the header, the help line and the stream title row.
func checkWatchFleet(r *watchCheck, lines []string, host string) watchFleetView {
	alpha, foundA := watchCardAt(lines, watchIssueA)
	beta, foundB := watchCardAt(lines, watchIssueB)
	if !foundA || !foundB {
		r.Fatalf("fleet view never rendered: %q", lines)
		return watchFleetView{}
	}
	if alpha.Row != beta.Row || alpha.Col >= beta.Col {
		r.Fatalf("cards from separate projects did not flow across one grid row: alpha=(%d,%d) beta=(%d,%d) screen=%q", alpha.Row, alpha.Col, beta.Row, beta.Col, lines)
		return watchFleetView{}
	}
	for _, tc := range []struct {
		name    string
		card    watchCardView
		context string
	}{{watchIssueA, alpha, "alpha · development"}, {watchIssueB, beta, "beta · qa"}} {
		if tc.card.Rows[1] != tc.context || tc.card.Rows[2] != "mini · fx" {
			r.Errorf("card %s project/model rows = %q / %q, want %q / %q", tc.name, tc.card.Rows[1], tc.card.Rows[2], tc.context, "mini · fx")
		}
	}
	if !strings.Contains(lines[0], host) || strings.Contains(lines[0], "all projects") || strings.HasPrefix(strings.TrimSpace(lines[0]), "donmai") {
		r.Fatalf("fleet header did not lead with host: %q", lines[0])
		return watchFleetView{}
	}
	if watchRow(lines, "2 running") != 0 {
		r.Errorf("fleet header omitted the session count: %q", lines[0])
	}
	// The host's session slots render as the capacity strip: host active
	// sessions over its maximum.
	if watchRow(lines, "cap 2 / 8") != 0 {
		r.Errorf("fleet header omitted the host's session slots (capacity strip \"cap 2 / 8\"): %q", lines[0])
	}
	// The footer is one line truncated to the terminal width. It always
	// leads with the "? help" anchor, and the "?" overlay lists every
	// control, including the ones the footer drops at this width. The
	// selection and split keys this step presses fit in the footer.
	footer := lines[watchRows-1]
	if !strings.HasPrefix(strings.TrimSpace(footer), "? help") {
		r.Errorf("help line does not lead with the \"? help\" anchor: %q", footer)
	}
	for _, key := range []string{"jk select", "enter detail", "[ ] split", "0 reset"} {
		if !strings.Contains(footer, key) {
			r.Errorf("help line missing %q: %q", key, footer)
		}
	}
	if !alpha.Selected() || !beta.Unselected() {
		r.Fatalf("the first card should open selected, with a heavy frame and ▸ (corner %q marker %q), the second plain (corner %q marker %q)", alpha.Corner, alpha.Marker, beta.Corner, beta.Marker)
		return watchFleetView{}
	}
	title := watchPaneTitleRow(lines)
	if title < 0 {
		r.Fatalf("fleet view has no stream title row: %q", lines)
		return watchFleetView{}
	}
	return watchFleetView{alpha: alpha, beta: beta, title: title}
}

// waitWatchFleet waits for a complete first fleet screen (see
// checkWatchFleet) and returns what it established and the screen itself.
func waitWatchFleet(t *testing.T, c *watchCapture, host string) (watchFleetView, []string) {
	t.Helper()
	var view watchFleetView
	lines := waitWatchChecked(t, c, func(r *watchCheck, lines []string) {
		view = checkWatchFleet(r, lines, host)
	})
	return view, lines
}

// checkWatchHelpOverlay reads the keyboard help overlay. It documents every
// key the fleet step presses, quit included, and the tail key the footer
// drops at the fixture's width.
func checkWatchHelpOverlay(r *watchCheck, help []string) {
	if watchRow(help, "keyboard help") < 0 {
		r.Fatalf("? did not open the keyboard help overlay: %q", help)
		return
	}
	for _, control := range []string{
		"select a session card",
		"show the selected session detail",
		"move the cards/stream split",
		"reset the split to 50/50",
		"jump to the stream tail",
		"quit the dashboard (sessions keep running)",
	} {
		if watchRow(help, control) < 0 {
			r.Errorf("keyboard help overlay missing %q: %q", control, help)
		}
	}
}

// waitWatchHelpOverlay waits for a complete keyboard help overlay; see
// checkWatchHelpOverlay.
func waitWatchHelpOverlay(t *testing.T, c *watchCapture) []string {
	t.Helper()
	return waitWatchChecked(t, c, checkWatchHelpOverlay)
}

// The identity assertions require the full host and optional project label.
// Size that scenario to fit those labels beside the fixture's counters rather
// than depending on the runner's hostname fitting a fixed 120-column header.
// Hostname bytes conservatively bound display cells without a new dependency.
func watchFixtureColumns(host, scope string) int {
	identityColumns := len(host)
	if scope != "" {
		identityColumns += len(" · " + scope)
	}
	counterColumns := len("1 running   queue 0   cap 2 / 8   uptime 1m 30s   v0.72.26")
	const paddingAndGap = 3 // one padding cell per side and one gap
	return max(watchColumns, identityColumns+counterColumns+paddingAndGap)
}

// Hostnames and the fixture counters are ASCII, so bytes give a conservative
// display-cell budget without adding a terminal-width dependency. The styled
// header keeps two padding cells and one gap before the counter group.
func watchQueueFitsCompleteHost(host string, columns int) bool {
	const paddingAndGap = 3
	const primaryAndQueue = "2 running   queue 0"
	return len(host)+paddingAndGap+len(primaryAndQueue) <= columns
}

func startWatchPTY(t *testing.T, binary, cwd, home, daemonURL string, columns int, args ...string) (*os.File, *watchCapture, func()) {
	t.Helper()
	cmd := exec.Command(binary, append([]string{"host", "watch"}, args...)...) //nolint:gosec // compiled SUT and fixed local fixture args
	cmd.Dir = cwd
	cmd.Env = []string{
		"HOME=" + home, "DONMAI_STATE_HOME=" + home,
		"DONMAI_DAEMON_URL=" + daemonURL,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"PATH=/usr/bin:/bin", "LANG=C.UTF-8", "TERM=xterm", "NO_COLOR=1",
	}
	if columns < 1 || columns > 65535 {
		t.Fatalf("invalid host-watch fixture width: %d", columns)
	}
	t.Logf("host-watch PTY fixture columns=%d", columns)
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: watchRows, Cols: uint16(columns)})
	if err != nil {
		t.Fatalf("start compiled host watch in PTY: %v", err)
	}
	capture := &watchCapture{columns: columns, notify: make(chan struct{}, 1)}
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 8192)
		for {
			n, readErr := terminal.Read(buf)
			if n > 0 {
				capture.append(buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	joined := false
	t.Cleanup(func() {
		if !joined {
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("signal exact host-watch PID %d: %v", cmd.Process.Pid, err)
			}
			select {
			case <-waitDone:
				joined = true
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill() // exact owned child only
				<-waitDone
				t.Error("host watch required exact-PID kill after SIGTERM")
			}
		}
		_ = terminal.Close()
		select {
		case <-readerDone:
		case <-time.After(5 * time.Second):
			t.Error("host-watch PTY reader did not join")
		}
	})
	quit := func() {
		t.Helper()
		if _, err := terminal.Write([]byte("q")); err != nil {
			t.Fatalf("send quit key to host watch: %v", err)
		}
		select {
		case err := <-waitDone:
			joined = true
			if err != nil {
				t.Fatalf("host watch did not exit cleanly on q: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("host watch did not exit on q")
		}
	}
	return terminal, capture, quit
}

// TestHostWatchLayoutFromCompiledCLI verifies the actual OSS command against
// read-only localhost daemon responses. The PTY screen is reconstructed after
// each key so old frames cannot satisfy later layout assertions.
func TestHostWatchLayoutFromCompiledCLI(t *testing.T) {
	afh.SkipIfShort(t, "compiled interactive host-watch layout smoke")
	afh.SkipIfKnob(t, afh.SkipLiveDaemonEnv, "operator opted out of live-process smokes")
	source := afh.RequireDonmaiSourceAt(t, inFlightSourceDir())
	afh.SkipIfToolMissing(t, "git", "default host-watch scope reads the current repository remote")
	binary, source := afh.RequireDonmaiBinary(t, afh.LiveBinaryOptions{SourceDir: source, Timeout: 8 * time.Minute})
	t.Logf("compiled host watch from %s", source)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cwd := filepath.Join(root, "checkout")
	for _, path := range []string{home, cwd} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := exec.Command("git", "init", "--quiet", cwd) //nolint:gosec // fixed local fixture directory
	if output, err := git.CombinedOutput(); err != nil {
		t.Fatalf("initialize scope fixture: %v: %s", err, output)
	}
	remote := exec.Command("git", "-C", cwd, "remote", "add", "origin", "https://example.invalid/fixture/alpha.git") //nolint:gosec // no network request
	if output, err := remote.CombinedOutput(); err != nil {
		t.Fatalf("configure scope fixture: %v: %s", err, output)
	}
	type handle struct {
		SessionID    string `json:"sessionId"`
		IssueID      string `json:"issueIdentifier"`
		PID          int    `json:"pid"`
		State        string `json:"state"`
		AcceptedAt   string `json:"acceptedAt"`
		WorktreePath string `json:"worktreePath"`
		ProjectName  string `json:"projectName"`
		Repository   string `json:"repository"`
		Harness      string `json:"harness"`
		Model        string `json:"model"`
		Provider     string `json:"modelProvider"`
		WorkType     string `json:"workType"`
	}
	// Cards are named by issue id, so the fixture sessions carry one.
	const issueA, issueB = watchIssueA, watchIssueB
	sessions := []handle{
		{SessionID: "watch-a-0001", IssueID: issueA, PID: 9101, State: "running", AcceptedAt: "2026-09-28T00:00:00Z", WorktreePath: filepath.Join(root, "sessions", "watch-a-0001"), ProjectName: "alpha", Repository: "fixture/alpha", Harness: "fx", Model: "mini", Provider: "local", WorkType: "development"},
		{SessionID: "watch-b-0002", IssueID: issueB, PID: 9102, State: "running", AcceptedAt: "2026-09-28T00:00:00Z", WorktreePath: filepath.Join(root, "sessions", "watch-b-0002"), ProjectName: "beta", Repository: "fixture/beta", Harness: "fx", Model: "mini", Provider: "local", WorkType: "qa"},
	}
	for _, session := range sessions {
		if err := os.MkdirAll(filepath.Join(session.WorktreePath, ".agent"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(session.WorktreePath, ".agent", "events.jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var callsMu sync.Mutex
	var calls []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		callsMu.Unlock()
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body any
		switch r.URL.Path {
		case "/api/daemon/sessions":
			body = sessions
		case "/api/daemon/status":
			body = map[string]any{"status": "ready", "version": "0.72.26", "activeSessions": 2, "maxSessions": 8, "uptimeSeconds": 90, "pid": 12345}
		case "/api/daemon/stats":
			body = map[string]any{"activeSessions": 2, "queueDepth": 0, "capacity": map[string]any{}}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode local daemon fixture: %v", err)
		}
	}))
	defer daemon.Close()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	hostRunes := []rune(host)
	if len(hostRunes) == 0 {
		hostRunes = []rune("host")
	}
	visibleHostPrefix := string(hostRunes[:min(6, len(hostRunes))])
	t.Run("header fits narrow and wider viewports", func(t *testing.T) {
		tests := []struct {
			name       string
			columns    int
			args       []string
			running    string
			fullHeader bool
		}{
			{name: "narrow_40", columns: 40, args: []string{"--all"}, running: "2 running"},
			{name: "medium_80", columns: 80, args: []string{"--all"}, running: "2 running"},
			{name: "wide_context_fits", columns: watchFixtureColumns(host, "fixture/alpha") + 8, running: "1 running", fullHeader: true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, capture, quit := startWatchPTY(t, binary, cwd, home, daemon.URL, tc.columns, tc.args...)
				queueFits := watchQueueFitsCompleteHost(host, tc.columns)
				t.Logf("queue capacity witness: host_cells=%d width=%d queue_fits=%t", len(host), tc.columns, queueFits)
				waitWatchChecked(t, capture, func(r *watchCheck, lines []string) {
					if watchRow(lines, issueA) < 0 || watchRow(lines, tc.running) < 0 {
						r.Fatalf("host header and session did not render at width %d: %q", tc.columns, lines[:3])
						return
					}
					header := strings.TrimSpace(lines[0])
					if !strings.HasPrefix(header, visibleHostPrefix) {
						r.Errorf("width %d header lost visible host prefix %q: %q", tc.columns, visibleHostPrefix, lines[0])
					}
					if got := len([]rune(lines[0])); got > tc.columns {
						r.Errorf("width %d header occupies %d cells: %q", tc.columns, got, lines[0])
					}
					if watchRow(lines, tc.running) != 0 {
						r.Errorf("width %d header lost the primary running counter from row zero: %q", tc.columns, lines[:3])
					}
					queueRow := watchRow(lines, "queue 0")
					if queueFits && queueRow != 0 {
						r.Errorf("width %d header omitted queue counter despite complete host and primary/queue counters fitting: %q", tc.columns, lines[:3])
					}
					if !queueFits && queueRow >= 0 {
						r.Errorf("width %d header showed queue counter although complete host and primary/queue counters do not fit: row=%d screen=%q", tc.columns, queueRow, lines[:3])
					}
					for row, line := range lines[1:] {
						if strings.Contains(line, "uptime") || strings.Contains(line, "v0.72.26") || strings.Contains(line, "72.26") {
							r.Errorf("width %d header continued onto viewport row %d: %q", tc.columns, row+1, line)
						}
					}
					if tc.fullHeader {
						for _, field := range []string{host, "fixture/alpha", "queue 0", "uptime", "v0.72.26"} {
							if !strings.Contains(lines[0], field) {
								r.Errorf("fitting width %d header omitted %q: %q", tc.columns, field, lines[0])
							}
						}
					}
				})
				quit()
			})
		}
	})
	screenOf := func(c *watchCapture) func() []string {
		return func() []string { return watchScreen(c.snapshot(), c.columns) }
	}
	t.Run("default project scope", func(t *testing.T) {
		terminal, capture, quit := startWatchPTY(t, binary, cwd, home, daemon.URL, watchFixtureColumns(host, "fixture/alpha"))
		waitWatchChecked(t, capture, func(r *watchCheck, lines []string) {
			card, found := watchCardAt(lines, issueA)
			if !found || watchRow(lines, "1 running") < 0 {
				r.Fatalf("default scope never rendered: %q", lines)
				return
			}
			if !strings.Contains(lines[0], host) || !strings.Contains(lines[0], "fixture/alpha") || strings.HasPrefix(strings.TrimSpace(lines[0]), "donmai") {
				r.Fatalf("header did not lead with host and scoped project: %q", lines[0])
				return
			}
			if _, other := watchCardAt(lines, issueB); other || watchRow(lines, "beta · qa") >= 0 {
				r.Fatalf("default scope included other project: %q", lines)
				return
			}
			for row, want := range map[int]string{1: "alpha · development", 2: "mini · fx", 4: "activity not reported"} {
				if card.Rows[row] != want {
					r.Errorf("session card row %d = %q, want %q: %q", row, card.Rows[row], want, card.Rows)
				}
			}
			if !strings.HasPrefix(card.Rows[3], "running") {
				r.Errorf("session card state row = %q, want it to start with running", card.Rows[3])
			}
		})
		// A card keeps to the essentials; the endpoint surface and the tool
		// count are reachable in the selected session's detail.
		if _, err := terminal.Write([]byte("\r")); err != nil {
			t.Fatal(err)
		}
		waitWatchDetail(t, capture, screenOf(capture), issueA,
			field("Harness", "fx"), field("Model", "mini"), field("Endpoint surface", "local"), field("Tools", "not reported"))
		if _, err := terminal.Write([]byte("\x1b")); err != nil {
			t.Fatal(err)
		}
		waitWatchChecked(t, capture, func(r *watchCheck, closed []string) {
			if _, open := watchDetailID(closed); open || watchPaneTitleRow(closed) < 0 {
				r.Fatalf("escape did not return the detail pane to the session stream: %q", closed)
			}
		})
		quit()
	})
	t.Run("fleet grid split and selection", func(t *testing.T) {
		terminal, capture, quit := startWatchPTY(t, binary, cwd, home, daemon.URL, watchFixtureColumns(host, ""), "--all")
		fleet, _ := waitWatchFleet(t, capture, host)
		alpha, beta, initial := fleet.alpha, fleet.beta, fleet.title
		press := func(key string) {
			t.Helper()
			if _, err := terminal.Write([]byte(key)); err != nil {
				t.Fatal(err)
			}
		}
		waitPane := func(what string, ok func(row int) bool) {
			t.Helper()
			waitWatchChecked(t, capture, func(r *watchCheck, next []string) {
				if row := watchPaneTitleRow(next); row < 0 || !ok(row) {
					raw := capture.snapshot()
					if len(raw) > 600 {
						raw = raw[len(raw)-600:]
					}
					r.Fatalf("%s: stream title row is %d, was %d initially; raw tail=%q", what, row, initial, raw)
				}
			})
		}
		// "?" opens the keyboard help overlay; "?" again closes it and leaves
		// the layout as it was.
		press("?")
		waitWatchHelpOverlay(t, capture)
		press("?")
		waitPane("closing the keyboard help did not restore the stream pane", func(row int) bool { return row == initial })
		// ] gives the grid more rows, so the stream title moves down; [ moves
		// it up; 0 restores the default split.
		press("]")
		waitPane("split key did not move the stream pane down", func(row int) bool { return row > initial })
		press("0")
		waitPane("split reset did not restore the stream pane", func(row int) bool { return row == initial })
		press("[")
		waitPane("split key did not move the stream pane up", func(row int) bool { return row < initial })
		press("0")
		waitPane("split reset did not restore the stream pane", func(row int) bool { return row == initial })

		press("j")
		waitWatchChecked(t, capture, func(r *watchCheck, screen []string) {
			movedA, foundA := watchCardAt(screen, issueA)
			movedB, foundB := watchCardAt(screen, issueB)
			if !foundA || !foundB || !movedA.Unselected() || !movedB.Selected() {
				r.Fatalf("heavy frame and ▸ did not move to the second card: %q", screen[1:4])
				return
			}
			// Selection changes the frame, never a card's place.
			if movedA.Row != alpha.Row || movedA.Col != alpha.Col || movedB.Row != beta.Row || movedB.Col != beta.Col {
				r.Errorf("selection moved a card: alpha (%d,%d)->(%d,%d) beta (%d,%d)->(%d,%d)", alpha.Row, alpha.Col, movedA.Row, movedA.Col, beta.Row, beta.Col, movedB.Row, movedB.Col)
			}
		})
		quit()
	})
	callsMu.Lock()
	observed := append([]string(nil), calls...)
	callsMu.Unlock()
	if len(observed) < 6 {
		t.Fatalf("host watch did not poll sessions/status/stats for both views: %v", observed)
	}
	allowed := map[string]bool{"GET /api/daemon/sessions": true, "GET /api/daemon/status": true, "GET /api/daemon/stats": true}
	seen := map[string]bool{}
	for _, call := range observed {
		if !allowed[call] {
			t.Fatalf("host watch made non-read or unexpected daemon request %q", call)
		}
		seen[call] = true
	}
	for call := range allowed {
		if !seen[call] {
			t.Errorf("host watch did not call %s", call)
		}
	}
	t.Logf("compiled CLI rendered current PTY frames and made %d local GET calls", len(observed))
}
