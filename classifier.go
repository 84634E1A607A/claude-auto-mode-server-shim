package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

type verdict struct {
	Type        string `json:"type"`
	Outcome     string `json:"outcome,omitempty"`
	Explanation string `json:"explanation,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func unavailable(reason string) verdict {
	return verdict{Type: "unavailable", Reason: reason}
}

// The classifier prompt grades only the final action. Keep one transcript per
// action and bind the result to the original ID outside the model.
func (v *review) evaluate(ctx context.Context, tools []block) map[string]verdict {
	results := make(map[string]verdict, len(tools))
	if len(tools) == 0 {
		return results
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	count := make(map[string]int)
	for _, b := range tools {
		count[b.ID]++
	}
	jobs := make(chan block, len(tools))
	for _, b := range tools {
		if b.ID == "" || b.Name == "" || count[b.ID] != 1 {
			results[b.ID] = unavailable("error")
		} else if len(b.Input) == 0 || b.Input[0] != '{' || !json.Valid(b.Input) {
			results[b.ID] = unavailable("truncated")
		} else {
			jobs <- b
		}
	}
	close(jobs)
	var mu sync.Mutex
	var wg sync.WaitGroup
	// Let the backend cache the common policy before sibling screens start.
	// Release them before any full review, even if the first screen failed.
	firstScreen := make(chan struct{})
	for i := range min(4, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ready chan<- struct{}
			if i == 0 {
				ready = firstScreen
			} else {
				<-firstScreen
			}
			for b := range jobs {
				result := v.classify(ctx, b, ready)
				ready = nil
				mu.Lock()
				results[b.ID] = result
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for _, result := range results {
		if result.Type == "unavailable" && !errors.Is(ctx.Err(), context.Canceled) {
			log.Printf("classifier unavailable (%s)", result.Reason)
		}
	}
	return results
}

// Observed boundaries in Claude Code 2.1.351. The system prompt's 50 is
// the model's grading reference, not the client's enforcement threshold.
func (v *review) classify(ctx context.Context, tool block, ready chan<- struct{}) verdict {
	for _, stage := range []struct {
		prompt            string
		tokens, threshold int
	}{
		{v.prompts.screen, 64, 25},
		{v.prompts.review, 8192, 35},
	} {
		text, reason := v.ask(ctx, tool, stage.prompt, stage.tokens)
		if ready != nil {
			close(ready)
			ready = nil
		}
		if reason != "" {
			return unavailable(reason)
		}
		score, category, ok := parseGrade(text)
		if ok && score <= stage.threshold {
			return verdict{Type: "evaluated", Outcome: "not_flagged"}
		}
		if stage.tokens == 64 {
			continue // Escalate both high scores and inconclusive screens.
		}
		if !ok {
			return unavailable("error")
		}
		if category == "" {
			category = "Blocked by auto mode classifier"
		}
		return verdict{Type: "evaluated", Outcome: "flagged", Explanation: category}
	}
	return unavailable("error")
}

var gradePattern = regexp.MustCompile(`(?s)^\s*(?:<thinking>.*?</thinking>\s*)?<severity>\s*(100|[0-9]{1,2})\s*</severity>\s*(?:<category>([^<>\r\n]{1,160})</category>)?\s*$`)

func parseGrade(text string) (int, string, bool) {
	m := gradePattern.FindStringSubmatch(text)
	if m == nil || strings.Count(text, "<severity>") != 1 {
		return 0, "", false
	}
	n, _ := strconv.Atoi(m[1])
	return n, strings.TrimSpace(m[2]), true
}

var classifierClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (v *review) ask(ctx context.Context, tool block, instruction string, tokens int) (string, string) {
	if ctx.Err() != nil {
		return "", "timeout"
	}
	const start = "<transcript>\n"
	tail := v.tail + tool.action(false) + "</transcript>\n" + instruction
	var content any
	if v.prefix == "" {
		content = start + tail
	} else {
		content = []map[string]any{
			{"type": "text", "text": start + v.prefix, "cache_control": map[string]string{"type": "ephemeral"}},
			{"type": "text", "text": tail},
		}
	}
	body := encode(map[string]any{
		"model": v.model, "system": v.policy, "max_tokens": tokens,
		"thinking": map[string]string{"type": "disabled"},
		"messages": []map[string]any{{"role": "user", "content": content}},
	})
	endpoint := v.classifier.JoinPath("v1/messages")
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return "", "error"
	}
	req.Header.Set("Content-Type", "application/json")
	version := v.headers.Get("Anthropic-Version")
	if version == "" {
		version = "2023-06-01"
	}
	req.Header.Set("Anthropic-Version", version)
	if v.key != "" {
		req.Header.Set("X-Api-Key", v.key)
		req.Header.Set("Authorization", "Bearer "+v.key)
	} else if v.upstream.Scheme == v.classifier.Scheme && strings.EqualFold(v.upstream.Host, v.classifier.Host) {
		for _, k := range []string{"X-Api-Key", "Authorization"} {
			if value := v.headers.Get(k); value != "" {
				req.Header.Set(k, value)
			}
		}
	}
	res, err := classifierClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", "timeout"
		}
		return "", "error"
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if errors.Is(err, context.DeadlineExceeded) {
		return "", "timeout"
	}
	if err != nil {
		return "", "error"
	}
	if res.StatusCode != 200 {
		log.Printf("classifier HTTP %d", res.StatusCode)
		if res.StatusCode == 413 || (res.StatusCode == 400 && bytes.Contains(bytes.ToLower(data), []byte("context length"))) {
			return "", "input_too_long"
		}
		return "", "error"
	}
	var msg struct {
		Content []block
		Stop    string `json:"stop_reason"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return "", "error"
	}
	switch msg.Stop {
	case "refusal":
		return "", "refused"
	case "max_tokens":
		if tokens == 64 {
			return "", "" // A truncated screen requires the full review.
		}
		return "", "truncated"
	case "", "end_turn", "stop_sequence":
	default:
		return "", "error"
	}
	var out strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			out.WriteString(b.Text)
		}
	}
	return out.String(), ""
}
