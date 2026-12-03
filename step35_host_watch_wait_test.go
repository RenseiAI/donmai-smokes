package smokes

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// watchPaint draws rows onto the terminal the way a renderer paints one frame:
// move to the row, write it, clear the rest of the line. start is the screen
// row of rows[0]. It returns the bytes and, for every row, the offset where
// that row's bytes begin, so a test can cut the frame where a read might.
func watchPaint(start int, rows []string) ([]byte, []int) {
	var out []byte
	offsets := make([]int, len(rows))
	for i, row := range rows {
		offsets[i] = len(out)
		out = fmt.Appendf(out, "\x1b[%d;1H%s\x1b[K", start+i+1, row)
	}
	return out, offsets
}

// watchFleetFixtureRows is the first fleet screen for the two fixture
// sessions, the first card selected, padded to the terminal's height.
func watchFleetFixtureRows() []string {
	card := func(id, context string) [watchCardRows]string {
		return [watchCardRows]string{"● " + id + "  a title", context, "mini · fx", "running 1m", "activity not reported"}
	}
	const inner = 40
	grid := watchTestScreen(nil,
		watchTestFrame(true, inner, card(watchIssueA, "alpha · development")),
		watchTestFrame(false, inner, card(watchIssueB, "beta · qa")))
	// Keep only the grid of watchTestScreen's short screen; the header, the
	// stream title and the help line go where the view puts them on a
	// full-height terminal.
	rows := []string{" test-host   2 running   queue 0   cap 2 / 8   uptime 1m 30s   v0.72.26"}
	rows = append(rows, grid[1:watchCardRows+3]...)
	for len(rows) < 18 {
		rows = append(rows, "")
	}
	rows = append(rows, "session stream  [follow]")
	for len(rows) < watchRows-1 {
		rows = append(rows, "")
	}
	return append(rows, "? help   ↑↓/jk select   enter detail   x stop   [ ] split   0 reset   f follow/pause   g…")
}

// watchHelpOverlayFixtureRows is the keyboard help overlay as the view draws
// it from the row under the header down to the row above the help line.
func watchHelpOverlayFixtureRows() []string {
	entries := [][2]string{
		{"↑↓/jk", "select a session card"},
		{"enter", "show the selected session detail (esc closes detail)"},
		{"esc", "close this help, then detail, then the filter"},
		{"[ ]", "move the cards/stream split"},
		{"0", "reset the split to 50/50 (survives resizes)"},
		{"f", "pause or resume the stream"},
		{"g", "jump to the stream tail"},
		{"p", "pause host admissions"},
		{"q", "quit the dashboard (sessions keep running)"},
		{"ctrl+c", "quit the dashboard"},
	}
	const width = 80
	box := func(text string) string { return "│" + text + strings.Repeat(" ", width-len([]rune(text))) + "│" }
	rows := []string{"╭" + strings.Repeat("─", width) + "╮", box("keyboard help  (? closes)")}
	for _, e := range entries {
		rows = append(rows, box(fmt.Sprintf("%-6s · %s", e[0], e[1])))
	}
	rows = append(rows, box("↑↓ scroll · esc close"), "╰"+strings.Repeat("─", width)+"╯")
	for len(rows) < watchRows-2 {
		rows = append(rows, "")
	}
	return rows
}

// TestWatchWaitReadsCompleteFrame feeds a capture one frame in two reads, cut
// where a terminal read can cut it: the fleet screen with both cards painted
// but not yet the stream title or the help line, and the help overlay with
// its title painted but not yet its quit line. Waiting only for what the wait
// looks for (the cards, the overlay title) returns the half-painted screen,
// which is how the fleet step failed on a hosted macOS runner. The step's
// waits return the complete frame, and on the half-painted one their checks
// name each missing row as the step reports it.
func TestWatchWaitReadsCompleteFrame(t *testing.T) {
	t.Parallel()
	fleet, fleetRows := watchPaint(0, watchFleetFixtureRows())
	overlay, overlayRows := watchPaint(1, watchHelpOverlayFixtureRows())
	quitRow := slices.IndexFunc(watchHelpOverlayFixtureRows(), func(row string) bool {
		return strings.Contains(row, "quit the dashboard (sessions keep running)")
	})
	cases := []struct {
		name string
		// painted is already on screen; frame arrives in two reads, cut at cut.
		painted, frame []byte
		cut            int
		// old is what the step waited for before it read the rows below.
		old func([]string) bool
		// wait is the step's wait; check is its check, run on the cut screen.
		wait  func(*testing.T, *watchCapture) []string
		check func(*watchCheck, []string)
		// missing is what check reports on the cut screen.
		missing []string
	}{
		{
			name:  "fleet cards before the stream title and help line",
			frame: fleet, cut: fleetRows[watchCardRows+3],
			old: func(lines []string) bool {
				_, foundA := watchCardAt(lines, watchIssueA)
				_, foundB := watchCardAt(lines, watchIssueB)
				return foundA && foundB
			},
			wait: func(t *testing.T, c *watchCapture) []string {
				t.Helper()
				_, lines := waitWatchFleet(t, c, "test-host")
				return lines
			},
			check: func(r *watchCheck, lines []string) { checkWatchFleet(r, lines, "test-host") },
			missing: []string{
				`help line does not lead with the "? help" anchor: ""`,
				`help line missing "jk select": ""`,
				`help line missing "enter detail": ""`,
				`help line missing "[ ] split": ""`,
				`help line missing "0 reset": ""`,
				"fleet view has no stream title row",
			},
		},
		{
			name:    "help overlay title before its quit line",
			painted: fleet, frame: overlay, cut: overlayRows[quitRow],
			old:     func(lines []string) bool { return watchRow(lines, "keyboard help") >= 0 },
			wait:    waitWatchHelpOverlay,
			check:   checkWatchHelpOverlay,
			missing: []string{`keyboard help overlay missing "quit the dashboard (sessions keep running)"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			complete := watchScreen(append(slices.Clone(tc.painted), tc.frame...), watchColumns)
			newCapture := func() *watchCapture {
				c := &watchCapture{columns: watchColumns, notify: make(chan struct{}, 1)}
				c.append(append(slices.Clone(tc.painted), tc.frame[:tc.cut]...))
				return c
			}

			// The bare wait accepts the half-painted screen.
			partial, ok := waitWatchScreen(newCapture(), tc.old)
			if !ok || slices.Equal(partial, complete) {
				t.Fatalf("the cut frame should already satisfy the bare wait and differ from the complete one (ok=%t)", ok)
			}
			var r watchCheck
			tc.check(&r, partial)
			reported := strings.Join(append(r.errors, r.fatal), "\n")
			for _, want := range tc.missing {
				if !strings.Contains(reported, want) {
					t.Errorf("check on the cut screen does not report %q; it reported:\n%s", want, reported)
				}
			}

			// The step's wait looks at the cut screen, keeps waiting, and
			// returns the screen once the rest of the frame has arrived. The
			// rest is sent only after the wait has taken the first read's
			// notification, so it has seen the cut screen whatever the
			// scheduling.
			c := newCapture()
			waited := make(chan struct{})
			defer close(waited)
			go func() {
				for len(c.notify) > 0 {
					select {
					case <-waited:
						return
					default:
						runtime.Gosched()
					}
				}
				c.append(tc.frame[tc.cut:])
			}()
			if got := tc.wait(t, c); !slices.Equal(got, complete) {
				t.Errorf("the step's wait returned a screen that is not the complete frame:\n%s", strings.Join(got, "\n"))
			}
		})
	}
}
