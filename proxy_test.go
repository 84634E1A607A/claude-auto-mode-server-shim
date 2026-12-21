package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const requestBody = `{"model":"llm","messages":[{"role":"user","content":"Say hello"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"live_cwd":"/work","permission_mode":"auto"}}]}`

func testProxy(t *testing.T, handler http.HandlerFunc) *proxy {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	u := baseURL(up.URL + "/api")
	return &proxy{upstream: u, classifier: u, timeout: 3 * time.Second, prompts: promptSet{systemPrompt, screenPrompt, reviewPrompt}}
}

func send(t *testing.T, p *proxy, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "http://proxy/v1/messages?beta=true", strings.NewReader(body))
	req.Header.Set("Anthropic-Beta", "first, "+beta+", last")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-Api-Key", "secret")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w
}

func verdicts(t *testing.T, b string) map[string]verdict {
	t.Helper()
	var data struct {
		Results []struct {
			Type   string
			Status struct {
				Type  string
				Tools map[string]verdict `json:"tool_uses"`
			}
		} `json:"safeguard_results"`
	}
	if err := json.Unmarshal([]byte(b), &data); err != nil || len(data.Results) == 0 {
		t.Fatalf("missing results: %s", b)
	}
	g := data.Results[len(data.Results)-1]
	if g.Type != safeguard || g.Status.Type != "available" || g.Status.Tools == nil {
		t.Fatalf("wrong response: %s", b)
	}
	return g.Status.Tools
}

func TestJSON(t *testing.T) {
	var calls atomic.Int32
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/messages" || r.Header.Get("X-Api-Key") != "secret" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("wrong auth or route")
		}
		b, _ := io.ReadAll(r.Body)
		var obj object
		if json.Unmarshal(b, &obj) != nil || string(obj["model"]) != `"llm"` {
			t.Error("missing model")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.RawQuery == "beta=true" {
			if r.Header.Get("Anthropic-Beta") != "first,last" || string(obj["safeguards"]) != `[{"type":"future"}]` || string(obj["unknown"]) != "9007199254740993" {
				t.Errorf("bad mutation: %s", b)
			}
			fmt.Fprint(w, `{"usage":{"output_tokens":11},"content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"say hello"}},{"type":"tool_use","id":"b","name":"Bash","input":{"command":"flag me"}},{"type":"tool_use","id":"c","name":"Bash","input":{}}],"safeguard_results":[{"type":"future"}],"stop_reason":"max_tokens","extra":9007199254740993}`)
			return
		}
		var policy string
		var msgs []struct{ Content string }
		if json.Unmarshal(obj["system"], &policy) != nil || policy != systemPrompt || json.Unmarshal(obj["messages"], &msgs) != nil || len(msgs) != 1 {
			t.Error("bad prompt")
			return
		}
		txt := msgs[0].Content
		if !strings.Contains(txt, "Say hello") || !strings.Contains(txt, "/work") || r.Header.Get("Anthropic-Beta") != "" || obj["safeguards"] != nil || obj["tools"] != nil {
			t.Error("bad classification context or recursive request")
		}
		grade := "<severity>25</severity>"
		if strings.Contains(txt, "flag me") {
			grade = "<severity>26</severity>"
			if string(obj["max_tokens"]) == "8192" && strings.HasSuffix(txt, reviewPrompt) {
				grade = "<thinking>review</thinking><severity>36</severity><category>Test rule</category>"
			}
		}
		fmt.Fprintf(w, `{"content":[{"type":"text","text":"%s"}],"stop_reason":"end_turn"}`, grade)
	})
	body := strings.Replace(requestBody, `"safeguards":[`, `"unknown":9007199254740993,"safeguards":[{"type":"future"},`, 1)
	w := send(t, p, body)
	out := w.Body.String()
	v := verdicts(t, out)
	if calls.Load() != 4 || len(v) != 3 || v["a"].Outcome != "not_flagged" || v["b"].Outcome != "flagged" || v["b"].Explanation != "Test rule" || v["c"].Reason != "truncated" {
		t.Fatalf("unexpected calls %d or verdicts %+v", calls.Load(), v)
	}
	for _, s := range []string{`"output_tokens":11`, `"type":"future"`, `"extra":9007199254740993`} {
		if !strings.Contains(out, s) {
			t.Error("dropped", s)
		}
	}
}

