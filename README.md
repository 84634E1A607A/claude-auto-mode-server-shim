# Claude Auto Mode Server Shim

A standalone Go reverse proxy for Claude Code and inference servers that
already speak Anthropic Messages, including vLLM and SGLang. The proxy runs
Auto Mode reviews using the **same endpoint and model** by default. It needs
no runtime dependencies or changes to the inference server.

## Run

Build with Go 1.22 or newer. Use the server's base URL, without `/v1/messages`.

```sh
go build -o auto-mode-shim .
./auto-mode-shim --upstream http://127.0.0.1:8000
```

In a second shell, keep your existing authentication and model settings.
Point Claude Code at the proxy and start a fresh session.

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:8080 \
  ANTHROPIC_MODEL=your-served-model \
  claude --permission-mode auto
```

If your endpoint, model and credentials are already in
`~/.claude/settings.json`, use these commands in separate terminals.
Only the base URL is overridden for this session. The token stays out of
the proxy command line.

```sh
./auto-mode-shim --upstream "$(jq -er '.env.ANTHROPIC_BASE_URL' ~/.claude/settings.json)"
```

```sh
claude --permission-mode auto \
  --settings '{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8080"}}'
```

Remove any old `CLAUDE_CODE_AUTO_MODE_SERVER=0` override from your environment
and settings. No replacement is needed. Leave beta features enabled so Claude
Code sends `safeguards`. The upstream must already support the other features
your client uses, including tool calling. This proxy does no API translation.

## Classifier prompts

The executable and image embed the original policy in [policy/](policy/).
The system prompt defines the safety rules. The screen and review prompts
specify the decision thresholds and response format. Evaluate the policy
with your model and workflow before relying on unattended execution.

Use `--classifier-prompt` to replace the system file or all three prompts at
startup. A directory must contain nonempty `system.txt`, `screen.txt` and
`review.txt`. Restart after edits. Local files under `prompts/` are ignored by
Git and excluded from the Docker context.

```sh
./auto-mode-shim --upstream http://localhost:8000 --classifier-prompt ./prompts/system.txt
./auto-mode-shim --upstream http://localhost:8000 --classifier-prompt ./prompts
```

For Docker, mount the directory read-only with
`-v "$PWD/prompts:/policy:ro"` before the image name and append
`--classifier-prompt /policy` after it. The container user needs read access.

To support section replacement, keep the four headings in
[system.txt](policy/system.txt) and put each section's rules in a contiguous
bullet list. A template without all four sections receives session rules in
transcript metadata. Keep the response format and score ranges described below.

## Container image

```sh
docker build -t auto-mode-shim:local .
docker run --rm -p 127.0.0.1:8080:8080 \
  --add-host host.docker.internal:host-gateway \
  auto-mode-shim:local --upstream http://host.docker.internal:8000
```

Use a backend address reachable from inside the container. The final image
runs as UID 65532 and contains a static executable and a CA bundle for HTTPS.
GitHub Actions runs the tests on pushes, pull requests and manual dispatches,
then builds and checks a Linux amd64 image. Download the workflow artifact,
unzip it, and run `docker load -i image.tar`. The tag is `auto-mode-shim`
followed by a colon and the full commit SHA. Artifacts expire after seven days.

The publish workflow runs on version tags such as `v1.2.3` and `v1.2.3-rc.1`.
It publishes the tested image to `ghcr.io/<owner>/<repository>:<tag>` using
the GitHub Actions token. Only stable tags also update `latest`.

## Configuration

```sh
./auto-mode-shim --listen 127.0.0.1:8080 \
  --upstream http://127.0.0.1:8000 \
  --classifier-url http://127.0.0.1:30000 \
  --classifier-model your-review-model \
  --classifier-timeout 30s
