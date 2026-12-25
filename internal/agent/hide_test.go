package agent

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/sourceplane/orun/internal/nodes"
)

const canary = "canary-credential-0123456789"

func TestSessionLogHidesWhatTheProcessWasGiven(t *testing.T) {
	h := &Hider{}
	h.Add(canary, "short", "")
	log := NewSessionLog("as_1")
	log.Hide(h)
	var seen []SessionEvent
	log.Observe(func(e SessionEvent) { seen = append(seen, e) })
	given := map[string]any{
		"output": "TOKEN=" + canary + "\nshort",
		"args":   map[string]any{"list": []any{"x " + canary, 5, nil, true}, "names": []string{canary}, "raw": json.RawMessage(`{"k":"` + canary + `"}`)},
	}
	log.Append(nodes.SessionEventToolResult, given, "")
	raw, _ := json.Marshal(seen)
	if strings.Contains(string(raw), canary) || strings.Count(string(raw), "[hidden: credential]") != 4 {
		t.Fatalf("event: %s", raw)
	}
	if !strings.Contains(string(raw), "short") {
		t.Fatal("a short value is a word, not a key")
	}
	if given["output"] != "TOKEN="+canary+"\nshort" {
		t.Fatal("the original payload was changed")
	}
	if raw, _ := json.Marshal(log.pending); strings.Contains(string(raw), canary) {
		t.Fatalf("kept for the sealed log: %s", raw)
	}
}

func TestHiderKeepsEarlierValuesAndIsSafeToShare(t *testing.T) {
	h := &Hider{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); h.Add(canary, "rotated-token-0123456789") }()
		go func() { defer wg.Done(); _ = h.Text("a text long enough to look at " + canary) }()
	}
	wg.Wait()
	if got := h.Text(canary + " rotated-token-0123456789"); got != "[hidden: credential] [hidden: credential]" {
		t.Fatal(got)
	}
	h.Add(canary + "-longer")
	if got := h.Text(canary + "-longer"); got != "[hidden: credential]" {
		t.Fatal(got)
	}
	var none *Hider
	none.Add(canary)
	if none.Text(canary) != canary || none.Payload(nil) != nil {
		t.Fatal("a nil hider hides nothing")
	}
}
