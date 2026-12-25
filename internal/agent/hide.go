package agent

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

// minHidden is the shortest value a Hider takes: anything shorter could be a
// word, and hiding it would garble the log.
const minHidden = 20

// Hider takes the credentials this process was given out of what the session
// says, before it is logged, relayed or sealed. It knows the exact values, so
// a key needs no shape of its own to be found. A nil Hider hides nothing.
type Hider struct {
	mu       sync.RWMutex
	values   map[string]bool
	replacer *strings.Replacer
}

// Add gives the hider another value, for instance a rotated session token.
// Earlier ones stay hidden.
func (h *Hider) Add(credentials ...string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.values == nil {
		h.values = map[string]bool{}
	}
	for _, v := range credentials {
		if v = strings.TrimSpace(v); len(v) >= minHidden {
			h.values[v] = true
		}
	}
	// The longest first, or a value that begins like another would leave its end.
	values := make([]string, 0, len(h.values))
	for v := range h.values {
		values = append(values, v)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, "[hidden: credential]")
	}
	h.replacer = strings.NewReplacer(pairs...)
}

// Text is s without the values in it.
func (h *Hider) Text(s string) string {
	if h == nil || len(s) < minHidden {
		return s
	}
	h.mu.RLock()
	r := h.replacer
	h.mu.RUnlock()
	if r == nil {
		return s
	}
	return r.Replace(s)
}

// Payload is a copy of an event's payload without the values in its texts, at
// any depth. The original is left as it is: an approval still hands the
// harness its own arguments.
func (h *Hider) Payload(p map[string]any) map[string]any {
	if h == nil || p == nil {
		return p
	}
	return h.value(p).(map[string]any)
}

func (h *Hider) value(v any) any {
	switch t := v.(type) {
	case string:
		return h.Text(t)
	case []byte:
		return []byte(h.Text(string(t)))
	case json.RawMessage:
		return json.RawMessage(h.Text(string(t)))
	case []string:
		out := make([]string, len(t))
		for i := range t {
			out[i] = h.Text(t[i])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = h.value(t[i])
		}
		return out
	case map[string]any:
		if t == nil {
			return v
		}
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[h.Text(k)] = h.value(e)
		}
		return out
	default:
		return v
	}
}
