package painter

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caoer/ccc-herdr/internal/facts"
)

// The seat feed (ccc-statusd internal/seatfeed): the daemon tells the painter
// which seat's record changed, so the 1 s stat loop over the session caches
// stops while the feed holds (realtime-messaging U58). One all-watch line on
// the daemon socket,
//
//	→ {"type":"seat_watch","data":{"all":true}}
//	← {"type":"response","data":{"accepted":true,"all":true,…}}
//	← {"type":"seat_change","session_id":"<id>","data":{…}}   each change of any seat
//
// A change frame comes when what a pane label renders of the record moves —
// status, hook activity, AUQ, pane, title, profile, model, role — and not on a
// write that moves only cost or context, so a config that renders those keeps
// the poll. A daemon without the verb, or without all-watches (darwin), writes
// no accept: the poll stays. When the connection ends the poll resumes at
// once, runs one pass for what the gap missed, and the feed redials.
const (
	feedAckWait       = 500 * time.Millisecond
	feedDialTimeout   = time.Second
	feedRedialFirst   = 50 * time.Millisecond
	feedRedialCeiling = 30 * time.Second
)

// feedState.live is true while an accepted all-watch connection is open: the
// poll loop skips its stat pass then.
type feedState struct{ live atomic.Bool }

// unfedVars are the label inputs the feed does not carry: a config that
// renders one keeps the stat poll, since a write that moves only it sends no
// frame.
var unfedVars = []string{"COST", "CONTEXT_TOKENS", "CONTEXT_PERCENT"}

func (p *Painter) feedServes(cfg Config) bool {
	for _, v := range unfedVars {
		if cfg.Star != nil {
			if cfg.Star.reads == nil || cfg.Star.reads[v] {
				return false
			}
		} else if configReferencesVar(cfg, v) {
			return false
		}
	}
	return true
}

// daemonSocket is the socket a client of the session's daemon dials: the
// newer of the state-dir socket and the cache-dir one (ccc-statusd
// util.DaemonSocketPath).
func daemonSocket() string {
	state := strings.TrimSpace(os.Getenv("CCC_STATE_DIR"))
	cache := facts.CacheDir()
	if state == "" {
		if c := strings.TrimSpace(os.Getenv("CCC_CACHE_DIR")); c != "" {
			state = filepath.Join(c, "state")
		} else if home := uccHomeDir(); home != "" {
			state = filepath.Join(home, "state", "ccc-statusd")
		}
	}
	stateSock, legacySock := filepath.Join(state, "daemon.sock"), filepath.Join(cache, "daemon.sock")
	li, err := os.Lstat(legacySock)
	if err != nil || state == "" {
		return stateSock
	}
	si, err := os.Lstat(stateSock)
	if err != nil || li.ModTime().After(si.ModTime()) {
		return legacySock
	}
	return stateSock
}

func uccHomeDir() string {
	if h := strings.TrimSpace(os.Getenv("UCC_HOME")); h != "" {
		return h
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "ucc")
	}
	return ""
}

// feedLoop holds the all-watch for the painter's life, redialling with
// backoff; each accepted connection's frames repaint their seats.
func (p *Painter) feedLoop(ctx context.Context) {
	delay := feedRedialFirst
	for {
		if served := p.feedSession(ctx); served {
			delay = feedRedialFirst
		}
		select {
		case <-ctx.Done():
			return
		case <-p.quit:
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, feedRedialCeiling)
	}
}

// feedSession is one connection: true when the daemon accepted the watch.
func (p *Painter) feedSession(ctx context.Context) bool {
	if !p.feedServes(p.config()) {
		return false
	}
	conn, err := net.DialTimeout("unix", daemonSocket(), feedDialTimeout)
	if err != nil {
		return false
	}
	done := make(chan struct{})
	defer close(done)
	go func() { // a quit or a cancel ends the session's blocking read
		select {
		case <-p.quit:
		case <-ctx.Done():
		case <-done:
		}
		conn.Close()
	}()
	if _, err := conn.Write([]byte(`{"type":"seat_watch","data":{"all":true}}` + "\n")); err != nil {
		return false
	}
	dec := json.NewDecoder(bufio.NewReader(conn))
	_ = conn.SetReadDeadline(time.Now().Add(feedAckWait))
	var accept struct {
		Type  string `json:"type"`
		Error string `json:"error"`
		Data  struct {
			Accepted bool `json:"accepted"`
			All      bool `json:"all"`
		} `json:"data"`
	}
	if dec.Decode(&accept) != nil || accept.Type != "response" || accept.Error != "" || !accept.Data.Accepted || !accept.Data.All {
		if accept.Error != "" {
			p.logOnce("feed: daemon refused the all-watch (%s) — polling", accept.Error)
		}
		return false
	}
	_ = conn.SetReadDeadline(time.Time{})
	p.feed.live.Store(true)
	p.Log.Printf("feed: seat feed live — stat poll paused")
	defer func() {
		p.feed.live.Store(false)
		p.Log.Printf("feed: seat feed ended — stat poll resumed")
		p.pollOnce() // what changed while no one listened
	}()
	p.pollOnce() // what changed between the last poll and the accept
	for {
		var f struct {
			Type      string `json:"type"`
			SessionID string `json:"session_id"`
		}
		if err := dec.Decode(&f); err != nil {
			return true
		}
		if f.Type != "seat_change" || f.SessionID == "" || strings.ContainsAny(f.SessionID, `/\.`) {
			continue
		}
		if !p.feedServes(p.config()) {
			return true // a config edit started rendering an unfed var: back to the poll
		}
		p.Repaint(f.SessionID, false)
	}
}

// logOnce logs a refusal reason once per distinct text.
func (p *Painter) logOnce(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if p.feedRefusal == line {
		return
	}
	p.feedRefusal = line
	p.Log.Print(line)
}
