package harness

// pi_install.go — resolves (installing if necessary) the pinned `pi` CLI
// binary (@earendil-works/pi-coding-agent) for CI smoke coverage.
//
// Mirrors opencode_install.go's pattern exactly (09-design-pi-adapter.md §8
// / 12-work-breakdown.md W2b's own follow-up note): donmai-smokes never
// imports donmai as a Go library, so it has no import path to donmai's
// provider/harness/pi.PinnedVersion — PiPinnedVersion below is this
// harness's own copy, kept in lockstep by the same pin-bump protocol
// (07 §8's "Upgrade protocol", applied identically to pi per 09 §8's
// version-churn note).
//
// Resolution order in EnsurePiBinary:
//
//  1. $DONMAI_SMOKES_PI_BIN, if set, is used verbatim (operator/CI escape
//     hatch — a runner image that pre-bakes its own copy).
//  2. A `pi` already on $PATH reporting exactly the pinned version is
//     reused, avoiding a redundant install on a developer machine or
//     pre-provisioned runner. Newer versions are not assumed protocol-
//     compatible with the pinned harness contract.
//  3. Otherwise `npm install -g --prefix <isolated dir>
//     @earendil-works/pi-coding-agent@<pin>` installs an isolated copy —
//     NEVER the operator's/runner's real global npm prefix — and returns
//     its binary path.
//
// The npm install in step 3 runs ONCE per test process (per npm executable
// and pin) and is shared by every test that asks for it. Before, each pi
// lane installed its own copy, so one slow registry answer failed one lane
// while its siblings passed. The shared copy lives in a process-level temp
// directory (npm's cache included, so nothing lands in $HOME) and is made
// read-only once installed and verified: a lane that wraps or aliases the
// binary does so in its own t.TempDir, and any write into the shared copy
// fails loudly instead of leaking into another lane. RemoveSharedInstalls,
// called from TestMain, deletes it. A failed install is cached too, so
// every later caller reports the same "could not install the pinned
// program" error rather than paying the limit again.
//
// Skips the calling test cleanly (t.Skipf) when neither an existing binary
// nor npm is available, so the lane degrades gracefully on a runner
// without Node.js instead of failing the whole suite.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// EnvPiBin points directly at a pre-installed pi binary, bypassing
	// resolution/installation entirely.
	EnvPiBin = "DONMAI_SMOKES_PI_BIN"

	// EnvPiPin overrides the version EnsurePiBinary installs or accepts
	// from $PATH. Empty (the default) uses PiPinnedVersion.
	EnvPiPin = "DONMAI_SMOKES_PI_PIN"
)

// PiPinnedVersion mirrors donmai's provider/harness/pi.PinnedVersion as of
// the last pin-bump PR (09-design-pi-adapter.md §8 research-time pin,
// carried forward — see the package doc above for how the two stay in
// lockstep).
const PiPinnedVersion = "0.80.10"

// piNpmPackage is the pinned npm package name.
const piNpmPackage = "@earendil-works/pi-coding-agent"

// piNpmInstallTimeout bounds one install attempt; a cold npm registry fetch
// on a loaded CI runner can take a while.
const piNpmInstallTimeout = 3 * time.Minute

// piNpmInstallAttempts bounds the retries of the shared install: at most
// piNpmInstallAttempts × piNpmInstallTimeout (6m) is spent on it per test
// process, after which every caller fails with the same install error.
const piNpmInstallAttempts = 2

// piVersionProbeTimeout bounds a single "<binary> --version" invocation.
const piVersionProbeTimeout = 10 * time.Second

// piVersionRe extracts a dotted X.Y.Z version from free-form "--version"
// output (mirrors donmai's own provider/harness/pi/probe.go extraction,
// kept independently here since donmai-smokes has no import path to that
// package).
var piVersionRe = regexp.MustCompile(`\d+(?:\.\d+)+`)

// EnsurePiBinary resolves a usable pi CLI binary per the resolution order
// documented above, or calls t.Skipf when none can be obtained.
func EnsurePiBinary(t *testing.T) string {
	t.Helper()

	pin := strings.TrimSpace(os.Getenv(EnvPiPin))
	if pin == "" {
		pin = PiPinnedVersion
	}

	if override := strings.TrimSpace(os.Getenv(EnvPiBin)); override != "" {
		return override
	}

	if path, err := exec.LookPath("pi"); err == nil {
		if v, ok := probePiVersion(path); ok && v == pin {
			return path
		}
	}

	npmPath, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("pi not on PATH at the exact pin and npm not available " +
			"— skipping pi harness smoke")
	}

	inst := sharedPiInstall(npmPath, pin)
	installedHere := false
	inst.once.Do(func() {
		installedHere = true
		inst.install()
	})
	if inst.err != nil {
		t.Fatalf("pi install, not the lane under test: could not install the pinned program "+
			"%s@%s with npm (%d attempts, each limited to %s; shared by every pi test in this process):\n%v",
			piNpmPackage, pin, piNpmInstallAttempts, piNpmInstallTimeout, inst.err)
	}
	if installedHere {
		t.Logf("pi install: installed %s@%s once for this test process at %s (%s)",
			piNpmPackage, pin, inst.bin, inst.summary)
	} else {
		t.Logf("pi install: reusing this process's shared read-only install at %s", inst.bin)
	}
	return inst.bin
}

