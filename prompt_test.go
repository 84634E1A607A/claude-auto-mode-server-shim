package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadPrompts(t *testing.T) {
	d := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path string, want promptSet) {
		t.Helper()
		got, err := loadPrompts(path)
		if err != nil || got != want {
			t.Fatalf("prompt mismatch for %q, err=%v", path, err)
		}
	}
	check("", promptSet{systemPrompt, screenPrompt, reviewPrompt})
	write("system.txt", "my policy")
	check(filepath.Join(d, "system.txt"), promptSet{"my policy", screenPrompt, reviewPrompt})
	if _, err := loadPrompts(d); err == nil {
		t.Fatal("accepted incomplete prompt directory")
	}
	write("screen.txt", "my screen")
	write("review.txt", "my review")
	check(d, promptSet{"my policy", "my screen", "my review"})
	write("review.txt", "   ")
	if _, err := loadPrompts(d); err == nil {
		t.Fatal("accepted blank review")
	}
}

func TestPriorContexts(t *testing.T) {
	const a = `{"tool_use_ids":["a"],"context":{"cwd":"one"}}`
	const b = `{"tool_use_ids":["b","c"],"context":{"cwd":"one"}}`
	const c = `{"tool_use_ids":["d"],"context":{"cwd":"two"}}`
	for _, tt := range []struct{ in, want string }{
		{a + "," + b + "," + c + "," + a, `{"tool_use_ids":["a","b","c"],"context":{"cwd":"one"}},` + c + "," + a},
		{a + "," + b + `,{"tool_use_ids":["x"],"context":{},"extra":1}`, ""},
		{a + "," + b + `,{"tool_use_ids":[null],"context":{}}`, ""},
	} {
		ctx := object{"prior_turn_context": []byte("[" + tt.in + "]")}
		compactPriorTurns(ctx, nil)
		want := tt.want
		if want == "" {
			want = tt.in
		}
		if got := string(ctx["prior_turn_context"]); got != "["+want+"]" {
			t.Fatalf("prior contexts: %s", got)
		}
	}
}

func TestHistoryCacheBoundary(t *testing.T) {
	var messages []map[string]string
	var previous string
	for i := 1; i <= 76; i++ {
		// Each assistant record occupies exactly 1 KiB including the newline.
		line := fmt.Sprintf("%04d", i) + strings.Repeat("x", 1024-4-len("{\"assistant\":\"\"}\n"))
		messages = append(messages, map[string]string{"role": "assistant", "content": line})
		data := transcript(encode(messages), object{})
		history := data.history[0].Text
		if len(history) > 72<<10 || len(history) < min(i, 64)<<10 || !strings.Contains(history, line) {
			t.Fatalf("bad history window at %d: %d bytes", i, len(history))
		}
		if i != 73 && !strings.HasPrefix(history, previous) {
			t.Fatalf("unstable prefix at %d: %d bytes", i, len(history))
		}
		previous = history
	}
}

func TestPriorContextFallback(t *testing.T) {
	for _, ids := range []string{`["a","trimmed"]`, `["a","a"]`} {
		raw := `[{"tool_use_ids":` + ids + `,"context":{"cwd":"one"}}]`
		ctx := object{"prior_turn_context": []byte(raw)}
		const original = `{"Read":{},"id":"a"}`
		records := []historyRecord{{line: original, action: true, id: "a"}}
		compactPriorTurns(ctx, records)
		if records[0].line != original || string(ctx["prior_turn_context"]) != raw {
			t.Fatal("partially rewrote ambiguous prior context")
		}
	}
}

func TestHistoryMovesCacheMarker(t *testing.T) {
	var messages []map[string]any
	var prev transcriptData
	for i := 0; i < 5; i++ {
		id := fmt.Sprint(i)
		messages = append(messages, map[string]any{"role": "assistant", "content": []block{{Type: "tool_use", ID: id, Name: "Read", Input: encode(map[string]string{"path": id})}}})
		ctx := object{"permission_mode": encode("auto"), "live_cwd": encode("/work/" + id)}
		cur := transcript(encode(messages), ctx)
		if len(cur.history) != i+2 || cur.history[i].Cache == nil || cur.history[i+1].Cache != nil {
			t.Fatal("misplaced cache marker")
		}
		if i > 0 && cur.session != prev.session {
			t.Fatal("dynamic facts in session prefix")
		}
		for j := 0; j < i; j++ {
			if cur.history[j].Text != prev.history[j].Text || cur.history[j].Cache != nil {
				t.Fatal("changed history or left stale cache marker")
			}
		}
		prev = cur
	}
}
