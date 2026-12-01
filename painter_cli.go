package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/caoer/ccc-herdr/internal/facts"
	"github.com/caoer/ccc-herdr/internal/herdr"
	"github.com/caoer/ccc-herdr/internal/painter"
)

// runPainter dispatches the painter verbs: `run` (resident loop, foreground),
// `start` (idempotent detach — what the herdr [[startup]] hook calls), and
// `restart` (stop incumbent and detach — what upgrades call).
func runPainter(args []string) int {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch verb {
	case "run":
		return runPainterLoop()
	case "start":
		return startPainter(false)
	case "restart":
		return startPainter(true)
	default:
		fmt.Fprintln(os.Stderr, "usage: ccc-herdr painter run|start|restart")
		return 2
	}
}

// launchdLabel is the macOS launchd job contrib/ ships.
const launchdLabel = "dev.ccc.herdr-painter"

// launchdTarget names the painter's launchd job when it is loaded ("" when
// not, and off macOS). A loaded job owns the painter's lifecycle: a detached
// child beside it holds the lock while KeepAlive respawns the job forever.
func launchdTarget() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)
	if exec.Command("launchctl", "print", target).Run() != nil {
		return ""
	}
	return target
}

// launchdRun reports that this process IS the launchd job: launchd sets
// XPC_SERVICE_NAME to the job label for the processes it spawns.
func launchdRun() bool { return os.Getenv("XPC_SERVICE_NAME") == launchdLabel }

// kickstartPainter hands start/restart to launchd: `kickstart` starts the job
// if it is down, `kickstart -k` replaces the running instance.
func kickstartPainter(target string, restart bool) int {
	args := []string{"kickstart"}
	if restart {
		args = append(args, "-k")
	}
	out, err := exec.Command("launchctl", append(args, target)...).CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ccc-herdr: launchctl %s: %v %s\n", strings.Join(append(args, target), " "), err, strings.TrimSpace(string(out)))
		return 1
	}
	verb := "started"
	if restart {
		verb = "restarted"
	}
	fmt.Printf("ccc-herdr: painter %s via launchd (%s)\n", verb, target)
	return 0
}

// startPainter launches the resident loop detached and exits — herdr's
// [[startup]] hook is one-shot, not a supervisor, and it reads the hook's
// stdout/stderr pipes to EOF. So the child gets its own session (setsid) and
// a log FILE: an inherited pipe would leave herdr's reader threads (and the
// plugin command log entry) hanging for the painter's whole life.
// Idempotent by flock probe — a second herdr server, a live handoff, or a
// hand start finds the painter already up and no-ops.
// takeover=true (`painter restart`) stops the incumbent first — what an
// upgrade needs, since a running old painter holds the lock and a freshly
// installed binary would no-op against it.
//
// Where the launchd job is loaded, launchd runs the painter and both verbs
// kickstart it instead.
func startPainter(takeover bool) int {
	if target := launchdTarget(); target != "" {
		return kickstartPainter(target, takeover)
	}
	if takeover {
		switch result, pid := painter.StopIncumbent(5 * time.Second); result {
		case painter.Stopped:
			fmt.Printf("ccc-herdr: stopped painter %d\n", pid)
		case painter.Stuck:
			fmt.Fprintf(os.Stderr, "ccc-herdr: painter %d did not release the lock — not starting a second one\n", pid)
			return 1
		case painter.Unidentified:
			// Never fall through to "already running": that is the silent
			// upgrade failure — plugin at the new sha, host painting with the
			// old code, nothing on screen saying so.
			fmt.Fprintf(os.Stderr, "ccc-herdr: a painter holds %s but cannot be named — kill it, then `ccc-herdr painter start`\n", painter.LockPath())
			if cands := painter.PainterProcesses(); len(cands) > 0 {
				fmt.Fprintf(os.Stderr, "  candidates: %v\n", cands)
			}
			return 1
		}
	}
	release, free := painter.AcquireSingleton()
	if !free {
		// If herdr's [[startup]] hook ran `painter start` from a newly
		// installed plugin binary while an incumbent still holds the lock,
		// refresh the stable guard link so the incumbent self-restarts onto
		// it; a worktree or dev binary stays a true no-op.
		if exe, ok := painter.CurrentExecutable(); ok && exe == painter.InstalledPluginBinary() {
			_, _ = painter.SyncGuardLink(exe)
		}
		fmt.Println("ccc-herdr: painter already running")
		return 0
	}
	release() // the child takes the lock for real

	exe, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	var out *os.File
	logPath := painter.LogPath()
	if logPath == "" {
		fmt.Fprintln(os.Stderr, "ccc-herdr: no cache dir resolvable (UCC_HOME unset?) — painter log discarded")
		out, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	} else if err = os.MkdirAll(filepath.Dir(logPath), 0o755); err == nil {
		out, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	}
	if err != nil {
		return fail(err)
	}
	defer out.Close()

	cmd := exec.Command(exe, "painter", "run")
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	pid := cmd.Process.Pid // Release() zeroes it — read first
	_ = cmd.Process.Release()
	fmt.Printf("ccc-herdr: painter started (pid %d) — log %s\n", pid, logPath)
	return 0
}

