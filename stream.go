package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
)

type pending struct {
	block
	index   int
	partial []byte
	done    bool
}

// Relay complete SSE frames immediately. The only frame waiting on review
// is the terminal message_delta. Never synthesize a successful end on EOF.
func (v *review) stream(ctx context.Context, src io.Reader, dst io.Writer) error {
	r := bufio.NewReader(src)
	var frame, data bytes.Buffer
	var calls []*pending
	byIndex := map[int]*pending{}
	last, total := -1, 0
	for {
		line, err := r.ReadSlice('\n')
		frame.Write(line)
		if frame.Len() > maxBody {
			return errors.New("oversized SSE event")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			_, err = frame.WriteTo(dst)
			return err
		}
		if err != nil {
			return err
		}
		raw := frame.Bytes()
		if !bytes.HasSuffix(raw, []byte("\n\n")) && !bytes.HasSuffix(raw, []byte("\n\r\n")) {
			continue
		}
		data.Reset()
		for _, l := range bytes.Split(raw, []byte("\n")) {
			if val, ok := bytes.CutPrefix(l, []byte("data:")); ok {
				data.Write(bytes.TrimSuffix(bytes.TrimPrefix(val, []byte(" ")), []byte("\r")))
				data.WriteByte('\n')
			}
		}
		var event struct {
			Type  string
			Index int
			Block block `json:"content_block"`
			Delta struct {
				Type    string
				Partial string `json:"partial_json"`
				Stop    string `json:"stop_reason"`
			}
		}
		if data.Len() != 0 && !bytes.Equal(bytes.TrimSpace(data.Bytes()), []byte("[DONE]")) {
			if json.Unmarshal(data.Bytes(), &event) != nil {
				return errors.New("invalid upstream SSE data")
			}
		}
		i := event.Index
		switch event.Type {
		case "content_block_start":
			last = i
			if event.Block.Type == "tool_use" {
				c := &pending{block: event.Block, index: i}
				calls = append(calls, c)
				byIndex[i] = c
				total += len(c.Input)
			}
		case "content_block_delta":
			if c := byIndex[i]; c != nil && event.Delta.Type == "input_json_delta" {
				c.partial = append(c.partial, event.Delta.Partial...)
				total += len(event.Delta.Partial)
			}
		case "content_block_stop":
			if c := byIndex[i]; c != nil {
				c.done = true
				delete(byIndex, i)
			}
		case "message_delta":
			if event.Delta.Stop != "" {
				tools := make([]block, 0, len(calls))
				for _, c := range calls {
					if len(c.partial) > 0 {
						c.Input = bytes.TrimSpace(c.partial)
					}
					if !c.done || (event.Delta.Stop == "max_tokens" && c.index == last) {
						c.Input = nil
					}
					tools = append(tools, c.block)
				}
				var msg, delta object
				if json.Unmarshal(data.Bytes(), &msg) != nil || json.Unmarshal(msg["delta"], &delta) != nil || delta == nil {
					return errors.New("invalid message_delta")
				}
				v.inject(ctx, delta, tools)
				msg["delta"] = encode(delta)
				raw = replaceData(raw, encode(msg))
			}
		}
		if total > maxBody {
			return errors.New("oversized streamed tool input")
		}
		if _, err := dst.Write(raw); err != nil {
			return err
		}
		frame.Reset()
	}
}

func replaceData(frame, data []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(frame, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data:")) {
			out.Write(line)
		} else if data != nil {
			out.WriteString("data: ")
			out.Write(data)
			if bytes.HasSuffix(line, []byte("\r\n")) {
				out.WriteByte('\r')
			}
			out.WriteByte('\n')
			data = nil
		}
	}
	return out.Bytes()
}
