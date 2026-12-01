package painter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caoer/ccc-herdr/internal/facts"
)

func makeExec(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writePluginsJSON(t *testing.T, path, pluginRoot string, enabled bool) {
	t.Helper()
	var list []map[string]any
	if pluginRoot != "" {
		list = append(list, map[string]any{
			"plugin_id":   "ccc-herdr",
			"plugin_root": pluginRoot,
			"enabled":     enabled,
		})
	}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return r
}

func isolateGuardEnv(t *testing.T) (pluginsFile string) {
	t.Helper()
	t.Setenv("CCC_CACHE_DIR", filepath.Join(t.TempDir(), "ccc-status"))
	t.Setenv("UCC_HOME", t.TempDir())
	pluginsFile = filepath.Join(t.TempDir(), "plugins.json")
	oldPlugins := herdrPluginsFile
	oldExe := executablePath
	oldProcDel := procSelfDeleted
	herdrPluginsFile = func() string { return pluginsFile }
	procSelfDeleted = func() bool { return false }
	t.Cleanup(func() {
		herdrPluginsFile = oldPlugins
		executablePath = oldExe
		procSelfDeleted = oldProcDel
	})
	return pluginsFile
}

// The guard path written into a pane is the stable symlink under StateDir(),
// which stays identical and valid across a plugin reinstall that deletes the
// previous per-install checkout directory.
func TestResumeGuardPrefersStableLinkAndSurvivesReinstall(t *testing.T) {
	isolateGuardEnv(t)
	v1 := makeExec(t, filepath.Join(t.TempDir(), "818686-0", "checkout", "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	v2 := makeExec(t, filepath.Join(t.TempDir(), "3688496-0", "checkout", "bin", "ccc-herdr"), "#!/bin/sh\necho v2\n")
	executablePath = func() (string, bool) { return v1, true }

	guard1 := resolveResumeGuard()
	wantStable := StableGuardPath()
	if guard1 != wantStable {
		t.Fatalf("resolveResumeGuard() = %q, want stable path %q", guard1, wantStable)
	}
	if got := realPath(t, guard1); got != realPath(t, v1) {
		t.Fatalf("stable guard points to %q, want %q", got, realPath(t, v1))
	}

	// Plugin reinstall removes v1 and installs v2, updating the stable link.
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(filepath.Dir(v1)))); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGuardLink(v2); err != nil {
		t.Fatalf("SyncGuardLink(v2): %v", err)
	}
	// The path already written into panes is unchanged and resolves to v2.
	if !isExecutableFile(guard1) {
		t.Fatalf("stable guard path %q must remain executable after reinstall", guard1)
	}
	if got := realPath(t, guard1); got != realPath(t, v2) {
		t.Fatalf("stable guard after reinstall points to %q, want %q", got, realPath(t, v2))
	}
}

// Never return a path whose file is gone: a dangling symlink with a deleted
// self executable and no plugin replacement yields "", while a live plugin
// entry in plugins.json repairs the stable link and returns it.
func TestResumeGuardNeverReturnsGonePath(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	v1 := makeExec(t, filepath.Join(t.TempDir(), "818686-0", "checkout", "bin", "ccc-herdr"), "#!/bin/sh\n")
	if _, err := SyncGuardLink(v1); err != nil {
		t.Fatal(err)
	}
	// Delete v1 and simulate Linux /proc/self/exe "(deleted)".
	if err := os.Remove(v1); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, bool) { return "", false }

	if got := resolveResumeGuard(); got != "" {
		t.Fatalf("with deleted binary and no replacement, resolveResumeGuard() = %q, want empty", got)
	}

	// Now a new install appears in plugins.json: guard self-repairs to it.
	v2Root := filepath.Join(t.TempDir(), "999999-0", "checkout")
	v2 := makeExec(t, filepath.Join(v2Root, "bin", "ccc-herdr"), "#!/bin/sh\n")
	writePluginsJSON(t, pluginsFile, v2Root, true)

	got := resolveResumeGuard()
	if got != StableGuardPath() {
		t.Fatalf("with plugins.json replacement, resolveResumeGuard() = %q, want %q", got, StableGuardPath())
	}
	if target := realPath(t, got); target != realPath(t, v2) {
		t.Fatalf("repaired stable link points to %q, want %q", target, realPath(t, v2))
	}
}