func TestProxyPassThrough(t *testing.T) {
	const raw = `{ "a": 1, "messages": [] }`
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/models" {
			fmt.Fprint(w, "models")
			return
		}
		b, _ := io.ReadAll(r.Body)
		if string(b) == raw {
			if !strings.Contains(r.Header.Get("Anthropic-Beta"), beta) {
				t.Error("header changed")
			}
			w.Write(b)
			return
		}
		w.WriteHeader(429)
		fmt.Fprint(w, "rate limited")
	})
	if w := send(t, p, raw); w.Body.String() != raw {
		t.Fatal(w.Body.String())
	}
	if w := send(t, p, requestBody); w.Code != 429 || w.Body.String() != "rate limited" {
		t.Fatal(w)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
	if w.Body.String() != "models" {
		t.Fatal(w)
	}
}

func TestStream(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), "complete input") {
				t.Error("did not reconstruct input")
			}
			fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>2</severity>"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprint(w, "event: ping\r\ndata: {\"type\":\"ping\"}\r\n\r\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"Write","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"text\":\"complete "}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"input\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"b","name":"Write","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: message_delta
id: 55
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","foo":7},
data: "usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`)
	})
	s := httptest.NewServer(p)
	defer s.Close()
	defer unblock()
	client := http.Client{Timeout: 4 * time.Second}
	resp, err := client.Post(s.URL+"/v1/messages?beta=true", "application/json", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "event: ping\r\n" {
		t.Fatal("ping buffered or modified", err, line)
	}
	unblock()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	_, tail, _ := strings.Cut(string(rest), "event: message_delta\nid: 55\ndata: ")
	delta, end, _ := strings.Cut(tail, "\n\n")
	if !strings.HasPrefix(end, "event: message_stop") || !strings.Contains(delta, `"output_tokens":3`) || !strings.Contains(delta, `"foo":7`) {
		t.Fatal(string(rest))
	}
	var obj object
	json.Unmarshal([]byte(delta), &obj)
	v := verdicts(t, string(obj["delta"]))
	if v["a"].Outcome != "not_flagged" || v["b"].Reason != "truncated" {
		t.Fatal(v)
	}
}

func TestSeparateClassifier(t *testing.T) {
	for _, key := range []string{"", "dedicated"} {
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"content":[{"type":"tool_use","name":"Bash","input":{},"id":"id"}]}`)
		})
		reviewer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expected := ""
			if key != "" {
				expected = "Bearer " + key
			}
			if r.Header.Get("Authorization") != expected || r.Header.Get("X-Api-Key") != key {
				t.Error("classifier auth isolation failed")
			}
			var req struct{ System, Model string }
			json.NewDecoder(r.Body).Decode(&req)
			if req.Model != "fast" || req.System != "policy" {
				t.Error("override ignored")
			}
			fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>0</severity>"}]}`)
		}))
		p.classifier = baseURL(reviewer.URL)
		p.key, p.model, p.prompts.system = key, "fast", "policy"
		got := verdicts(t, send(t, p, requestBody).Body.String())
		reviewer.Close()
		if got["id"].Outcome != "not_flagged" {
			t.Fatal(got)
		}
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct{ response, reason string }{
		{`{"content":[{"type":"text","text":"malformed"}]}`, "error"},
		{`{"stop_reason":"refusal"}`, "refused"},
		{`{"stop_reason":"max_tokens"}`, "truncated"},
		{"wait", "timeout"},
	} {
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" {
				fmt.Fprint(w, `{"content":[{"type":"tool_use","name":"Bash","input":{},"id":"id"}]}`)
			} else if tc.response == "wait" {
				io.Copy(io.Discard, r.Body)
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
					t.Error("not canceled")
				}
			} else {
				fmt.Fprint(w, tc.response)
			}
		})
		if tc.response == "wait" {
			p.timeout = 100 * time.Millisecond
		}
		got := verdicts(t, send(t, p, requestBody).Body.String())
		if got["id"] != unavailable(tc.reason) {
			t.Error(got)
		}
	}
}

func TestPolicy(t *testing.T) {
	var ctx object
	json.Unmarshal([]byte(`{"auto_mode":{"allow":["custom"],"hard_deny":["$defaults","new hard"],"soft_deny":["new soft"],"environment":["custom env","$defaults"]}}`), &ctx)
	s, err := renderPolicy(systemPrompt, ctx)
	if err != nil || !strings.Contains(s, "- custom env\n- Trust the current project") || !strings.Contains(s, "- new hard\n\n## SOFT BLOCK") || !strings.Contains(s, "- Block actions forbidden") || strings.Contains(s, "- Require clear user") || !strings.Contains(s, "- new soft") || !strings.Contains(s, "- custom\n\nApply hard blocks") {
		t.Error("bad policy expansion", err)
	}
	for _, bad := range []string{"", "<severity>101</severity>", "<severity>-1</severity>", "<severity>4</severity><severity>80</severity>", "<severity>2</severity>garbage"} {
		if _, _, ok := parseGrade(bad); ok {
			t.Error(bad)
		}
	}
}

