package painter

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caoer/ccc-herdr/internal/facts"
)

// shortTmpDir mints a directory under /tmp — unix socket paths cap at ~104
// bytes on macOS, and t.TempDir() under /var/folders blows past it.
func shortTmpDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ccch")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// stubHerdr accepts connections and answers every request line with one
// canned reply that serves both as a send ack and as a session.snapshot
// (panes p1/p2 live). Received lines land on the channel.
func stubHerdr(t *testing.T) (string, chan string) {
	t.Helper()
	sock, lines, panes := stubHerdrDynamic(t)
	panes.set("p1", "p2")
	return sock, lines
}

// stubPanes is the pane set a dynamic stub answers snapshots with; a test
// changes it between requests to model panes that appear after a sweep.
type stubPanes struct {
	mu  sync.Mutex
	ids []string
	// native is the session herdr's own integration holds per pane.
	native map[string]string
}

func (s *stubPanes) setNative(paneID, sid string) {
	s.mu.Lock()
	if s.native == nil {
		s.native = map[string]string{}
	}
	s.native[paneID] = sid
	s.mu.Unlock()
}

func (s *stubPanes) set(ids ...string) {
	s.mu.Lock()
	s.ids = ids
	s.mu.Unlock()
}

func (s *stubPanes) reply() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	panes := make([]map[string]any, 0, len(s.ids))
	for _, id := range s.ids {
		pane := map[string]any{"pane_id": id}
		if sid := s.native[id]; sid != "" {
			pane["agent_session"] = map[string]string{"source": "herdr:claude", "agent": "claude", "kind": "id", "value": sid}
		}
		panes = append(panes, pane)
	}
	line, _ := json.Marshal(map[string]any{
		"id":     "stub",
		"result": map[string]any{"snapshot": map[string]any{"panes": panes}},
	})
	return append(line, '\n')
}