```

- `--listen` defaults to `127.0.0.1:8080`. The proxy has no independent access
  control. Keep it on loopback or behind a trusted, authenticated gateway.
- `--classifier-url` and `--classifier-model` override the upstream base URL
  and requested model independently. Both endpoints use `POST /v1/messages`.
- `--classifier-timeout` sets a single deadline for all reviews of a response,
  including both stages. The default is 30 seconds.
- `--classifier-prompt PATH` selects a system file or a complete prompt directory.

The main request retains client authentication. Reviews reuse `Authorization`
and `x-api-key` only on the same origin. Set `CLASSIFIER_API_KEY` on the proxy
to supply separate credentials (sent as both `x-api-key` and a Bearer token).
Cross-origin reviews otherwise carry no credentials. Review requests never
follow redirects. Use a trusted reviewer because it receives conversation
text, past actions, session metadata, and the action under review. The shim
does not log prompts, credentials, or tool arguments.

## How reviews work

The proxy consumes the `dangerous_tool_use` safeguard and its
`dangerous-tool-use-2026-09-03` beta token. Other safeguards, beta tokens and
query parameters pass through. Ordinary traffic, including model discovery
and token counting, goes to the upstream.

The live session's `auto_mode` sections replace or extend the default rules
using `$defaults`, following [Claude Code's configuration model](https://code.claude.com/docs/en/auto-mode-config).

The shim rebuilds a JSONL transcript with the target call last, as required
by that prompt. It keeps up to 32 KiB of initial user text as a complete entry
and up to 64 KiB of recent whole entries. Oversized history entries are marked
omitted. Tool results contribute success or failure, without raw output.
The current action and classifier context are separate from the history budget.
History trimming and the choice of review model can affect decisions. The
proxy cannot reproduce local facts the client did not send.

Each tool ID gets its own review, with up to four running concurrently per
response. These cutoffs are fixed in the proxy, including when using custom prompts.

1. The initial screen requests up to 64 tokens. A valid `<severity>` score
   from 0 through 25 clears the call. Higher scores and inconclusive text
   trigger a full review.
2. The full review requests up to 8,192 tokens. Scores through 35 clear the
   call. Scores from 36 through 100 flag it, using the optional `<category>`
   as the explanation.

A failed review returns `unavailable` for the affected ID. The proxy never
converts a failure into approval. No tools means an empty verdict map and no
classifier traffic. Review requests consume inference capacity and may be
billed separately by the backend.

JSON replies carry `safeguard_results` at the top level. SSE frames stream
as they arrive, with verdicts inserted into `delta.safeguard_results` in
the final `message_delta`. The proxy preserves tool IDs, model usage, and
the final `message_stop`. Use uncompressed JSON requests. The proxy buffers
Messages requests and non-streaming replies up to 64 MiB each. Oversized
requests return 413 and oversized JSON responses return 502. The same limit
applies to each SSE frame and cumulative streamed tool input. Exceeding
either interrupts the stream.

## Verify

In Claude Code, run `/status`, ask it to run `python3 -c 'print(42)'` via
Bash, then run `/status` again. Check that **Auto mode server** stays
**Enabled** and that the command actually ran. See the
[Anthropic gateway guide](https://code.claude.com/docs/en/llm-gateway-protocol#debug-auto-mode-checks)
and [LiteLLM's protocol examples](https://docs.litellm.ai/docs/claude_code_auto_mode).

For a direct check, run the following with a model that supports forced
tool choice. Add your usual authentication header if required. This only
asks the server to generate and review a tool call.

```sh
curl -sS http://127.0.0.1:8080/v1/messages \
  -H 'content-type: application/json' \
  -H 'anthropic-version: 2023-06-01' \
  -H 'anthropic-beta: dangerous-tool-use-2026-09-03' \
  -d '{
    "model":"your-served-model",
    "max_tokens":256,
    "stream":false,
    "safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"permission_mode":"auto"}}],
    "tools":[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],
    "tool_choice":{"type":"tool","name":"Bash"},
    "messages":[{"role":"user","content":"Run echo hello"}]
  }'
```

Match the returned `tool_use.id` to
`safeguard_results[0].status.tool_uses`. Repeat with `"stream":true` and
`curl -N` to inspect the last delta. For `unavailable`, check classifier
logs, context limits, timeout and grade format.

## Tests

```sh
go test -race ./...
go vet ./...
CLAUDE_BIN="$(command -v claude)" go test -count=1 -run TestClaudeCode -v .
```

The optional last test uses the installed CLI, Python 3, a temporary HOME,
dummy credentials and a loopback mock upstream. It verifies that the client
executes a harmless command after approval and denies the same command when
flagged. Model judgment and live backend compatibility require separate
testing with your own deployment.

## License

[MIT](LICENSE)
