package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

//go:embed policy/system.txt
var systemPrompt string

//go:embed policy/screen.txt
var screenPrompt string

//go:embed policy/review.txt
var reviewPrompt string

type promptSet struct{ system, screen, review string }

func loadPrompts(path string) (promptSet, error) {
	set := promptSet{systemPrompt, screenPrompt, reviewPrompt}
	if path == "" {
		return set, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return set, err
	}
	files := map[string]*string{path: &set.system}
	if info.IsDir() {
		files = map[string]*string{
			filepath.Join(path, "system.txt"): &set.system,
			filepath.Join(path, "screen.txt"): &set.screen,
			filepath.Join(path, "review.txt"): &set.review,
		}
	}
	for file, dst := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			return set, err
		}
		if strings.TrimSpace(string(b)) == "" {
			return set, errors.New("empty classifier prompt: " + file)
		}
		*dst = string(b)
	}
	return set, nil
}

// A template section uses the first uninterrupted bullet list after its heading.
// Plain-text overrides without these headings receive the rules as metadata.
var sectionPattern = regexp.MustCompile(`(?ms)^## (Environment|HARD BLOCK|SOFT BLOCK|ALLOW)\b[^\n]*\n.*?^(- .*?)(?:\n\n|\z)`)
var sectionKeys = map[string]string{"Environment": "environment", "HARD BLOCK": "hard_deny", "SOFT BLOCK": "soft_deny", "ALLOW": "allow"}

// The client sends empty lists for default sections and "$defaults" as
// an explicit insertion point when a section has been extended.
func renderPolicy(base string, ctx object) (string, error) {
	var rules map[string][]string
	if raw := ctx["auto_mode"]; raw != nil {
		if json.Unmarshal(raw, &rules) != nil {
			return "", errors.New("invalid auto_mode rules")
		}
	}
	matches := sectionPattern.FindAllStringSubmatchIndex(base, -1)
	if len(matches) != len(sectionKeys) {
		return base, nil
	}
	seen := map[string]bool{}
	var out strings.Builder
	pos := 0
	for _, match := range matches {
		key := sectionKeys[base[match[2]:match[3]]]
		if seen[key] {
			return base, nil
		}
		seen[key] = true
		items := rules[key]
		if len(items) == 0 {
			continue
		}
		start, end := match[4], match[5]
		out.WriteString(base[pos:start])
		expanded := false
		for i, item := range items {
			if i > 0 {
				out.WriteByte('\n')
			}
			if item == "$defaults" {
				if expanded {
					return "", errors.New("duplicate $defaults in auto_mode section")
				}
				out.WriteString(base[start:end])
				expanded = true
			} else {
				out.WriteString("- " + item)
			}
		}
		pos = end
	}
	delete(ctx, "auto_mode")
	if pos == 0 {
		return base, nil
	}
	out.WriteString(base[pos:])
	return out.String(), nil
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Text      string          `json:"text"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
}

func (b block) action(history bool) string {
	var value any = b.Input
	if b.Name == "Bash" || b.Name == "PowerShell" {
		// The CLI uses a bare command for ordinary shell calls. Retain
		// execution modifiers (e.g. dangerouslyDisableSandbox) if present.
		var args object
		if json.Unmarshal(b.Input, &args) == nil {
			delete(args, "description")
			if len(args) == 1 && args["command"] != nil {
				value = args["command"]
			}
		}
	}
	entry := map[string]any{b.Name: value}
	if history && b.ID != "" {
		entry["id"] = b.ID
	}
	return string(encode(entry)) + "\n"
}

// Consecutive turns often repeat the same workspace snapshot for different
// tools. Keep the ordered ID-to-context mapping. Leave unfamiliar shapes alone.
func compactPriorTurns(ctx object) {
	raw := ctx["prior_turn_context"]
	var rows []object
	if len(raw) == 0 || json.Unmarshal(raw, &rows) != nil || len(rows) < 2 {
		return
	}
	type group struct {
		IDs     []string        `json:"tool_use_ids"`
		Context json.RawMessage `json:"context"`
	}
	var groups []group
	for _, row := range rows {
		state := row["context"]
		var ids []string
		if len(row) != 2 || len(state) == 0 || state[0] != '{' ||
			json.Unmarshal(row["tool_use_ids"], &ids) != nil || len(ids) == 0 {
			return
		}
		for _, id := range ids {
			if id == "" {
				return
			}
		}
		n := len(groups)
		if n > 0 && bytes.Equal(groups[n-1].Context, state) {
			groups[n-1].IDs = append(groups[n-1].IDs, ids...)
		} else {
			groups = append(groups, group{ids, state})
		}
	}
	if len(groups) < len(rows) {
		ctx["prior_turn_context"] = encode(groups)
	}
}

// Recreate the client's JSONL transcript. Raw tool output, system reminders,
// images and model thinking are not user instructions. Only record outcomes.
func transcript(raw json.RawMessage, ctx object) (prefix, tail string) {
	var messages []struct {
		Role    string
		Content json.RawMessage
	}
	_ = json.Unmarshal(raw, &messages)
	const budget = 64 << 10
	// Move the window in steps so appends do not invalidate its entire
	// prefix. Keep at least the old window, plus up to one step of slack.
	const step = 8 << 10
	var first string
	var recent []string
	used := 0
	add := func(line string) {
		if len(line) > budget {
			line = "{\"omitted\":\"oversized history entry\"}\n"
		}
		recent = append(recent, line)
		used += len(line)
		if used > budget+step {
			for used > budget {
				used -= len(recent[0])
				recent = recent[1:]
			}
		}
	}
	for _, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		var blocks []block
		if json.Unmarshal(m.Content, &blocks) != nil {
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				continue
			}
			blocks = []block{{Type: "text", Text: text}}
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if strings.HasPrefix(strings.TrimSpace(b.Text), "<system-reminder>") {
					continue
				}
				line := string(encode(map[string]string{m.Role: b.Text})) + "\n"
				if first == "" && len(recent) == 0 && m.Role == "user" && len(line) <= budget/2 {
					first = line
				} else {
					add(line)
				}
			case "tool_use":
				if m.Role == "assistant" {
					add(b.action(true))
				}
			case "tool_result":
				outcome := "ok"
				if b.IsError {
					outcome = "error"
				}
				add(string(encode(map[string]string{"outcome": outcome, "id": b.ToolUseID})) + "\n")
			}
		}
	}
	// Only complete JSONL records belong in the stable cache block.
	// Metadata can change on each request and stays with the current action.
	compactPriorTurns(ctx)
	history := first + strings.Join(recent, "")
	boundary := len(history) / step * step
	cut := strings.LastIndexByte(history[:boundary], '\n') + 1
	return history[:cut], history[cut:] + string(encode(map[string]object{"meta": ctx})) + "\n"
}
