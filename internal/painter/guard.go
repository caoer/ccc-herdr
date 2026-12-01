package painter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/caoer/ccc-herdr/internal/facts"
)

// exeCheckInterval bounds how long a resident painter can keep running after
// its binary was replaced on disk between periodic sweeps.
const exeCheckInterval = 5 * time.Second

// exeIdentity snapshots the running painter binary at startup so the resident
// loop can detect both in-place rebuilds and directory-swap reinstalls.
type exeIdentity struct {
	path         string
	dev, ino     uint64
	size         int64
	mod          time.Time
	pluginBin    string
	stableTarget string
}

var guardLinkSeq atomic.Uint64

// Test hooks for environment isolation.
var (
	executablePath   = defaultExecutablePath
	procSelfDeleted  = defaultProcSelfDeleted
	herdrPluginsFile = defaultHerdrPluginsFile
)

// isExecutableFile reports whether path resolves (following symlinks) to an
// existing regular file with at least one execute bit set. A dangling symlink
// returns false.
func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// StableGuardPath is the persistent symlink path written into panes'
// agent_resume commands (`$UCC_HOME/cache/ccc-herdr/ccc-herdr`). Unlike
// herdr's per-install `github-installations/<id>/<n>-0/checkout/bin/ccc-herdr`,
// this path does not change across plugin reinstalls.
func StableGuardPath() string {
	dir := StateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "ccc-herdr")
}

// SyncGuardLink atomically points StableGuardPath() at the real executable
// path of target. Returns ("", nil) when StateDir() is unresolvable, or an
// error if target does not exist or is not executable.
func SyncGuardLink(target string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("empty guard target")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	real := abs
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		real = resolved
	}
	realInfo, err := os.Stat(real)
	if err != nil || realInfo.IsDir() || !realInfo.Mode().IsRegular() || realInfo.Mode()&0o111 == 0 {
		return "", fmt.Errorf("guard target %q is not an executable file", real)
	}
	link := StableGuardPath()
	if link == "" {
		return "", nil
	}
	if real == link {
		return link, nil
	}
	// Never replace a regular file at link with a symlink pointing to itself
	// (e.g. when StateDir() traverses a symlink like macOS /var -> /private/var).
	if linkInfo, err := os.Lstat(link); err == nil && os.SameFile(linkInfo, realInfo) {
		return link, nil
	}
	if existing, err := os.Readlink(link); err == nil && existing == real {
		return link, nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return "", err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", link, os.Getpid(), guardLinkSeq.Add(1))
	if err := os.Symlink(real, tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return link, nil
}

// CurrentExecutable returns this process's real executable path if and only if
// the file still exists on disk and has not been unlinked.
func CurrentExecutable() (string, bool) {
	return executablePath()
}

func defaultProcSelfDeleted() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	target, err := os.Readlink("/proc/self/exe")
	return err == nil && strings.HasSuffix(target, " (deleted)")
}

