package painter

import (
	"bufio"
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDaemon serves daemon.sock under a fresh CCC_STATE_DIR. answer is what it
// writes after reading the watch line ("" writes nothing, as a daemon without
// the verb); frames follow, then the connection stays open until hang is closed.
func fakeDaemon(t *testing.T, answer string, frames []string, hang chan struct{}) (requests chan string) {
	t.Helper()
	dir := shortTmpDir(t)
	t.Setenv("CCC_STATE_DIR", dir)
	t.Setenv("CCC_CACHE_DIR", t.TempDir())
	ln, err := net.Listen("unix", filepath.Join(dir, "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	requests = make(chan string, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				requests <- strings.TrimSpace(line)
				if answer == "" {
					<-hang
					return
				}
				conn.Write([]byte(answer + "\n"))
				for _, f := range frames {
					conn.Write([]byte(f + "\n"))
				}
				<-hang
			}(conn)
		}
	}()
	return requests
}

func feedPainter(t *testing.T, cfg string) *Painter {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ccc-herdr.star")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return New(path, log.New(os.Stderr, "test ", 0))
}

const labelStar = `
def render(v):
    # COST and CONTEXT_PERCENT named in a comment only
    return dict(tokens = {"id": v.SESSION_ID_SHORT, "name": v.TITLE, "idle": v.IDLE})
`

const costStar = `
def render(v):
    return dict(tokens = {"id": v.SESSION_ID_SHORT, "cost": v.COST})
`

const accept = `{"type":"response","data":{"accepted":true,"all":true,"seats":[]}}`

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFeedAcceptedPausesThePollAndAnEndResumesIt(t *testing.T) {
	hang := make(chan struct{})
	reqs := fakeDaemon(t, accept, []string{`{"type":"seat_change","session_id":"0193f2aa-1111-7222-8333-944455556666","data":{}}`}, hang)
	p := feedPainter(t, labelStar)
	ended := make(chan bool, 1)
	go func() { ended <- p.feedSession(context.Background()) }()
	if got := <-reqs; got != `{"type":"seat_watch","data":{"all":true}}` {
		t.Fatalf("watch line = %q", got)
	}
	waitFor(t, "feed live", p.feed.live.Load)
	close(hang) // the daemon goes
	if served := <-ended; !served {
		t.Fatal("an accepted session reported not served")
	}
	if p.feed.live.Load() {
		t.Fatal("the poll stays paused after the feed ended")
	}
}

func TestFeedSilentDaemonKeepsThePoll(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	fakeDaemon(t, "", nil, hang)
	p := feedPainter(t, labelStar)
	start := time.Now()
	if p.feedSession(context.Background()) {
		t.Fatal("a daemon that wrote no accept was taken as a feed")
	}
	if waited := time.Since(start); waited > 2*feedAckWait {
		t.Fatalf("waited %v for an accept, want about %v", waited, feedAckWait)
	}
	if p.feed.live.Load() {
		t.Fatal("feed live without an accept")
	}
}

func TestFeedRefusedAllWatchKeepsThePoll(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	fakeDaemon(t, `{"type":"response","error":"seat_watch: all is not served here"}`, nil, hang)
	p := feedPainter(t, labelStar)
	if p.feedSession(context.Background()) || p.feed.live.Load() {
		t.Fatal("a refused all-watch was taken as a feed")
	}
}

func TestFeedIsNotUsedForAConfigThatRendersAnUnfedVar(t *testing.T) {
	if p := feedPainter(t, costStar); p.feedServes(p.config()) {
		t.Fatal("a config rendering v.COST would lose cost-only changes on the feed")
	}
	if p := feedPainter(t, labelStar); !p.feedServes(p.config()) {
		t.Fatal("a var named only in a comment kept the feed off")
	}
}