// Even if resumeGuard returns a nonexistent path, paintResumes never writes a
// missing guard into a pane's agent_resume argv.
func TestPaintResumesDropsNonexistentGuard(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	launcher := withLauncher(t)
	oldGuard := resumeGuard
	resumeGuard = func() string { return filepath.Join(t.TempDir(), "gone", "ccc-herdr") }
	t.Cleanup(func() { resumeGuard = oldGuard })

	panes.set("p1")
	panes.setNative("p1", "seat000000000000")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now(), time.Time{})

	p.Sweep()
	want := []string{"p1 command " + launcher + " --resume seat000000000000"}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("nonexistent guard must not be written: got %v, want %v", got, want)
	}
}

// When a plugin reinstall deletes the running painter's executable and installs
// a new one in plugins.json, the painter restarts onto the new binary instead
// of painting with the old path.
func TestPainterSelfRestartsWhenExecutableDeletedAndReinstalled(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	p, sock, lines, panes := newTestPainterDynamic(t)
	withLauncher(t)

	v1Root := filepath.Join(t.TempDir(), "818686-0", "checkout")
	v1 := makeExec(t, filepath.Join(v1Root, "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	v2Root := filepath.Join(t.TempDir(), "3688496-0", "checkout")
	v2 := makeExec(t, filepath.Join(v2Root, "bin", "ccc-herdr"), "#!/bin/sh\necho v2\n")
	writePluginsJSON(t, pluginsFile, v1Root, true)

	p.watchSelfBinaryAt(v1)
	panes.set("p1")
	panes.setNative("p1", "seat000000000000")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now(), time.Time{})

	// Simulate reinstall: delete v1 and register v2 in plugins.json.
	if err := os.RemoveAll(v1Root); err != nil {
		t.Fatal(err)
	}
	writePluginsJSON(t, pluginsFile, v2Root, true)
	executablePath = func() (string, bool) { return "", false }

	p.Sweep()

	if got := p.RestartTarget(); got != realPath(t, v2) {
		t.Fatalf("RestartTarget() = %q, want %q", got, realPath(t, v2))
	}
	select {
	case <-p.quit:
	default:
		t.Fatal("painter quit channel must close when restarting onto replacement binary")
	}
	if got := realPath(t, StableGuardPath()); got != realPath(t, v2) {
		t.Fatalf("stable guard must point to replacement %q, got %q", realPath(t, v2), got)
	}
	// Sweep must abort before painting any resume with the old process.
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("replaced painter must restart instead of painting resumes, sent %v", got)
	}
}

