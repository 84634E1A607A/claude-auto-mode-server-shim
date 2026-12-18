package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Run separately from race instrumentation to keep peak CI memory low.
func TestLargeMessages(t *testing.T) {
	if os.Getenv("SHIM_LARGE_TEST") == "" {
		t.Skip("set SHIM_LARGE_TEST=1 for large payload tests")
	}
	const size = 65 << 20
	payload := strings.Repeat("a", size)
	t.Run("JSON", func(t *testing.T) {
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Padding    string
				Safeguards json.RawMessage
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Padding != payload || in.Safeguards != nil {
				t.Error("request changed")
			}
			fmt.Fprintf(w, `{"content":[{"type":"text","text":"%s"}]}`, payload)
		})
		w := send(t, p, `{"padding":"`+payload+`",`+requestBody[1:])
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(payload)) || !bytes.Contains(w.Body.Bytes(), []byte("safeguard_results")) {
			t.Fatal("large JSON round trip failed", w.Code)
		}
	})
	t.Run("SSE", func(t *testing.T) {
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery == "" {
				data, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Contains(data, []byte(payload)) {
					t.Error("classifier missing tool input")
				}
				fmt.Fprint(w, `{"content":[{"type":"text","text":"<severity>1</severity>"}]}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"ping\",\"padding\":\"%s\"}\n\n", payload)
			event := func(data string) { fmt.Fprintf(w, "data: %s\n\n", data) }
			event(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"Write","id":"t","input":{}}}`)
			for _, s := range []string{`{"text":"` + payload[:size/2], payload[size/2:] + `"}`} {
				event(fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, encode(s)))
			}
			event(`{"type":"content_block_stop","index":0}`)
			event(`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
			event(`{"type":"message_stop"}`)
		})
		p.timeout = time.Minute
		w := send(t, p, requestBody)
		if !bytes.Contains(w.Body.Bytes(), []byte(payload)) || !bytes.Contains(w.Body.Bytes(), []byte("not_flagged")) || !strings.HasSuffix(w.Body.String(), "message_stop\"}\n\n") {
			t.Fatal("large stream failed")
		}
	})
}
