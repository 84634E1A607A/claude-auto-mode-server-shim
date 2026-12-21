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
		compactPriorTurns(ctx)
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
		prefix, tail := transcript(encode(messages), object{"v": encode(i)})
		history := strings.TrimSuffix(prefix+tail, fmt.Sprintf("{\"meta\":{\"v\":%d}}\n", i))
		if len(history) > 72<<10 || len(history) < min(i, 64)<<10 || !strings.Contains(history, line) {
			t.Fatalf("bad history window at %d: %d bytes", i, len(history))
		}
		if len(prefix)%8192 != 0 || i%8 != 0 && i != 73 && prefix != previous {
			t.Fatalf("unstable prefix at %d: %d bytes", i, len(prefix))
		}
		previous = prefix
	}
}