// piInstall is one shared npm install of the pinned pi, done at most once
// per test process.
type piInstall struct {
	once    sync.Once
	npmPath string
	pin     string

	bin     string // installed binary, set on success
	summary string // per-attempt durations, for the log
	err     error
}

var (
	piInstallsMu sync.Mutex
	piInstalls   = map[string]*piInstall{}
	// piInstallRoot is the process-level temp directory holding every
	// shared install; RemoveSharedInstalls deletes it.
	piInstallRoot string
)

func sharedPiInstall(npmPath, pin string) *piInstall {
	piInstallsMu.Lock()
	defer piInstallsMu.Unlock()
	key := npmPath + "\x00" + pin
	inst, ok := piInstalls[key]
	if !ok {
		inst = &piInstall{npmPath: npmPath, pin: pin}
		piInstalls[key] = inst
	}
	return inst
}

func piInstallRootDir() (string, error) {
	piInstallsMu.Lock()
	defer piInstallsMu.Unlock()
	if piInstallRoot == "" {
		dir, err := os.MkdirTemp("", "donmai-smokes-pi-")
		if err != nil {
			return "", fmt.Errorf("create shared pi install directory: %w", err)
		}
		piInstallRoot = dir
	}
	return piInstallRoot, nil
}

// install runs the npm install, retrying up to piNpmInstallAttempts times,
// verifies the exact pin, and makes the result read-only.
func (p *piInstall) install() {
	root, err := piInstallRootDir()
	if err != nil {
		p.err = err
		return
	}
	base, err := os.MkdirTemp(root, "install-")
	if err != nil {
		p.err = fmt.Errorf("create pi install directory: %w", err)
		return
	}
	var attempts []string
	for attempt := 1; attempt <= piNpmInstallAttempts; attempt++ {
		prefix := filepath.Join(base, fmt.Sprintf("attempt-%d", attempt))
		started := time.Now()
		bin, err := p.installAttempt(prefix, filepath.Join(base, "npm-cache"))
		took := time.Since(started).Round(100 * time.Millisecond)
		if err == nil {
			attempts = append(attempts, fmt.Sprintf("attempt %d/%d installed in %s", attempt, piNpmInstallAttempts, took))
			if err := makeTreeReadOnly(prefix); err != nil {
				p.err = fmt.Errorf("make the shared install read-only: %w", err)
				return
			}
			p.bin = bin
			p.summary = strings.Join(attempts, "; ") + fmt.Sprintf(", limit %s each", piNpmInstallTimeout)
			return
		}
		attempts = append(attempts, fmt.Sprintf("attempt %d/%d failed after %s: %v", attempt, piNpmInstallAttempts, took, err))
	}
	p.err = errors.New(strings.Join(attempts, "\n"))
}

func (p *piInstall) installAttempt(prefix, npmCache string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), piNpmInstallTimeout)
	defer cancel()
	// nolint:gosec // G204: npmPath is resolved via exec.LookPath; args are a
	// closed set (fixed flags + a version string this file owns).
	cmd := exec.CommandContext(
		ctx, p.npmPath,
		"install", "-g", "--no-audit", "--no-fund",
		"--prefix", prefix,
		fmt.Sprintf("%s@%s", piNpmPackage, p.pin),
	)
	cmd.Env = append(os.Environ(), "npm_config_cache="+npmCache)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", fmt.Errorf("npm install -g --prefix %s %s@%s did not finish within %s: %w\n%s",
			prefix, piNpmPackage, p.pin, piNpmInstallTimeout, err, out)
	}
	if err != nil {
		return "", fmt.Errorf("npm install -g --prefix %s %s@%s: %w\n%s", prefix, piNpmPackage, p.pin, err, out)
	}

	installed := filepath.Join(prefix, "bin", "pi")
	if _, statErr := os.Stat(installed); statErr != nil {
		return "", fmt.Errorf("%s@%s installed but binary not found at %s: %w\n--- npm output ---\n%s",
			piNpmPackage, p.pin, installed, statErr, out)
	}
	if v, ok := probePiVersion(installed); !ok || v != p.pin {
		return "", fmt.Errorf("installed pi reports version %q (ok=%v), want exactly %q", v, ok, p.pin)
	}
	return installed, nil
}

// makeTreeReadOnly removes every write bit under root (symlinks excepted),
// so no test can change the shared install.
func makeTreeReadOnly(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		// Parents are visited before their children, and removing a
		// directory's write bit does not stop chmod on its entries.
		return os.Chmod(path, info.Mode().Perm()&^0o222)
	})
}

// RemoveSharedInstalls deletes the shared pi install directory, restoring
// owner write permission first so the read-only tree can be removed. Call it
// from TestMain after m.Run.
func RemoveSharedInstalls() error {
	piInstallsMu.Lock()
	root := piInstallRoot
	piInstallRoot = ""
	piInstalls = map[string]*piInstall{}
	piInstallsMu.Unlock()
	if root == "" {
		return nil
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("remove shared pi install directory %s: %w", root, err)
	}
	return nil
}

// probePiVersion runs "<binary> --version" and extracts the dotted
// version. Returns ok=false on any execution or parse failure.
func probePiVersion(binary string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), piVersionProbeTimeout)
	defer cancel()
	// nolint:gosec // G204: binary is either the operator-supplied override,
	// a PATH-resolved `pi`, or the path this file just installed — never
	// externally-controlled input.
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return "", false
	}
	m := piVersionRe.FindString(strings.TrimSpace(string(out)))
	return m, m != ""
}