// An in-place rebuild (stable plugin layout or dev link) replaces the binary at
// the same path; the painter detects the changed inode/content and restarts.
func TestPainterSelfRestartsOnInPlaceRebuild(t *testing.T) {
	isolateGuardEnv(t)
	p, _, _ := newTestPainter(t)

	bin := makeExec(t, filepath.Join(t.TempDir(), "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	p.watchSelfBinaryAt(bin)

	// Unlink + recreate at the same path (how `go build -o` replaces a binary).
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	makeExec(t, bin, "#!/bin/sh\necho v2-rebuilt\n")

	if !p.checkSelfReplaced() {
		t.Fatal("in-place rebuild must trigger self-restart")
	}
	if got := p.RestartTarget(); got != realPath(t, bin) {
		t.Fatalf("RestartTarget() = %q, want %q", got, realPath(t, bin))
	}
	select {
	case <-p.quit:
	default:
		t.Fatal("quit must close on in-place rebuild")
	}
}

// Even if the old install directory is not deleted yet, plugins.json moving to
// a new plugin_root triggers a restart onto the newly installed binary.
func TestPainterSelfRestartsWhenPluginsJSONMoves(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	p, _, _ := newTestPainter(t)

	v1Root := filepath.Join(t.TempDir(), "v1")
	v1 := makeExec(t, filepath.Join(v1Root, "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	v2Root := filepath.Join(t.TempDir(), "v2")
	v2 := makeExec(t, filepath.Join(v2Root, "bin", "ccc-herdr"), "#!/bin/sh\necho v2\n")
	writePluginsJSON(t, pluginsFile, v1Root, true)

	p.watchSelfBinaryAt(v1)
	if p.checkSelfReplaced() {
		t.Fatal("unchanged binary and plugins.json must not trigger restart")
	}

	writePluginsJSON(t, pluginsFile, v2Root, true)
	if !p.checkSelfReplaced() {
		t.Fatal("plugins.json moving to a new plugin_root must trigger restart")
	}
	if got := p.RestartTarget(); got != realPath(t, v2) {
		t.Fatalf("RestartTarget() = %q, want %q", got, realPath(t, v2))
	}
}

// Mid-reinstall (between uninstall and install completing), the old binary is
// gone and no replacement exists yet: do not quit/restart onto nothing.
func TestPainterDoesNotRestartWithoutReplacement(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	p, _, _ := newTestPainter(t)

	v1Root := filepath.Join(t.TempDir(), "v1")
	v1 := makeExec(t, filepath.Join(v1Root, "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	writePluginsJSON(t, pluginsFile, v1Root, true)
	p.watchSelfBinaryAt(v1)

	if err := os.RemoveAll(v1Root); err != nil {
		t.Fatal(err)
	}
	writePluginsJSON(t, pluginsFile, "", false)

	if p.checkSelfReplaced() {
		t.Fatal("missing binary with no replacement must not trigger restart")
	}
	if got := p.RestartTarget(); got != "" {
		t.Fatalf("RestartTarget() = %q, want empty", got)
	}
	select {
	case <-p.quit:
		t.Fatal("quit must stay open while waiting for replacement")
	default:
	}
}

// Per-session resume launcher uses ucc-<profile> whenever the binding knows the
// session's profile and that binary exists, falling back to ucc-auto only when
// it does not.
func TestResumeLauncherUsesSessionProfileWithAutoFallback(t *testing.T) {
	uccHome := t.TempDir()
	t.Setenv("UCC_HOME", uccHome)

	autoBin := makeExec(t, filepath.Join(uccHome, "bin", "ucc-auto"), "#!/bin/sh\n")
	cannierBin := makeExec(t, filepath.Join(uccHome, "bin", "ucc-calls_cannier49"), "#!/bin/sh\n")
	uplandsBin := makeExec(t, filepath.Join(uccHome, "bin", "ucc-uplands-pick-6x"), "#!/bin/sh\n")

	cases := []struct {
		name  string
		cache facts.Cache
		want  string
	}{
		{
			name:  "launch_profile",
			cache: facts.Cache{LaunchProfile: "calls_cannier49"},
			want:  cannierBin,
		},
		{
			name:  "claude_config_dir",
			cache: facts.Cache{ClaudeConfigDir: filepath.Join(uccHome, "profiles", "uplands-pick-6x")},
			want:  uplandsBin,
		},
		{
			name:  "transcript_path",
			cache: facts.Cache{TranscriptPath: filepath.Join(uccHome, "profiles", "calls_cannier49", "projects", "x", "y.jsonl")},
			want:  cannierBin,
		},
		{
			name:  "unknown_profile_falls_back_to_auto",
			cache: facts.Cache{LaunchProfile: "retired_profile"},
			want:  autoBin,
		},
		{
			name:  "no_profile_falls_back_to_auto",
			cache: facts.Cache{},
			want:  autoBin,
		},
		{
			name:  "vanilla_claude_dir_falls_back_to_auto",
			cache: facts.Cache{ClaudeConfigDir: "/home/u/.claude"},
			want:  autoBin,
		},
		{
			name:  "traversal_profile_rejected_falls_back_to_auto",
			cache: facts.Cache{LaunchProfile: "../ucc-auto"},
			want:  autoBin,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resumeLauncherFor(tc.cache); got != tc.want {
				t.Fatalf("resumeLauncherFor(%+v) = %q, want %q", tc.cache, got, tc.want)
			}
		})
	}

	// A known profile launcher works even when ucc-auto is absent.
	if err := os.Remove(autoBin); err != nil {
		t.Fatal(err)
	}
	if got := resumeLauncherFor(facts.Cache{LaunchProfile: "calls_cannier49"}); got != cannierBin {
		t.Fatalf("profile launcher without ucc-auto = %q, want %q", got, cannierBin)
	}
	if got := resumeLauncherFor(facts.Cache{}); got != "" {
		t.Fatalf("no profile and no ucc-auto = %q, want empty", got)
	}
}

func writeClaimantWithProfile(t *testing.T, sid, paneID, sock, configDir string, lastHook time.Time) {
	t.Helper()
	body := map[string]any{
		"session_id":              sid,
		"herdr_pane_id":           paneID,
		"herdr_socket_path":       sock,
		"claude_config_dir":       configDir,
		"last_known_role":         "worker",
		"last_hook_event_time":    lastHook.Format(time.RFC3339Nano),
		"last_session_start_time": lastHook.Add(-time.Minute).Format(time.RFC3339Nano),
		"last_session_end_time":   time.Time{}.Format(time.RFC3339Nano),
	}
	data, _ := json.Marshal(body)
	if err := os.WriteFile(filepath.Join(facts.CacheDir(), sid+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Sweep reports each pane's own profile launcher (ucc-<profile>) where known,
// ucc-auto where unknown, and immediately updates a pane's resume when its
// profile becomes known without waiting for resumeRenew.
func TestSweepReportsPerSessionProfileLauncherAndUpdates(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	autoBin := withLauncher(t)
	cannierBin := makeExec(t, filepath.Join(facts.UCCHome(), "bin", "ucc-calls_cannier49"), "#!/bin/sh\n")
	uplandsBin := makeExec(t, filepath.Join(facts.UCCHome(), "bin", "ucc-uplands-pick-6x"), "#!/bin/sh\n")

	panes.set("p1", "p2")
	panes.setNative("p1", "seat100000000000")
	panes.setNative("p2", "seat200000000000")
	now := time.Now()
	writeClaimantWithProfile(t, "seat100000000000", "p1", sock, filepath.Join(facts.UCCHome(), "profiles", "calls_cannier49"), now)
	writeClaimant(t, "seat200000000000", "p2", sock, now, time.Time{})

	p.Sweep()
	got := resumeWire(drain(lines))
	want1 := "p1 " + resumeArgv(cannierBin, "seat100000000000")
	want2 := "p2 " + resumeArgv(autoBin, "seat200000000000")
	seen := map[string]bool{}
	for _, g := range got {
		seen[g] = true
	}
	if len(got) != 2 || !seen[want1] || !seen[want2] {
		t.Fatalf("sweep resume reports = %v, want {%q, %q}", got, want1, want2)
	}

	// Now p2's cache learns its profile: the very next Repaint re-reports with
	// ucc-uplands-pick-6x rather than staying on ucc-auto for resumeRenew.
	writeClaimantWithProfile(t, "seat200000000000", "p2", sock, filepath.Join(facts.UCCHome(), "profiles", "uplands-pick-6x"), now)
	p.Repaint("seat200000000000", false)
	want2Updated := []string{"p2 " + resumeArgv(uplandsBin, "seat200000000000")}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want2Updated, "|") {
		t.Fatalf("profile change must update resume immediately: got %v, want %v", got, want2Updated)
	}
}

// On Linux, an in-place `go build -o` unlinks the running inode (so
// /proc/self/exe ends in " (deleted)") and writes a new file at the same path.
// The painter must restart onto the rebuilt self.path, not an unrelated entry
// in plugins.json.
func TestPainterSelfRestartsOnLinuxInPlaceRebuildWithProcDeleted(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	p, _, _ := newTestPainter(t)

	devBin := makeExec(t, filepath.Join(t.TempDir(), "dev", "bin", "ccc-herdr"), "#!/bin/sh\necho v1\n")
	otherRoot := filepath.Join(t.TempDir(), "other-plugin")
	makeExec(t, filepath.Join(otherRoot, "bin", "ccc-herdr"), "#!/bin/sh\necho other\n")
	writePluginsJSON(t, pluginsFile, otherRoot, true)

	p.watchSelfBinaryAt(devBin)

	// Simulate Linux unlink + recreate at devBin: /proc/self/exe now says (deleted).
	if err := os.Remove(devBin); err != nil {
		t.Fatal(err)
	}
	makeExec(t, devBin, "#!/bin/sh\necho v2\n")
	procSelfDeleted = func() bool { return true }

	if !p.checkSelfReplaced() {
		t.Fatal("Linux in-place rebuild with /proc/self/exe (deleted) must trigger restart")
	}
	if got := p.RestartTarget(); got != realPath(t, devBin) {
		t.Fatalf("RestartTarget() = %q, want rebuilt self %q", got, realPath(t, devBin))
	}
}

// installedPluginBinary accepts both herdr's bare-array plugins.json and a
// wrapped {"plugins": [...]} schema, and skips disabled entries.
func TestInstalledPluginBinarySupportsWrappedSchema(t *testing.T) {
	pluginsFile := isolateGuardEnv(t)
	root := filepath.Join(t.TempDir(), "wrapped")
	bin := makeExec(t, filepath.Join(root, "bin", "ccc-herdr"), "#!/bin/sh\n")

	wrapped := `{"version":1,"plugins":[{"plugin_id":"ccc-herdr","plugin_root":"` + root + `","enabled":true}]}`
	if err := os.WriteFile(pluginsFile, []byte(wrapped), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginBinary(); got != realPath(t, bin) {
		t.Fatalf("wrapped plugins.json = %q, want %q", got, realPath(t, bin))
	}

	disabled := `[{"plugin_id":"ccc-herdr","plugin_root":"` + root + `","enabled":false}]`
	if err := os.WriteFile(pluginsFile, []byte(disabled), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginBinary(); got != "" {
		t.Fatalf("disabled plugin must be skipped, got %q", got)
	}
}

// SyncGuardLink rejects non-executable targets and never replaces a regular
// file at StableGuardPath() with a self-referential symlink even when
// StateDir() traverses a symlinked parent (e.g. macOS /var -> /private/var).
func TestSyncGuardLinkEdgeCasesAndSymlinkedParentDir(t *testing.T) {
	isolateGuardEnv(t)
	if _, err := SyncGuardLink(""); err == nil {
		t.Fatal("empty target must fail")
	}
	if _, err := SyncGuardLink(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing target must fail")
	}
	nonExec := filepath.Join(t.TempDir(), "nonexec")
	if err := os.WriteFile(nonExec, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGuardLink(nonExec); err == nil {
		t.Fatal("non-executable target must fail")
	}

	// Simulate /var -> /private/var: CCC_CACHE_DIR goes through a symlinked parent.
	realBase := t.TempDir()
	aliasParent := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realBase, aliasParent); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCC_CACHE_DIR", filepath.Join(aliasParent, "ccc-status"))
	stable := StableGuardPath()
	makeExec(t, stable, "#!/bin/sh\necho direct\n")

	if _, err := SyncGuardLink(stable); err != nil {
		t.Fatalf("SyncGuardLink(stable) through symlinked parent: %v", err)
	}
	info, err := os.Lstat(stable)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("regular file at StableGuardPath() must not be replaced by a self-symlink")
	}
}

// When guard transitions from "" (unguarded fallback) to a real executable,
// paintResume re-reports immediately without waiting for resumeRenew.
func TestPaintResumeReReportsWhenGuardChanges(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	launcher := withLauncher(t)
	panes.set("p1")
	panes.setNative("p1", "seat000000000000")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now(), time.Time{})

	// First sweep with no guard available -> unguarded argv.
	guardVal := ""
	resumeGuard = func() string { return guardVal }
	p.Sweep()
	want1 := []string{"p1 command " + launcher + " --resume seat000000000000"}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want1, "|") {
		t.Fatalf("unguarded sweep = %v, want %v", got, want1)
	}

	// Guard becomes available -> next sweep re-reports guarded argv at once.
	guardVal = testGuard
	p.Sweep()
	want2 := []string{"p1 " + resumeArgv(launcher, "seat000000000000")}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want2, "|") {
		t.Fatalf("repaired guard must re-report at once: got %v, want %v", got, want2)
	}
}