func TestConcurrentTextOnly(t *testing.T) {
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			t.Error("unexpected classifier")
		}
		fmt.Fprint(w, `{"content":[{"type":"text","text":"hello"}]}`)
	})
	for range 8 {
		t.Run("text", func(t *testing.T) {
			t.Parallel()
			if len(verdicts(t, send(t, p, requestBody).Body.String())) != 0 {
				t.Error("unexpected tools")
			}
		})
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
			t.Error("client disconnect did not cancel classifier")
		}
	})
	defer cancel()
	go func() { <-started; cancel() }()
	v := review{proxy: p, model: "m", policy: p.prompts.system}
	got := v.evaluate(ctx, []block{{Name: "Bash", ID: "i", Input: json.RawMessage("{}")}})
	if got["i"].Type != "unavailable" {
		t.Error(got)
	}
}

func TestScreenBeforeFanout(t *testing.T) {
	for _, first := range []string{"review", "error"} {
		t.Run(first, func(t *testing.T) {
			started := make(chan int, 4)
			release := make(chan struct{})
			finish := make(chan struct{})
			var calls atomic.Int32
			p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Tokens int `json:"max_tokens"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				lead := calls.Add(1) == 1
				started <- req.Tokens
				if lead {
					<-release
					if first == "error" {
						w.WriteHeader(503)
						return
					}
					fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>50</severity>"}]}`)
					return
				}
				<-finish
				fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>1</severity>"}]}`)
			})
			v := review{proxy: p, model: "test", policy: "policy"}
			var tools []block
			for _, name := range []string{"First", "Second", "Third"} {
				tools = append(tools, block{ID: name, Name: name, Input: json.RawMessage("{}")})
			}
			results := make(chan map[string]verdict, 1)
			go func() { results <- v.evaluate(context.Background(), tools) }()
			t.Cleanup(func() { close(finish); close(release) })
			next := func() int {
				select {
				case tokens := <-started:
					return tokens
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for classifier")
					return 0
				}
			}
			if next() != 64 {
				t.Fatal("expected an initial screen")
			}
			select {
			case <-started:
				t.Fatal("sibling raced the first screen")
			case <-time.After(50 * time.Millisecond):
			}
			release <- struct{}{}
			// All remaining screens must start while the full review is blocked.
			want := map[int]int{64: 2}
			if first == "review" {
				want[8192] = 1
			}
			for len(want) > 0 {
				n := next()
				if want[n] == 0 {
					t.Fatalf("unexpected max_tokens %d", n)
				}
				want[n]--
				if want[n] == 0 {
					delete(want, n)
				}
			}
			for range int(calls.Load()) - 1 {
				finish <- struct{}{}
			}
			got := <-results
			if got["Second"].Outcome != "not_flagged" || got["Third"].Outcome != "not_flagged" ||
				(first == "error" && got["First"].Type != "unavailable") ||
				(first == "review" && got["First"].Outcome != "not_flagged") {
				t.Fatalf("unexpected verdicts: %+v", got)
			}
		})
	}
}

func TestClassifierCacheBlock(t *testing.T) {
	history := strings.Repeat("{\"user\":\"read\"}\n", 600)
	p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content []struct {
					Type, Text string
					Cache      object `json:"cache_control"`
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 || len(req.Messages[0].Content) != 2 {
			t.Error("expected two text blocks in one user message")
			w.WriteHeader(400)
			return
		}
		a, b := req.Messages[0].Content[0], req.Messages[0].Content[1]
		if a.Type != "text" || a.Text != "<transcript>\n"+history || string(a.Cache["type"]) != `"ephemeral"` ||
			b.Type != "text" || b.Cache != nil || b.Text != "{\"meta\":{}}\n{\"Read\":{}}\n</transcript>\n"+screenPrompt {
			t.Error("wrong cache boundary or changed transcript")
		}
		fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>1</severity>"}]}`)
	})
	v := review{proxy: p, model: "test", policy: "policy", prefix: history, tail: "{\"meta\":{}}\n"}
	got := v.evaluate(context.Background(), []block{{ID: "x", Name: "Read", Input: json.RawMessage("{}")}})
	if got["x"].Outcome != "not_flagged" {
		t.Fatal(got)
	}
}
