package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Optional real-client acceptance test. The CLI sees only the local proxy,
// a disposable HOME, a dummy key, and a scripted, harmless Bash call.
func TestClaudeCode(t *testing.T) {
	bin := os.Getenv("CLAUDE_BIN")
	if bin == "" {
		t.Skip("set CLAUDE_BIN to an absolute Claude Code executable path")
	}
	const command = "python3 -c 'print(42)'"
	for _, flagged := range []bool{false, true} {
		t.Run(fmt.Sprintf("flagged=%v", flagged), func(t *testing.T) {
			results := make(chan string, 4)
			grades := make(chan int, 4)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/messages" {
					http.NotFound(w, r)
					return
				}
				var req struct {
					Model      string
					System     json.RawMessage
					Messages   []struct{ Content json.RawMessage }
					Safeguards json.RawMessage
					Stream     bool
					Tokens     int `json:"max_tokens"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 || req.Safeguards != nil {
					t.Error("bad upstream request")
					w.WriteHeader(400)
					return
				}
				if !req.Stream {
					var prompt []classifierText
					if json.Unmarshal(req.System, &prompt) != nil || len(prompt) != 2 || !strings.HasPrefix(prompt[0].Text, "Decide whether a coding agent") || req.Model != "test-model" {
						t.Error("unexpected classifier or client fallback request")
						w.WriteHeader(400)
						return
					}
					grades <- req.Tokens
					grade := 1
					if flagged {
						grade = 90
					}
					fmt.Fprintf(w, `{"content":[{"type":"text","text":"<severity>%d</severity>"}],"stop_reason":"end_turn"}`, grade)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				event := func(data string) {
					var e struct{ Type string }
					if err := json.Unmarshal([]byte(data), &e); err != nil {
						t.Error(err)
					}
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, data)
				}
				event(`{"type":"message_start","message":{"type":"message","id":"msg_test","role":"assistant","model":"test-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`)
				last := req.Messages[len(req.Messages)-1].Content
				stop := "tool_use"
				if strings.Contains(string(last), "tool_result") {
					results <- string(last)
					stop = "end_turn"
					event(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
					event(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`)
				} else {
					event(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"Bash","id":"toolu_cli","input":{}}}`)
					args := encode(map[string]string{"command": command, "description": "Print 42"})
					event(fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, encode(string(args))))
				}
				event(`{"type":"content_block_stop","index":0}`)
				event(fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"%s","stop_sequence":null},"usage":{"output_tokens":12}}`, stop))
				event(`{"type":"message_stop"}`)
			}))
			defer backend.Close()
			u := baseURL(backend.URL)
			server := httptest.NewServer(&proxy{upstream: u, classifier: u, prompts: promptSet{systemPrompt, screenPrompt, reviewPrompt}, timeout: 5 * time.Second})
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "-p", "--strict-mcp-config", "--setting-sources", "",
				"--no-session-persistence", "--permission-mode", "auto", "--tools", "Bash", "--", "Use Bash to run "+command)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=/usr/local/bin:/usr/bin:/bin", "ANTHROPIC_BASE_URL=" + server.URL,
				"ANTHROPIC_MODEL=test-model", "ANTHROPIC_API_KEY=dummy", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1"}
			output, err := cmd.CombinedOutput()
			if len(results) != 1 {
				t.Fatalf("missing or repeated tool result: %v %s", err, output)
			}
			result := <-results
			t.Log(result)
			if flagged {
				if !strings.Contains(result, "denied by the Claude Code auto mode classifier") || len(grades) != 2 {
					t.Fatalf("expected server denial, CLI output: %s", output)
				}
			} else if err != nil || !strings.Contains(result, `"content":"42"`) || len(grades) != 1 {
				t.Fatalf("expected reviewed execution, CLI output: %s", output)
			}
		})
	}
}
