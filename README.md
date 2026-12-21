# Claude Auto Mode Server Shim

A standalone Go reverse proxy for Claude Code and inference servers that
already speak Anthropic Messages, including vLLM and SGLang. The proxy runs
Auto Mode reviews using the **same endpoint and model** by default. It needs
no runtime dependencies or changes to the inference server.

## Quick start with Docker

The public GitHub Container Registry image
targets **Linux amd64**. Use `v0.0.4` for this release or
`latest` to follow stable releases.

For a backend listening on the same Linux host at `127.0.0.1:8000`, use
host networking and bind the proxy to loopback. Pass the backend base URL
without `/v1/messages`.

```sh
docker run --rm --network host \
  ghcr.io/84634e1a607a/claude-auto-mode-server-shim:v0.0.4 \
  --listen 127.0.0.1:8080 --upstream http://127.0.0.1:8000
```

If Claude Code already has a remote backend configured, use Docker's default
bridge network and read only the upstream URL from your settings with `jq`.
The backend must be reachable from the container.

```sh
docker run --rm -p 127.0.0.1:8080:8080 \
  ghcr.io/84634e1a607a/claude-auto-mode-server-shim:v0.0.4 \
  --upstream "$(jq -er '.env.ANTHROPIC_BASE_URL' ~/.claude/settings.json)"
```

### Connect Claude Code

In another terminal, start a fresh session. This overrides the endpoint for
one invocation and keeps your configured model and credentials.

```sh
claude --permission-mode auto \
  --settings '{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8080"}}'
```

If you configure Claude Code through the shell, keep your authentication
variables and set the served model explicitly.

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:8080 \
  ANTHROPIC_MODEL=your-served-model \
  claude --permission-mode auto
```

Remove any old `CLAUDE_CODE_AUTO_MODE_SERVER=0` override from your environment
and settings. No replacement is needed. Leave beta features enabled so Claude
Code sends `safeguards`. The upstream must already support the other features
your client uses, including tool calling. This proxy does no API translation.

After the first tool call, check that `/status` shows **Auto mode server**
as **Enabled**. See [Verify](#verify) for a direct API check.

## Build from source

With Go 1.22 or newer, build and start the standalone proxy.

```sh
go build -o auto-mode-shim .
./auto-mode-shim --upstream http://127.0.0.1:8000
```

To build the container locally, run `docker build -t auto-mode-shim:local .`
and substitute `auto-mode-shim:local` in either Docker command above.
Then [connect Claude Code](#connect-claude-code).

## Classifier prompts

The executable and image embed this project’s own [review policy](policy/).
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

## Image builds and releases

The [build workflow](.github/workflows/image.yml) tests the proxy and
smoke-tests the Linux amd64 image. The image runs as UID 65532 and includes
a static binary, HTTPS CA certificates, and the MIT license. To try a build
without GHCR, download the workflow artifact within seven days, unzip it,
and run `docker load -i image.tar`. Docker prints the resulting image tag.

The [publish workflow](.github/workflows/publish.yml) pushes that tested image
to `ghcr.io/84634e1a607a/claude-auto-mode-server-shim` on version tags.
Stable releases update `latest`. Prereleases such as `v1.2.3-rc.1` only
publish their version tag.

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
and a window of recent whole entries. When the window exceeds 72 KiB, the proxy
drops the oldest records until at most 64 KiB remain. Individual records
over 64 KiB are marked omitted. Tool results contribute success or failure, without raw output.
The current action and classifier context are separate from the history budget.
History trimming and the choice of review model can affect decisions. The
proxy cannot reproduce local facts the client did not send.

The classifier request uses two system text blocks and two user messages.
The first user message holds session settings and project or memory notes
from recognized reminders at the start of the conversation. These notes
are untrusted context. The second message contains the transcript, the
proposed action, and the grading instruction. Each historical action ends
a text block. Shell output wrappers and tool result bodies are excluded.

The shim sets ephemeral `cache_control` hints on the policy, session data,
last historical action (when present), and proposed action. The backend
decides which prefixes it retains. A full review changes the instruction
after the proposed action. For unambiguous tool IDs still in the history,
`context_ref` links each historical action to its workspace snapshot in
`meta.prior_turn_context`. Otherwise the transcript keeps the ID lists.

Each tool ID gets its own review. Up to four screens start immediately per
response. A full review occupies the same worker as its screen. The shim
never reuses a verdict. The following cutoffs apply even with custom prompts.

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
the final `message_stop`. Use uncompressed JSON requests. The shim buffers
Messages requests, reviewed JSON replies, individual SSE events, and pending
tool inputs in memory. Memory use grows with payload size and concurrency.
Set an ingress limit appropriate for your host. The v0.0.2 release removes
the 64 MiB cap present in the published `v0.0.1` image.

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
SHIM_LARGE_TEST=1 go test -run ^TestLargeMessages$ .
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