// stubHerdrDynamic is stubHerdr with a pane set the test controls.
func stubHerdrDynamic(t *testing.T) (string, chan string, *stubPanes) {
	t.Helper()
	sock := filepath.Join(shortTmpDir(t), "herdr.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	lines := make(chan string, 256)
	panes := &stubPanes{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				dec := json.NewDecoder(c)
				for {
					var raw json.RawMessage
					if err := dec.Decode(&raw); err != nil {
						return
					}
					select {
					case lines <- string(raw):
					default:
					}
					if _, err := c.Write(panes.reply()); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return sock, lines, panes
}

// writeClaimant writes a cache the way the daemon does: hook recency for the
// election, and the session's start/end times — end is Go's zero time while
// the session lives, the daemon's literal wire value.
func writeClaimant(t *testing.T, sid, paneID, sock string, lastHook, ended time.Time) {
	t.Helper()
	body := map[string]any{
		"session_id":              sid,
		"herdr_pane_id":           paneID,
		"herdr_socket_path":       sock,
		"last_known_role":         "worker",
		"last_hook_event_time":    lastHook.Format(time.RFC3339Nano),
		"last_session_start_time": lastHook.Add(-time.Minute).Format(time.RFC3339Nano),
		"last_session_end_time":   ended.Format(time.RFC3339Nano),
	}
	data, _ := json.Marshal(body)
	if err := os.WriteFile(filepath.Join(facts.CacheDir(), sid+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// tokenIDs extracts tokens.id from the identity reports on the wire, in
// order; snapshot probes and AUQ reports carry none and are skipped.
func tokenIDs(lines []string) []string {
	var ids []string
	for _, l := range lines {
		if !json.Valid([]byte(l)) {
			continue
		}
		var m struct {
			Params struct {
				Tokens map[string]any `json:"tokens"`
			} `json:"params"`
		}
		_ = json.Unmarshal([]byte(l), &m)
		if id, ok := m.Params.Tokens["id"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func writeSessCache(t *testing.T, sid, paneID, sock string, pending int) {
	t.Helper()
	body := map[string]any{
		"session_id":        sid,
		"custom_title":      "reader",
		"last_known_role":   "worker",
		"launch_profile":    "test-profile",
		"herdr_pane_id":     paneID,
		"herdr_socket_path": sock,
	}
	if pending > 0 {
		body["auq_pending"] = pending
	}
	data, _ := json.Marshal(body)
	if err := os.WriteFile(filepath.Join(facts.CacheDir(), sid+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestPainter(t *testing.T) (*Painter, string, chan string) {
	t.Helper()
	p, sock, lines, panes := newTestPainterDynamic(t)
	panes.set("p1", "p2")
	return p, sock, lines
}

func newTestPainterDynamic(t *testing.T) (*Painter, string, chan string, *stubPanes) {
	t.Helper()
	t.Setenv("CCC_CACHE_DIR", t.TempDir())
	t.Setenv("UCC_HOME", t.TempDir())
	sock, lines, panes := stubHerdrDynamic(t)
	t.Setenv("HERDR_SOCKET_PATH", sock)
	logger := log.New(os.Stderr, "test ", 0)
	return New(filepath.Join(t.TempDir(), "ccc-herdr.toml"), logger), sock, lines, panes
}

func drain(lines chan string) []string {
	var got []string
	for {
		select {
		case l := <-lines:
			got = append(got, l)
		case <-time.After(150 * time.Millisecond):
			return got
		}
	}
}

func TestRepaintSendsThenDedups(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeSessCache(t, "aaaabbbbccccdddd", "p1", sock, 0)

	p.Repaint("aaaabbbbccccdddd", false)
	first := drain(lines)
	if len(first) != 2 {
		t.Fatalf("first repaint: want identity+auq (2 sends), got %d: %v", len(first), first)
	}

	p.Repaint("aaaabbbbccccdddd", false)
	if again := drain(lines); len(again) != 0 {
		t.Fatalf("unchanged repaint must dedup to zero sends, got %v", again)
	}
}

func TestSweepPicksNewestClaimantPerPane(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	// Two sessions claim pane p1; the one with newer hook activity wins.
	old := map[string]any{
		"session_id": "old0000000000000", "herdr_pane_id": "p1", "herdr_socket_path": sock,
		"last_known_role": "worker", "last_hook_event_time": time.Now().Add(-2 * time.Hour).Format(time.RFC3339),
	}
	fresh := map[string]any{
		"session_id": "new0000000000000", "herdr_pane_id": "p1", "herdr_socket_path": sock,
		"last_known_role": "worker", "last_hook_event_time": time.Now().Format(time.RFC3339),
	}
	for sid, body := range map[string]map[string]any{"old0000000000000": old, "new0000000000000": fresh} {
		data, _ := json.Marshal(body)
		if err := os.WriteFile(filepath.Join(facts.CacheDir(), sid+".json"), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A third session bound to a pane the snapshot does not list: never painted.
	writeSessCache(t, "dead000000000000", "p9", sock, 0)

	p.Sweep()
	sent := drain(lines)
	// snapshot request + the winner's identity/auq only
	ids := tokenIDs(sent)
	if len(ids) != 1 || ids[0] != "new00000" {
		t.Fatalf("exactly the newest claimant must paint pane p1, got token ids %v (wire %d lines)", ids, len(sent))
	}
	for _, l := range sent {
		if json.Valid([]byte(l)) && strings.Contains(l, `"pane_id":"p9"`) {
			t.Fatalf("dead pane p9 must not be painted: %s", l)
		}
	}
}

func TestConcurrentSweepAndRepaint(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	// Panes alternate p1/p2 (both live in the stub snapshot) so the sweep's
	// claimant election paints BOTH panes and genuinely contends with the
	// direct Repaint goroutines on the same sessStates.
	for i := 0; i < 6; i++ {
		writeSessCache(t, fmt.Sprintf("sess%d000000000000", i), fmt.Sprintf("p%d", i%2+1), sock, i%2)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if n%2 == 0 {
				p.Sweep()
			} else {
				p.Repaint(fmt.Sprintf("sess%d000000000000", n%6), false)
			}
		}(i)
	}
	wg.Wait()
	drain(lines) // no assertion on counts — this test exists for -race
}

func TestShouldSendBranches(t *testing.T) {
	now := time.Now()
	st := &sessState{hash: "h", sentAt: now, sockDev: 1, sockIno: 2}

	if shouldSend(st, "h", 1, 2, now, time.Hour) {
		t.Fatal("unchanged content + socket + fresh lease must not send")
	}
	if !shouldSend(st, "changed", 1, 2, now, time.Hour) {
		t.Fatal("content change must send")
	}
	if !shouldSend(st, "h", 1, 3, now, time.Hour) {
		t.Fatal("socket inode move (herdr restart) must send")
	}
	if !shouldSend(st, "h", 1, 2, now.Add(31*time.Minute), time.Hour) {
		t.Fatal("past the ttl/2 horizon must renew")
	}
	if shouldSend(st, "h", 1, 2, now.Add(45*time.Minute), 0) {
		t.Fatal("ttl 0 must never renew on time alone")
	}
	// horizon cap: ttl 24h → horizon clamps to 1h, not 12h
	if !shouldSend(st, "h", 1, 2, now.Add(61*time.Minute), 24*time.Hour) {
		t.Fatal("refresh horizon must cap at 1h")
	}
}

func TestPaintAUQStateMachine(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	cfg := p.config()
	st := &sessState{lastPending: -1}
	cache := facts.Cache{SessionID: "s", HerdrPaneID: "p1", HerdrSocketPath: sock, AUQPending: 0}

	p.paintAUQ(st, cfg, cache, false)
	if got := drain(lines); len(got) != 1 || !strings.Contains(got[0], "clear_state_labels") {
		t.Fatalf("takeover (lastPending=-1, pending=0) must send one clear, got %v", got)
	}

	p.paintAUQ(st, cfg, cache, false)
	if got := drain(lines); len(got) != 0 {
		t.Fatalf("no edge, no renew — no send, got %v", got)
	}

	cache.AUQPending = 2
	p.paintAUQ(st, cfg, cache, false)
	if got := drain(lines); len(got) != 1 || !strings.Contains(got[0], `"blocked":"AUQ"`) {
		t.Fatalf("pending edge must paint the label, got %v", got)
	}

	// Send failure must still advance state — a dead pane retries at
	// renewal cadence, never per cache write.
	cacheDead := cache
	cacheDead.HerdrSocketPath = filepath.Join(shortTmpDir(t), "gone.sock")
	cacheDead.AUQPending = 3
	p.paintAUQ(st, cfg, cacheDead, false)
	if st.lastPending != 3 {
		t.Fatalf("failed send must advance lastPending, got %d", st.lastPending)
	}
	p.paintAUQ(st, cfg, cacheDead, false)
	if got := drain(lines); len(got) != 0 {
		t.Fatalf("failed edge must not resend before renewal window, got %v", got)
	}
}

func TestIdentityFailureBrakeReleasesOnSocketMove(t *testing.T) {
	p, _, _ := newTestPainter(t)
	cfg := p.config()
	deadSock := filepath.Join(shortTmpDir(t), "dead.sock")
	// A path that stats but refuses connections: SocketIdentity succeeds,
	// dial fails — the C2 scenario (herdr crashed, socket file left behind).
	if err := os.WriteFile(deadSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	st := &sessState{lastPending: -1}
	cache := facts.Cache{SessionID: "s", HerdrPaneID: "p1", HerdrSocketPath: deadSock}
	vars := map[string]string{"SESSION_ID_SHORT": "s", "CCC_SESSION": "x", "ROLE": "worker", "NAME": "n", "TITLE": "n", "PROFILE": "pr", "PROFILE_IF_UNNAMED": ""}

	p.paintIdentity(st, cfg, cache, vars, false)
	if st.failedHash == "" {
		t.Fatal("refused dial must record the failure brake")
	}
	brake := st.failedHash

	// herdr "restarts": same path, new inode, live listener this time.
	os.Remove(deadSock)
	sock2, lines := stubHerdr(t)
	_ = sock2
	// Re-listen at the ORIGINAL path so the cache stays valid.
	ln2, err := net.Listen("unix", deadSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	go func() {
		for {
			c, err := ln2.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 65536)
				for {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					select {
					case lines <- string(buf[:n]):
					default:
					}
					conn.Write([]byte(`{"id":"ok","result":{}}` + "\n"))
				}
			}(c)
		}
	}()

	p.paintIdentity(st, cfg, cache, vars, false)
	if st.failedHash == brake && st.hash == "" {
		t.Fatal("failure brake must release when the socket inode moves (herdr restart)")
	}
	if got := drain(lines); len(got) == 0 {
		t.Fatal("post-restart repaint must reach the wire")
	}
}

func TestCacheDirCleansTrailingSlash(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CCC_CACHE_DIR", dir+string(os.PathSeparator))
	if got := facts.CacheDir(); got != dir {
		t.Fatalf("CacheDir must clean trailing separators: %q", got)
	}
}

func TestIdentityBrakeHoldsThenCoolsDown(t *testing.T) {
	p, _, _ := newTestPainter(t)
	cfg := p.config()
	deadSock := filepath.Join(shortTmpDir(t), "dead.sock")
	if err := os.WriteFile(deadSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st := &sessState{lastPending: -1}
	cache := facts.Cache{SessionID: "s", HerdrPaneID: "p1", HerdrSocketPath: deadSock}
	vars := map[string]string{"SESSION_ID_SHORT": "s", "CCC_SESSION": "x", "ROLE": "worker", "NAME": "n", "TITLE": "n", "PROFILE": "pr", "PROFILE_IF_UNNAMED": ""}

	p.paintIdentity(st, cfg, cache, vars, false)
	if st.failedHash == "" {
		t.Fatal("failure must arm the brake")
	}
	firstFail := st.failedAt

	// Within the cooldown the brake holds: no state change on a repeat.
	p.paintIdentity(st, cfg, cache, vars, false)
	if st.failedAt != firstFail {
		t.Fatal("braked repeat must not re-attempt inside the cooldown")
	}

	// Past the cooldown the brake releases and the send is re-attempted
	// (still failing here — failedAt advances, proving the wire attempt).
	st.failedAt = time.Now().Add(-failureRetryCooldown - time.Second)
	p.paintIdentity(st, cfg, cache, vars, false)
	if !st.failedAt.After(firstFail) {
		t.Fatal("expired cooldown must re-attempt the send")
	}
}

func TestPaintAUQLeaseZeroRetriesFailedEdge(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	cfg := p.config()
	cfg.AUQLease = 0
	st := &sessState{lastPending: 0} // settled painter state, question arrives
	dead := filepath.Join(shortTmpDir(t), "gone.sock")
	cache := facts.Cache{SessionID: "s", HerdrPaneID: "p1", HerdrSocketPath: dead, AUQPending: 1}

	p.paintAUQ(st, cfg, cache, false)
	if st.lastPending != 0 {
		t.Fatal("lease=0: failed edge must stay armed (no TTL self-heal exists)")
	}

	// The pane comes back at the same path: the next cache write retries.
	cache.HerdrSocketPath = sock
	p.paintAUQ(st, cfg, cache, false)
	if st.lastPending != 1 {
		t.Fatal("retry after recovery must advance state")
	}
	if got := drain(lines); len(got) != 1 || !strings.Contains(got[0], `"blocked"`) {
		t.Fatalf("retried edge must reach the wire, got %v", got)
	}
}

func TestSweepBoundedAgainstWedgedHerdr(t *testing.T) {
	p, _, _ := newTestPainter(t)
	// A herdr that accepts and never answers: the snapshot call must hit its
	// deadline instead of latching the sweep guard forever.
	wedged := filepath.Join(shortTmpDir(t), "wedged.sock")
	ln, err := net.Listen("unix", wedged)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c // hold open, never reply
		}
	}()
	t.Setenv("HERDR_SOCKET_PATH", wedged)

	done := make(chan struct{})
	go func() {
		p.Sweep()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sweep must be bounded against a wedged herdr")
	}
	p.sweepMu.Lock()
	stuck := p.sweeping
	p.sweepMu.Unlock()
	if stuck {
		t.Fatal("sweep guard must release")
	}
}

// One painter serves every herdr session on the host, so each binding must be
// judged by ITS OWN server: asking only $HERDR_SOCKET_PATH sent every other
// server's stale bindings and collected `pane_not_found`.
func TestLivenessVetoAsksEachPanesOwnSocket(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	otherSock, otherLines := stubHerdr(t)
	writeSessCache(t, "otherlive00000000", "p1", otherSock, 0) // live there → paints
	writeSessCache(t, "otherdead00000000", "p9", otherSock, 0) // gone there → vetoed
	writeSessCache(t, "sameherdr00000000", "p9", sock, 0)      // gone here  → vetoed

	p.Sweep()
	if reports := metadataReports(drain(lines)); len(reports) != 0 {
		t.Fatalf("pane gone on the probed socket must be vetoed, sent %d report(s)", len(reports))
	}
	reports := metadataReports(drain(otherLines))
	if len(reports) == 0 {
		t.Fatal("a live pane on another herdr socket must paint")
	}
	for _, line := range reports {
		if strings.Contains(line, `"p9"`) {
			t.Fatalf("pane gone on its own socket must be vetoed, got %s", line)
		}
	}
}

// metadataReports keeps the paint traffic and drops the snapshot probes.
func metadataReports(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, "pane.report_metadata") {
			out = append(out, l)
		}
	}
	return out
}

func TestClaimantElectionScopedToSocket(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	// Two LIVE sessions on different herdr instances sharing pane id p1
	// (pane ids are per-instance) — both must paint; keying the election on
	// pane id alone would silently drop one.
	otherSock, otherLines := stubHerdr(t)
	writeSessCache(t, "instancea00000000", "p1", sock, 0)
	writeSessCache(t, "instanceb00000000", "p1", otherSock, 0)

	p.Sweep()
	if got := drain(lines); len(got) < 2 { // snapshot probe + at least identity
		t.Fatalf("probed-socket session must paint, got %d lines", len(got))
	}
	if got := drain(otherLines); len(got) == 0 {
		t.Fatal("second instance's claimant must paint too — election must key on (socket, pane)")
	}
}

// The painter outlives the session that launched it by design, but once every
// herdr on the host is gone it is a resident with nothing to paint, holding
// the flock and invisible to `herdr session list`. It must retire itself —
// and not on the first miss, or a herdr restart would kill the fleet's
// painter.
func TestPainterRetiresWhenEveryHerdrIsGone(t *testing.T) {
	p, sock, _ := newTestPainter(t)
	writeSessCache(t, "bounddead0000000", "p1", sock, 0)
	p.Sweep() // herdr up: no retirement pressure

	os.Remove(sock) // every bound socket now unreachable
	for i := 0; i < deadSweepsBeforeRetire-1; i++ {
		p.Sweep()
		select {
		case <-p.quit:
			t.Fatalf("retired after %d quiet sweep(s) — a herdr restart must not kill the painter", i+1)
		default:
		}
	}
	p.Sweep()
	select {
	case <-p.quit:
	default:
		t.Fatal("every bound socket unreachable for the full threshold must retire the painter")
	}
}

// Zero bindings is not zero herdrs: a fresh host whose hooks have not fired
// yet would otherwise retire its painter seconds after the startup hook.
func TestNoBindingsNeverRetires(t *testing.T) {
	p, _, _ := newTestPainter(t)
	for i := 0; i < deadSweepsBeforeRetire+2; i++ {
		p.Sweep()
	}
	select {
	case <-p.quit:
		t.Fatal("an empty cache must never retire the painter")
	default:
	}
}

// An upgrade must be able to name the painter it replaces even when the lock
// carries no pid — the incumbents that most need replacing are exactly the
// ones from builds before pid-stamping. lsof is absent on minimal hosts, so
// /proc is the tier that has to work there.
func TestProcLockHolderNamesTheHolder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/fd is Linux-only; lsof covers macOS")
	}
	t.Setenv("CCC_CACHE_DIR", t.TempDir())
	release, free := AcquireSingleton()
	if !free {
		t.Fatal("fresh cache dir must yield a free lock")
	}
	defer release()
	// PainterProcesses only lists `ccc-herdr painter run`; the test binary is
	// not one, so seed the scan with this process to exercise the fd walk.
	if got := procLockHolderFor([]int{os.Getpid()}); got != os.Getpid() {
		t.Fatalf("holder of %s must be found via /proc, got %d", LockPath(), got)
	}
}

// A pane split after the last sweep is absent from that sweep's liveness set
// by construction, so the event path must ask the server before calling it
// dead — or every fresh seat's first label waits for the next sweep (measured
// on zmax: label at the :13 sweep, 11 s after SessionStart, up to 60 s).
func TestFreshPanePaintsWithoutWaitingForSweep(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	panes.set("p1")
	writeSessCache(t, "seated0000000000", "p1", sock, 0)
	p.Sweep() // liveness set is now {p1}
	drain(lines)

	panes.set("p1", "p3") // split after the sweep
	writeSessCache(t, "fresh00000000000", "p3", sock, 0)
	p.Repaint("fresh00000000000", false)
	if ids := tokenIDs(drain(lines)); len(ids) != 1 || ids[0] != "fresh000" {
		t.Fatalf("a pane newer than the sweep snapshot must paint on its first cache write, got %v", ids)
	}

	// A pane the server does not know stays vetoed after the re-probe.
	writeSessCache(t, "gone000000000000", "p9", sock, 0)
	p.Repaint("gone000000000000", false)
	if ids := tokenIDs(drain(lines)); len(ids) != 0 {
		t.Fatalf("a pane absent from a fresh snapshot must stay vetoed, got %v", ids)
	}
}

// The daemon rewrites every cache on restart and on each SessionEnd; an ended
// session's write must never carry its id onto the pane — usage probes ending
// within a second were relabelling their launcher's pane every ten minutes.
func TestEndedSessionNeverPaints(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeClaimant(t, "ended00000000000", "p1", sock, time.Now(), time.Now())

	p.Repaint("ended00000000000", false)
	if got := metadataReports(drain(lines)); len(got) != 0 {
		t.Fatalf("an ended session must not paint, sent %v", got)
	}
	// `ccc-herdr paint` with no id forces EVERY session — ended ones included.
	p.Repaint("ended00000000000", true)
	if got := metadataReports(drain(lines)); len(got) != 0 {
		t.Fatalf("an ended session must not paint even under force, sent %v", got)
	}
}

func TestSweepElectionSkipsEndedClaimants(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeClaimant(t, "live000000000000", "p1", sock, time.Now().Add(-time.Hour), time.Time{})
	writeClaimant(t, "ended00000000000", "p1", sock, time.Now(), time.Now()) // newest, but over

	p.Sweep()
	if ids := tokenIDs(drain(lines)); len(ids) != 1 || ids[0] != "live0000" {
		t.Fatalf("the newest LIVE claimant must paint the pane, got %v", ids)
	}
}

// Dedup is per session, so a pane relabelled by another claimant used to stay
// wrong until the rightful seat's own content changed — its hash still matched
// what IT last sent. What matters is who painted the PANE last.
func TestRelabelledPaneIsRetakenOnTheOccupantsNextWrite(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeSessCache(t, "occupant00000000", "p1", sock, 0)
	writeSessCache(t, "intruder00000000", "p1", sock, 0)
	p.Repaint("occupant00000000", false)
	p.Repaint("intruder00000000", false)
	drain(lines)

	p.Repaint("occupant00000000", false) // content unchanged since its last send
	if ids := tokenIDs(drain(lines)); len(ids) != 1 || ids[0] != "occupant" {
		t.Fatalf("the occupant's next write must retake the pane, got %v", ids)
	}
	p.Repaint("occupant00000000", false)
	if ids := tokenIDs(drain(lines)); len(ids) != 0 {
		t.Fatalf("holding the pane with unchanged content must still dedup, got %v", ids)
	}
}

// The intruder's own SessionEnd is the moment to hand the pane back: the live
// claimant is re-elected and repainted then, not at its next content change.
func TestEndedIntruderHandsThePaneBack(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeClaimant(t, "occupant00000000", "p1", sock, time.Now().Add(-time.Minute), time.Time{})
	writeClaimant(t, "intruder00000000", "p1", sock, time.Now(), time.Time{})
	p.Repaint("occupant00000000", false)
	p.Repaint("intruder00000000", false)
	drain(lines)

	writeClaimant(t, "intruder00000000", "p1", sock, time.Now(), time.Now()) // its SessionEnd
	p.Repaint("intruder00000000", false)
	if ids := tokenIDs(drain(lines)); len(ids) != 1 || ids[0] != "occupant" {
		t.Fatalf("the ended intruder's write must repaint the live occupant, got %v", ids)
	}
}

// The cache dir is polled, not watched: a bound session's write paints on the
// next tick, an unchanged cache sends nothing, and a cache created after the
// last listing is discovered and painted within one tick.
func TestPollPaintsChangedAndNewCaches(t *testing.T) {
	p, sock, lines := newTestPainter(t)
	writeSessCache(t, "polled0000000000", "p1", sock, 0)
	p.Sweep()
	p.pollOnce() // first listing: records names, paints nothing new
	drain(lines)

	p.pollOnce()
	if got := metadataReports(drain(lines)); len(got) != 0 {
		t.Fatalf("an unchanged cache must not repaint, sent %v", got)
	}

	writeSessCache(t, "polled0000000000", "p1", sock, 2) // AUQ edge, new size
	p.pollOnce()
	if got := metadataReports(drain(lines)); len(got) == 0 {
		t.Fatal("a changed bound cache must repaint on the next poll")
	}

	writeSessCache(t, "newseat000000000", "p2", sock, 0)
	p.pollOnce()
	if ids := tokenIDs(drain(lines)); len(ids) != 1 || ids[0] != "newseat0" {
		t.Fatalf("a cache created after the last listing must paint on the next poll, got %v", ids)
	}
}

// session-map.json shares the cache dir and names no session.
func TestSessionMapIsNotASession(t *testing.T) {
	p, sock, _ := newTestPainter(t)
	writeSessCache(t, "seat000000000000", "p1", sock, 0)
	if err := os.WriteFile(filepath.Join(facts.CacheDir(), "session-map.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	p.Sweep()
	p.pollMu.Lock()
	_, listed := p.polled["session-map"]
	p.pollMu.Unlock()
	if listed {
		t.Fatal("session-map.json must not be polled as a session")
	}
}

// testGuard is the ccc-herdr path resume reports name under withLauncher.
var testGuard = "/test/bin/ccc-herdr"

// withLauncher installs the ucc launcher resume reports name, pins the guard
// to an existing executable file in a temp dir, and returns the launcher's
// path; without it the painter reports no resume (a host without ucc).
func withLauncher(t *testing.T) string {
	t.Helper()
	guardFile := filepath.Join(t.TempDir(), "ccc-herdr")
	if err := os.WriteFile(guardFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldGuard, oldTestGuard := resumeGuard, testGuard
	testGuard = guardFile
	resumeGuard = func() string { return guardFile }
	t.Cleanup(func() {
		resumeGuard = oldGuard
		testGuard = oldTestGuard
	})
	path := filepath.Join(facts.UCCHome(), "bin", "ucc-auto")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// resumeArgv is the wire form of a resume report for sid through launcher.
func resumeArgv(launcher, sid string) string {
	return "command " + testGuard + " resume " + sid + " " + launcher
}

// resumeWire lists the resume reports (argv) and releases ("release") on the
// wire, in order, as "<pane> <argv or release>".
func resumeWire(lines []string) []string {
	var out []string
	for _, l := range lines {
		var m struct {
			Method string `json:"method"`
			Params struct {
				PaneID     string   `json:"pane_id"`
				Source     string   `json:"source"`
				ResumeArgv []string `json:"resume_argv"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(l), &m) != nil || m.Params.Source != SourceResume {
			continue
		}
		switch m.Method {
		case "pane.report_agent_session":
			out = append(out, m.Params.PaneID+" "+strings.Join(m.Params.ResumeArgv, " "))
		case "pane.release_agent":
			out = append(out, m.Params.PaneID+" release")
		}
	}
	return out
}

// A /background fork or a child `claude -p` inherits the seat's pane env and
// binds the pane with newer hook activity. herdr keeps the seat's id (it
// refuses a startup report over a held one), so the seat keeps the resume.
func TestResumeNamesHerdrsSeatOverANewerFork(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	launcher := withLauncher(t)
	panes.set("p1")
	panes.setNative("p1", "seat000000000000")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-time.Minute), time.Time{})
	writeClaimant(t, "fork000000000000", "p1", sock, time.Now(), time.Time{})

	p.Sweep()
	want := []string{"p1 " + resumeArgv(launcher, "seat000000000000")}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("resume must name herdr's seat, not the newer fork: got %v, want %v", got, want)
	}
}

// herdr's id is dead when a second seat started while yazi held the pane's
// foreground: herdr never saw the first exit and refused the second startup.
// The live seat gets the resume, by the absolute launcher.
func TestResumeFollowsTheLiveSeatWhenHerdrsIdIsDead(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	launcher := withLauncher(t)
	panes.set("p1")
	panes.setNative("p1", "first00000000000")
	writeClaimant(t, "first00000000000", "p1", sock, time.Now().Add(-time.Minute), time.Now().Add(-time.Minute))
	writeClaimant(t, "second0000000000", "p1", sock, time.Now(), time.Time{})

	p.Sweep()
	want := []string{"p1 " + resumeArgv(launcher, "second0000000000")}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("resume must name the live second seat: got %v, want %v", got, want)
	}
	p.Sweep()
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("an accepted resume must dedup, sent %v", got)
	}
}

// A cache whose process died without a SessionEnd stays "live". When herdr's
// own session in the pane ended, such a claimant — silent since before that
// session started — is not the pane's seat, and herdr's id no ccc cache knows
// is not ours to override: neither pane gets a command.
func TestResumeIgnoresClaimantsThatCannotBeTheSeat(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	withLauncher(t)
	panes.set("p1", "p2")
	panes.setNative("p1", "later00000000000")
	writeClaimant(t, "later00000000000", "p1", sock, time.Now().Add(-5*time.Minute), time.Now().Add(-4*time.Minute))
	writeClaimant(t, "crashed000000000", "p1", sock, time.Now().Add(-time.Hour), time.Time{})
	panes.setNative("p2", "vanilla000000000") // a claude ccc never saw
	writeClaimant(t, "stale00000000000", "p2", sock, time.Now().Add(-time.Hour), time.Time{})

	p.Sweep()
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("neither pane has a seat of ours to resume, sent %v", got)
	}

	// A command reported before herdr's session began is taken back.
	p.mu.Lock()
	p.resume[paneKey{sock, "p1"}] = resumeHold{sid: "crashed000000000"}
	p.mu.Unlock()
	p.Sweep()
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != "p1 release" {
		t.Fatalf("the rejected claimant's command must be released, got %v", got)
	}
}

// A seat that ended leaves its pane with no resume of ours: after the grace
// (a reboot kills seats and herdr together, and a release must not beat
// herdr's last save) the command is released once, and later sweeps report
// nothing for the pane.
func TestEndedSeatReleasesItsResume(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	withLauncher(t)
	panes.set("p1")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-2*time.Minute), time.Time{})
	p.Sweep()
	drain(lines)

	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-2*time.Minute), time.Now()) // its SessionEnd
	p.Repaint("seat000000000000", false)
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("a seat that just ended keeps its command through the grace, sent %v", got)
	}
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-2*time.Minute), time.Now().Add(-time.Minute))
	p.Sweep()
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != "p1 release" {
		t.Fatalf("the ended seat's pane must be released once, got %v", got)
	}
	p.Sweep()
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("a pane whose seat ended must report nothing, sent %v", got)
	}
}

// A seat that exits and is relaunched with the same id in its pane: herdr
// dropped the plan when the first process exited to the shell, so the new
// start re-reports the command at once, not at the next resumeRenew.
func TestRelaunchedSeatReReportsItsResume(t *testing.T) {
	p, sock, lines, panes := newTestPainterDynamic(t)
	launcher := withLauncher(t)
	panes.set("p1")
	panes.setNative("p1", "seat000000000000")
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-5*time.Minute), time.Time{})
	p.Sweep()
	drain(lines)

	exit := time.Now().Add(-10 * time.Second) // /exit, inside the release grace
	writeClaimant(t, "seat000000000000", "p1", sock, time.Now().Add(-5*time.Minute), exit)
	p.Repaint("seat000000000000", false)
	drain(lines)

	// The relaunch: SessionStart (lastHook - 1m) five seconds after the exit.
	writeClaimant(t, "seat000000000000", "p1", sock, exit.Add(time.Minute+5*time.Second), exit)
	p.Repaint("seat000000000000", false)
	want := []string{"p1 " + resumeArgv(launcher, "seat000000000000")}
	if got := resumeWire(drain(lines)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("a relaunched seat must re-report its resume at once: got %v, want %v", got, want)
	}
	p.Sweep()
	if got := resumeWire(drain(lines)); len(got) != 0 {
		t.Fatalf("the re-reported resume must dedup, sent %v", got)
	}
}
