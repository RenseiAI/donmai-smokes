package smokes

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// checkFollowUpArguments reports how the arguments of a follow-up process
// (`claude --resume`) differ from those of the first process of its session.
//
// The CLI restores the conversation and nothing else that a session depends
// on. So a follow-up process must repeat the start arguments with the same
// values: a tool limit that is missing or different no longer holds. Only the
// arguments that name the session are not repeated, because --resume does that.
//
// The fake CLI of the local runtime smoke is compiled from this file too (see
// followUpArgumentsSource), so it may use only the standard library.
func checkFollowUpArguments(start, followUp []string, sessionID string) error {
	var want []string
	for i := 0; i < len(start); i++ {
		switch flag := start[i]; {
		case flag == "--name" || flag == "--session-id":
			i++
		case flag == "--permission-mode" && i+1 < len(start) && start[i+1] == "bypassPermissions" &&
			slices.Contains(start, "--dangerously-skip-permissions"):
			// Both name the same mode, and --dangerously-skip-permissions stays in want.
			i++
		default:
			want = append(want, flag)
		}
	}
	if !slices.Contains(want, "--disallowedTools") {
		return errors.New("the session started without a tool limit, so its follow-up proves nothing")
	}
	want = append(want, "--resume", sessionID)
	if slices.Equal(followUp, want) {
		return nil
	}
	// Name only the flag: a value can be long or private.
	for i, flag := 0, ""; i < len(want); i++ {
		if strings.HasPrefix(want[i], "--") {
			flag = want[i]
		}
		if i >= len(followUp) || followUp[i] != want[i] {
			return fmt.Errorf("follow-up does not repeat the session's %s in its place", flag)
		}
	}
	return errors.New("follow-up has arguments that the session did not start with")
}
