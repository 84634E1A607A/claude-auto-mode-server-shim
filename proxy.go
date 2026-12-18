package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	safeguard = "dangerous_tool_use"
	beta      = "dangerous-tool-use-2026-09-03"
	maxBody   = 64 << 20
)

type proxy struct {
	upstream, classifier *url.URL
	model, key           string
	prompts              promptSet
	timeout              time.Duration
}

type object = map[string]json.RawMessage

// Values encoded here consist only of JSON primitives and validated RawMessages.
func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

type review struct {
	*proxy
	headers    http.Header
	model      string
	policy     string
	transcript string
}

// Inspect only Messages requests. Keep unknown request fields as raw JSON,
// including numeric tool arguments that would lose precision as float64.
func (p *proxy) prepare(r *http.Request) (*review, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	defer func() {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}()
	var req object
	var guards []json.RawMessage
	if json.Unmarshal(body, &req) != nil || json.Unmarshal(req["safeguards"], &guards) != nil {
		return nil, nil
	}
	var ctx object
	var other []json.RawMessage
	for _, raw := range guards {
		var g struct {
			Type    string
			Context json.RawMessage `json:"classifier_context"`
		}
		if json.Unmarshal(raw, &g) != nil || g.Type != safeguard {
			other = append(other, raw)
			continue
		}
		if ctx != nil {
			return nil, errors.New("duplicate dangerous_tool_use safeguard")
		}
		ctx = object{}
		if g.Context != nil && (json.Unmarshal(g.Context, &ctx) != nil || ctx == nil) {
			return nil, errors.New("invalid dangerous_tool_use context")
		}
	}
	if ctx == nil {
		return nil, nil
	}
	v := &review{proxy: p, headers: r.Header, model: p.model}
	if v.model == "" {
		if err := json.Unmarshal(req["model"], &v.model); err != nil || v.model == "" {
			return nil, errors.New("missing model")
		}
	}
	v.policy, err = renderPolicy(p.prompts.system, ctx)
	if err != nil {
		return nil, err
	}
	v.transcript = transcript(req["messages"], ctx)
	if len(other) == 0 {
		delete(req, "safeguards")
	} else {
		req["safeguards"] = encode(other)
	}
	body = encode(req)
	values := r.Header.Values("Anthropic-Beta")
	r.Header.Del("Anthropic-Beta")
	for _, value := range values {
		var keep []string
		for _, token := range strings.Split(value, ",") {
			if s := strings.TrimSpace(token); s != "" && s != beta {
				keep = append(keep, s)
			}
		}
		if len(keep) > 0 {
			r.Header.Add("Anthropic-Beta", strings.Join(keep, ","))
		}
	}
	r.Header.Set("Accept-Encoding", "identity")
	r.Header.Del("Content-Length")
	return v, nil
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rp := httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(p.upstream)
		pr.Out.URL.RawQuery = pr.In.URL.RawQuery
	}}
	if r.Method == http.MethodPost && strings.TrimSuffix(r.URL.Path, "/") == "/v1/messages" {
		v, err := p.prepare(r)
		if err != nil {
			status := http.StatusBadRequest
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, err.Error(), status)
			return
		}
		if v != nil {
			rp.ModifyResponse = v.modify
		}
	}
	rp.ServeHTTP(w, r)
}

func (v *review) modify(res *http.Response) error {
	if res.StatusCode != http.StatusOK {
		return nil
	}
	if ce := res.Header.Get("Content-Encoding"); ce != "" && ce != "identity" {
		return errors.New("upstream ignored Accept-Encoding: identity")
	}
	res.Header.Del("Content-Length")
	res.Header.Del("ETag")
	res.ContentLength = -1
	body := res.Body
	ctx := res.Request.Context()
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		reader, writer := io.Pipe()
		res.Body = reader
		go func() {
			defer body.Close()
			writer.CloseWithError(v.stream(ctx, body, writer))
		}()
		return nil
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		return err
	}
	var msg object
	var blocks []block
	if len(data) > maxBody || json.Unmarshal(data, &msg) != nil || msg == nil {
		return errors.New("invalid or oversized upstream message")
	}
	if string(msg["type"]) != `"error"` && (msg["error"] == nil || string(msg["error"]) == "null") {
		if err := json.Unmarshal(msg["content"], &blocks); err != nil {
			return errors.New("invalid upstream message content")
		}
		var tools []block
		for i, b := range blocks {
			if b.Type == "tool_use" {
				if i == len(blocks)-1 && string(msg["stop_reason"]) == `"max_tokens"` {
					b.Input = nil
				}
				tools = append(tools, b)
			}
		}
		v.inject(ctx, msg, tools)
		data = encode(msg)
	}
	res.Body = io.NopCloser(bytes.NewReader(data))
	return nil
}

func (v *review) inject(ctx context.Context, dst object, tools []block) {
	var results []object
	if raw := dst["safeguard_results"]; raw != nil {
		_ = json.Unmarshal(raw, &results)
	}
	keep := results[:0]
	for _, result := range results {
		if string(result["type"]) != `"dangerous_tool_use"` {
			keep = append(keep, result)
		}
	}
	status := map[string]any{"type": "available", "tool_uses": v.evaluate(ctx, tools)}
	dst["safeguard_results"] = encode(append(keep, object{"type": encode(safeguard), "status": encode(status)}))
}
