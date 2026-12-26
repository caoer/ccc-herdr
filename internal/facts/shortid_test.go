package facts

import (
	"os"
	"path/filepath"
	"testing"
)

// Two codex sessions born in the same 65 s share their first 8 hex; the
// daemon takes a pane whose `id` token is that prefix for another agent's.
const (
	v7A = "01a2b00c-d76f-7053-bd5a-6004f7cb870b"
	v7B = "01a2b00c-ffff-7053-bd5a-600411112222"
	v4  = "ad3009b4-1111-4222-8333-444455556666"
)

func TestShortIDOfVarsIsTheDaemons(t *testing.T) {
	for id, want := range map[string]string{v7A: "f7cb870b", v7B: "11112222", v4: "ad3009b4", "ad3009b4": "ad3009b4", "abc": "abc", "": ""} {
		if got := Vars(id, Cache{}, MapEntry{})["SESSION_ID_SHORT"]; got != want {
			t.Errorf("SESSION_ID_SHORT of %q = %q, want %q", id, got, want)
		}
	}
}

// The jump list joins a pane's `id` token to its cache by this key.
func TestLiveByShortKeysAsThePainterLabels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("UCC_HOME", home)
	dir := CacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{v7A, v7B, v4} {
		if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(`{"session_id":"`+id+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	live := LiveByShort()
	for _, id := range []string{v7A, v7B, v4} {
		if c, ok := live[Vars(id, Cache{}, MapEntry{})["SESSION_ID_SHORT"]]; !ok || c.SessionID != id {
			t.Errorf("no cache under the label of %s: got %+v", id, c)
		}
	}
	if len(live) != 3 {
		t.Errorf("%d live sessions, want 3", len(live))
	}
}