func defaultExecutablePath() (string, bool) {
	if procSelfDeleted() {
		return "", false
	}
	p, err := os.Executable()
	if err != nil || p == "" {
		return "", false
	}
	if !isExecutableFile(p) {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && isExecutableFile(real) {
		return real, true
	}
	return p, true
}

func defaultHerdrPluginsFile() string {
	if dir := strings.TrimSpace(os.Getenv("HERDR_CONFIG_DIR")); dir != "" {
		return filepath.Join(filepath.Clean(dir), "plugins.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "herdr", "plugins.json")
}

type pluginRecord struct {
	PluginID   string `json:"plugin_id"`
	PluginRoot string `json:"plugin_root"`
	Enabled    *bool  `json:"enabled"`
}

func parsePluginsJSON(data []byte) []pluginRecord {
	var list []pluginRecord
	if json.Unmarshal(data, &list) == nil {
		return list
	}
	var wrapped struct {
		Plugins []pluginRecord `json:"plugins"`
	}
	if json.Unmarshal(data, &wrapped) == nil {
		return wrapped.Plugins
	}
	return nil
}

// InstalledPluginBinary reads herdr's plugins.json and returns the currently
// installed enabled ccc-herdr binary path if it exists and is executable.
func InstalledPluginBinary() string {
	return installedPluginBinary()
}

func installedPluginBinary() string {
	path := herdrPluginsFile()
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, pl := range parsePluginsJSON(data) {
		if pl.PluginID != "ccc-herdr" || pl.PluginRoot == "" {
			continue
		}
		if pl.Enabled != nil && !*pl.Enabled {
			continue
		}
		bin := filepath.Join(pl.PluginRoot, "bin", "ccc-herdr")
		if !isExecutableFile(bin) {
			continue
		}
		if real, err := filepath.EvalSymlinks(bin); err == nil && isExecutableFile(real) {
			return real
		}
		return bin
	}
	return ""
}

func resolvedStableGuard() string {
	link := StableGuardPath()
	if !isExecutableFile(link) {
		return ""
	}
	real, err := filepath.EvalSymlinks(link)
	if err != nil || !isExecutableFile(real) {
		return ""
	}
	return real
}

// resolveResumeGuard returns a guard binary path guaranteed to exist and be
// executable on disk, preferring StableGuardPath() so saved pane resume commands
// survive plugin reinstalls. Returns "" if no valid guard binary exists.
func resolveResumeGuard() string {
	if stable := StableGuardPath(); stable != "" && isExecutableFile(stable) {
		return stable
	}
	bin, ok := executablePath()
	if !ok {
		bin = installedPluginBinary()
	}
	if !isExecutableFile(bin) {
		return ""
	}
	if link, err := SyncGuardLink(bin); err == nil && link != "" && isExecutableFile(link) {
		return link
	}
	return bin
}

// isValidProfileName guards against path separators or traversal in a profile
// name before joining it under $UCC_HOME/bin/ucc-<profile>.
func isValidProfileName(profile string) bool {
	if profile == "" || profile == "." || profile == ".." {
		return false
	}
	return !strings.ContainsAny(profile, "/\\ \t\r\n")
}

// resumeLauncherFor resolves the ucc launcher for one session by absolute path:
// `$UCC_HOME/bin/ucc-<profile>` when the session binding knows its profile and
// that executable exists on disk, else `$UCC_HOME/bin/ucc-auto`, else "".
func resumeLauncherFor(cache facts.Cache) string {
	home := facts.UCCHome()
	if home == "" {
		return ""
	}
	if profile := strings.TrimSpace(facts.Profile(cache)); isValidProfileName(profile) {
		candidate := filepath.Join(home, "bin", "ucc-"+profile)
		if isExecutableFile(candidate) {
			return candidate
		}
	}
	fallback := filepath.Join(home, "bin", "ucc-auto")
	if isExecutableFile(fallback) {
		return fallback
	}
	return ""
}

func fileDevIno(info os.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

func sameExeInfo(self *exeIdentity, info os.FileInfo) bool {
	dev, ino, ok := fileDevIno(info)
	if ok && (dev != self.dev || ino != self.ino) {
		return false
	}
	return info.Size() == self.size && info.ModTime().Equal(self.mod)
}

func sameExePath(self *exeIdentity, path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return sameExeInfo(self, info)
}

// WatchSelfBinary snapshots this process's executable and points the stable
// guard link at it so the resident painter detects when a plugin reinstall or
// rebuild replaces it.
func (p *Painter) WatchSelfBinary() {
	exe, ok := executablePath()
	if !ok {
		raw, err := os.Executable()
		if err != nil || raw == "" {
			return
		}
		exe = raw
	}
	p.watchSelfBinaryAt(exe)
}

func (p *Painter) watchSelfBinaryAt(path string) {
	real := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		real = resolved
	}
	id := exeIdentity{
		path:      real,
		pluginBin: installedPluginBinary(),
	}
	if info, err := os.Stat(real); err == nil {
		id.size = info.Size()
		id.mod = info.ModTime()
		id.dev, id.ino, _ = fileDevIno(info)
		if isExecutableFile(real) {
			_, _ = SyncGuardLink(real)
		}
	}
	id.stableTarget = resolvedStableGuard()
	p.mu.Lock()
	p.self = &id
	p.mu.Unlock()
}

// RestartTarget returns the replacement executable path chosen when the
// painter's own binary was replaced, or "" on a normal exit.
func (p *Painter) RestartTarget() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restartExe
}

// checkSelfReplaced checks whether this painter's executable was deleted,
// rebuilt, or superseded by a newer plugin install. When a valid replacement
// binary exists, it updates the stable guard symlink, records RestartTarget(),
// closes p.quit, and returns true.
func (p *Painter) checkSelfReplaced() bool {
	p.mu.Lock()
	if p.restartExe != "" {
		p.mu.Unlock()
		return true
	}
	self := p.self
	p.mu.Unlock()
	if self == nil {
		return false
	}

	info, err := os.Stat(self.path)
	pathExec := err == nil && !info.IsDir() && info.Mode().IsRegular() && info.Mode()&0o111 != 0
	procDel := procSelfDeleted()
	selfModified := pathExec && (procDel || !sameExeInfo(self, info))
	selfGone := !pathExec

	var replacement string
	switch {
	case selfModified:
		replacement = self.path
	case selfGone:
		if bin := installedPluginBinary(); bin != "" {
			replacement = bin
		} else if stable := resolvedStableGuard(); stable != "" {
			replacement = stable
		}
	default:
		if bin := installedPluginBinary(); bin != "" && bin != self.pluginBin && !sameExePath(self, bin) {
			replacement = bin
		} else if stable := resolvedStableGuard(); stable != "" && stable != self.stableTarget && !sameExePath(self, stable) {
			replacement = stable
		}
	}
	if replacement == "" {
		return false
	}
	realRep := replacement
	if resolved, err := filepath.EvalSymlinks(replacement); err == nil {
		realRep = resolved
	}
	if !isExecutableFile(realRep) {
		return false
	}
	if !selfGone && !procDel && sameExePath(self, realRep) {
		return false
	}
	_, _ = SyncGuardLink(realRep)

	p.mu.Lock()
	if p.restartExe == "" {
		p.restartExe = realRep
		p.Log.Printf("painter executable replaced (%s → %s) — restarting", self.path, realRep)
	}
	p.mu.Unlock()
	p.quitOnce.Do(func() { close(p.quit) })
	return true
}