// runPainterLoop is the resident loop: `ccc-herdr painter run`.
func runPainterLoop() int {
	release, ok := painter.AcquireSingleton()
	if !ok && launchdRun() {
		// launchd runs one instance of its job, so the holder is a painter
		// started beside it (a detached `painter start`). The job is the
		// owner: replace the holder rather than exit into a KeepAlive loop.
		switch result, pid := painter.StopIncumbent(5 * time.Second); result {
		case painter.Stopped:
			fmt.Printf("ccc-herdr: took over from painter %d\n", pid)
		case painter.Stuck, painter.Unidentified:
			fmt.Fprintf(os.Stderr, "ccc-herdr: launchd painter cannot replace the holder of %s (pid %d)\n", painter.LockPath(), pid)
			return 1
		}
		release, ok = painter.AcquireSingleton()
	}
	if !ok {
		fmt.Fprintln(os.Stderr, "ccc-herdr: another painter is already running")
		return 1
	}
	defer release()

	logger := log.New(os.Stdout, "", log.LstdFlags)
	p := painter.New(painter.ConfigPath(), logger)
	p.WatchSelfBinary()
	logger.Printf("painter up — config %s, cache %s", painter.ConfigNote(p.CfgPath), facts.CacheDir())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := p.Run(ctx)
	stop()
	if err != nil {
		return fail(err)
	}
	if restartExe := p.RestartTarget(); restartExe != "" {
		// Hold the O_CLOEXEC lock fd until execve succeeds so no concurrent
		// starter races with our replacement; the kernel closes it atomically
		// as the new binary takes over, or defer release() frees it on error.
		if err := execPainterWithRetry(restartExe, 3*time.Second); err != nil {
			return fail(fmt.Errorf("restart painter onto %s: %w", restartExe, err))
		}
	}
	return 0
}

// execPainterWithRetry replaces this process with target, briefly retrying
// ETXTBSY / ENOEXEC while an in-place `go build -o` finishes writing the file.
func execPainterWithRetry(target string, maxWait time.Duration) error {
	argv := []string{target, "painter", "run"}
	env := os.Environ()
	deadline := time.Now().Add(maxWait)
	for {
		err := syscall.Exec(target, argv, env)
		if (err == syscall.ETXTBSY || err == syscall.ENOEXEC) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return err
	}
}

// resolveSessionIDs expands an optional id/prefix argument against the cache
// dir. No argument = every session with a herdr pane binding.
func resolveSessionIDs(arg string) ([]string, error) {
	dir := facts.CacheDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cache dir %s: %w", dir, err)
	}
	var ids []string
	for _, e := range entries {
		sid, ok := facts.SessionIDFromName(e.Name())
		if !ok {
			continue
		}
		if arg != "" && !strings.HasPrefix(sid, arg) {
			continue
		}
		ids = append(ids, sid)
	}
	if arg != "" && len(ids) == 0 {
		return nil, fmt.Errorf("no session cache matches %q", arg)
	}
	return ids, nil
}

// runCheck prints config diagnostics and, per session, the exact wire lines a
// paint would send. Exit 1 on any diagnostic — same resolver as the painter,
// so check can never disagree with runtime.
func runCheck(args []string) int {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	diags := 0
	fmt.Printf("config: %s\n", painter.ConfigNote(painter.ConfigPath()))
	cfg := painter.LoadConfig(painter.ConfigPath(), func(format string, a ...any) {
		diags++
		fmt.Fprintf(os.Stderr, "diag: "+format+"\n", a...)
	})
	if !cfg.Enabled {
		fmt.Println("painter disabled (enabled = false)")
	}

	ids, err := resolveSessionIDs(arg)
	if err != nil {
		return fail(err)
	}
	sessionMap := facts.LoadSessionMap()
	shown := 0
	for _, sid := range ids {
		cache, err := facts.ReadCache(filepath.Join(facts.CacheDir(), sid+".json"))
		if err != nil || cache.HerdrPaneID == "" || cache.HerdrSocketPath == "" {
			continue
		}
		shown++
		vars := facts.Vars(sid, cache, sessionMap[sid])
		vars["HERDR_TITLE"] = ""
		if title, ok := herdr.FetchPaneTitle(cache.HerdrSocketPath, cache.HerdrPaneID); ok {
			vars["HERDR_TITLE"] = title
		}
		report, ok := painter.ComposeIdentity(cache.HerdrPaneID, cfg, vars, func(format string, a ...any) {
			diags++
			fmt.Fprintf(os.Stderr, "diag: "+format+"\n", a...)
		})
		if ok {
			line, err := herdr.WireLine(report)
			if err == nil {
				fmt.Printf("%s identity: %s\n", shortID(sid), line)
			}
		}
		if cfg.AUQLabel != "" {
			line, err := herdr.WireLine(painter.ComposeAUQ(cache.HerdrPaneID, cfg, cache.AUQPending))
			if err == nil {
				fmt.Printf("%s auq:      %s\n", shortID(sid), line)
			}
		}
	}
	fmt.Printf("%d paintable session(s), %d diagnostic(s)\n", shown, diags)
	if diags > 0 {
		return 1
	}
	return 0
}

// runPaint force-sends one repaint for the matched sessions, bypassing the
// resident painter's dedup (same content → herdr dedups by rendering, and
// the painter's next compose agrees by hash).
func runPaint(args []string) int {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	if cfg := painter.LoadConfig(painter.ConfigPath(), nil); !cfg.Enabled {
		fmt.Fprintln(os.Stderr, "ccc-herdr: painter disabled (enabled = false) — nothing painted")
		return 1
	}
	ids, err := resolveSessionIDs(arg)
	if err != nil {
		return fail(err)
	}
	logger := log.New(os.Stderr, "", 0)
	p := painter.New(painter.ConfigPath(), logger)
	painted := 0
	for _, sid := range ids {
		cache, err := facts.ReadCache(filepath.Join(facts.CacheDir(), sid+".json"))
		if err != nil || cache.HerdrPaneID == "" || cache.HerdrSocketPath == "" {
			continue
		}
		p.Repaint(sid, true)
		painted++
	}
	fmt.Printf("painted %d session(s)\n", painted)
	return 0
}

// shortID trims a session id for display without assuming its length.
func shortID(sid string) string {
	if len(sid) > 8 {
		return sid[:8]
	}
	return sid
}
