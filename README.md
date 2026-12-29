# utraque

A local HTTP proxy that lets one Claude Code session use a Claude Max
subscription for Anthropic models, a ChatGPT/Codex subscription for OpenAI GPT
models, and a prepaid DeepSeek API balance side by side.

*One communicant, both subscriptions.*

## What it is

`utraque` is a local HTTP proxy you point Claude Code at. It routes by model
name: pick an Anthropic model and the request goes to `api.anthropic.com`
billed against your Claude Max subscription; pick an OpenAI GPT model
(bare aliases `sol`, `terra`, `luna`, `astra`) and the request goes to OpenAI billed
against your ChatGPT/Codex subscription; pick `deepseek-flash` or
`deepseek-v4-pro` and the request uses your prepaid DeepSeek API key. All three
backends are addressed by their own model names inside one Claude Code session.

## Status

**The subscription legs are implemented and verified against the real
backends.** A `sol`
request returned a real OpenAI answer billed to the Codex subscription, and a
Claude request streamed a correct Anthropic SSE sequence, through one proxy in
one session. The DeepSeek leg is covered by hermetic contract tests; it has not
yet been included in the live-backend tripwire.

- **Anthropic leg.** A transparent passthrough: the request, including Claude
  Code's own OAuth credential, is forwarded byte-for-byte. The transport is
  transparent; one *client-side* behaviour is not, which is why
  `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1` is required — see *Install & run*.
- **Codex/GPT leg.** A GPT model reaches the Codex backend and streams back as
  Anthropic-shaped SSE — or as a single `MessagesResponse` when the client sends
  `stream:false` — billed against your Codex subscription. `GET /v1/models`
  serves the merged picker catalog, and `POST /v1/messages/count_tokens` is
  answered locally for GPT-routed models with the real o200k_base tokenizer
  (compiled in; nothing is downloaded), counting the request as it would go
  upstream — see *Token counts and the message_start seed*.
- **DeepSeek leg.** Uses DeepSeek's documented Anthropic-compatible endpoint
  with a separately configured API key. It accepts only documented model names,
  canonicalizes retired Flash aliases to `deepseek-flash`, and never forwards
  the caller's Anthropic OAuth credential, cookies, or local utraque token.
  `count_tokens` is estimated locally because DeepSeek does not document that
  endpoint.
- A missing Codex credential makes a GPT request answer `503`. Run `codex
  login`, or point `UTRAQUE_CODEX_AUTH_FILE` at a file that holds a token. A
  request racing the idle exit can also see `503`; under launchd a retry
  activates a fresh daemon.
- **The prompt cache is kept warm.** Reasoning items are replayed through the
  client, and every request carries a `prompt_cache_key` and a matching
  `session_id`. Without this the backend's cache stops matching at the first
  assistant turn and an agentic loop re-reads its whole conversation every turn.
  See *Prompt caching*.
- **It runs unattended.** launchd holds the listening socket and starts
  `utraque` on the first connection; it exits after an idle hour and launchd
  re-activates it on the next request. See *Unattended, on demand* below.
- **One redacted line per request**, an optional trace dump, and a `/healthz`
  that explains itself. See *Logging and traces* and *Health*.
- **A uTLS fallback transport** is wired but idle: the Codex leg dials on the
  standard library and switches to a Chrome-shaped TLS handshake only if the
  upstream ever answers with a bot/TLS gate. None has been observed.

The one standing risk is not in this code: the Codex backend is undocumented and
can add stream event types without notice. `utraque` counts anything it does not
recognise and reports it on `/healthz`, and the live contract test (see
*Tests*) is the tripwire that fails loudly when it happens.

## How it works / credentials

**Anthropic leg.** This is a transparent passthrough.
Claude Code sends its own Claude Max subscription OAuth credential on every
request; `utraque` forwards that request byte-for-byte to
`api.anthropic.com`, including the `Authorization` header and any repeated
`anthropic-beta` headers. The proxy stores no Anthropic secret of its own —
the credential lives entirely in the client and passes through untouched.

The exceptions are stated. The sanitizer strips synthetic thinking blocks (see
*Prompt caching*). Connection-scoped headers (hop-by-hop and any header named in
`Connection`) are not relayed in either direction, and the request's `Host` is
replaced by the upstream's. The reserved `X-Utraque-*` namespace never crosses
the proxy: it is not forwarded upstream, and an upstream-supplied `X-Utraque-*`
header never reaches the client (on the other legs too). The `model` field that
routes the request is read with Go's JSON binding, so a key spelled in another
case matches and the last duplicate wins, while the body is forwarded as sent
(the sanitizer aside); a body with duplicate or case-variant `model` keys is
unsupported caller input.

A response body is relayed exactly as upstream encoded it, compression
included. So when a stream dies part-way — a dropped link, an upstream that
goes silent past the upstream idle timeout — `utraque` drops the connection rather than
closing the response tidily. A tidy close would tell the client it had received
the whole body, and a client that then failed to decompress the truncated
remains would report a corrupt response instead of the network fault it was. A
dropped connection is the honest signal, and every HTTP client already retries
one.

**Codex/GPT leg.** Rather than a metered API key, this leg
reads the Codex CLI's own login token from `~/.codex/auth.json`, refreshes it
when it's near expiry (writing the refreshed token back to that file by atomic
rename, under utraque's own lock file, keeping the file's unknown keys, mode and
group), and uses it to call OpenAI's backend on your behalf. A writer that does
not take that lock is detected best-effort, by a changed size, modification time
or (on macOS and Linux) file identity, and utraque then declines to overwrite
it; a small window remains between that last check and the rename. The same
comparison tells utraque whether the login it holds is still the file's: on
macOS and Linux a replaced file (a temp file renamed into place, which is how
both the Codex CLI and utraque write it) is always noticed, while an in-place
rewrite that keeps both the size and the modification time is not; on other
platforms only size and modification time are compared. A warning is logged when the file's mode is
first seen to permit group or other read or write access, and again if the mode
changes (`chmod 600` it). This bills usage against your ChatGPT/Codex
subscription, not a separate API key.

Each accepted request uses one credential snapshot for the model lookup, the
translation and the upstream send, so a login change part-way through never
splits a request across two accounts. If Codex rejects the request in a way that
calls for a credential refresh (a 401; a challenge page served with status 401
becomes a 502 and triggers no refresh), the snapshot is invalidated and the
credential re-read, refreshing it if needed; a new token for the *same* account
is retried once, and a refresh that yields the same token is not retried (the
original rejection is returned). If the stored login now belongs to a different
account (you ran `codex login` while the request was in flight), the request is
not re-sent under it: the first attempt went out under the original login and
was rejected, and the client receives HTTP 400 `invalid_request_error` with "the
Codex login changed while this request was in flight; it was not sent under the
new account — resubmit to send it under the current login". What is guaranteed
is that once a request has a login it is never re-sent under a different
account, so a prompt accepted under one account is never silently re-sent under
another account's billing and retention. What is not guaranteed is that a
request starting at the very moment of a login switch picks up the new login: it
uses the login utraque read for it, which during a switch can be the previous
one (a credential load already in progress is shared with requests that arrive
while it runs).

The model list, its ETag and its on-disk cache, and the quota and catalog
status shown on `/healthz`, are tagged with the account that fetched them and
are not reused for another account: after a `codex login` switch the new
account's list is fetched by the next request that actually consults the catalog
under that login (a Codex request that is routed, a picker open or the startup
warm; a `count_tokens` call or an unroutable model name does not), never
offering the old account's ETag, and `/healthz` shows `codex_quota` `reported:
false` and no catalog until the new account has its own. The short model names
published from the previous account's list are not dropped on a switch. The bare
short names are replaced when a non-empty list for the new account is published;
the decorated picker names (the `anthropic-compat.` rows) are replaced only when
the picker is opened under the new login; a successful but empty list replaces
neither (a picker open that serves no Codex rows drops the old decorated routes
without replacing them, and those names then resolve through the bare short
names). Until then they keep routing, and a request naming one of them is sent
under the current login, where the upstream rejects a model that account lacks.
A file caught mid-rewrite (empty, unparseable, or naming no account) changes
none of this: a request that reads it gets the usual credential error, and
`/healthz` keeps showing the catalog and quota it last recorded.

**DeepSeek leg.** This leg owns a prepaid API key and sends it only to
DeepSeek's documented Anthropic-format endpoint. Set `DEEPSEEK_API_KEY` for a
manually started process, or put the plain key in a private file and set
`UTRAQUE_DEEPSEEK_API_KEY_FILE` to its path. The explicit file wins over the
environment value and a missing, unreadable, or empty file is a startup error.
DeepSeek does not publish a standard `~/.deepseek.json` credential location,
so utraque does not guess one.

Headers named in a `Connection` header are not forwarded in either direction.
A non-2xx upstream response is read up to 64 KiB, for at most 10 seconds in
total, and re-emitted as an Anthropic error envelope carrying the upstream's
status, its error type when it is a recognised one, and its message with the
leg's own key removed, credential-shaped text scrubbed and the result capped at
512 characters. A message that ends in the first 16 or more bytes of the key has
that fragment removed too. Both the Anthropic shape (`{"type":"error","error":
{"type","message"}}`) and the OpenAI shape (`{"error":{"message",...}}` with no
top-level `type`) are recognised; for the OpenAI shape the error type comes from
the HTTP status, never from the body. A body that is longer than that, slower
than that, compressed, or not a recognisable error becomes `deepseek upstream
returned HTTP <status>`. The error type for a status is the usual one
(`rate_limit_error` for 429, and so on); any other 4xx is `invalid_request_error`.
`Retry-After`, the rate-limit headers and the request id
are kept when well-formed; nothing else from an error response is relayed.
An `error` event inside an already-open stream is rebuilt the same way, carrying
only its type (a recognised one, otherwise `api_error`) and its message, and so
is a `2xx` JSON body that is itself an error object (its status is kept).
Other successful responses are unchanged.

The compatibility endpoint documents some Anthropic fields as ignored. Utraque
allows performance hints such as `cache_control` and thinking
`budget_tokens`, but rejects requirements whose meaning would otherwise be
silently lost: unsupported content blocks, Pro image input, `top_k`,
non-default `service_tier`, MCP/container requests, structured `output_config`, forced
serial tool calls, and text citations. Because DeepSeek ignores
`tool_result.is_error`, utraque removes that flag and prefixes failed tool output
with `[tool error]` so ordinary tool failures keep their meaning across turns.

**Deferred tools.** Claude Code's client-side tool search returns discovered
names as nested `tool_reference` blocks. [DeepSeek documents](https://api-docs.deepseek.com/guides/tool_calls)
these, and `defer_loading`, for `deepseek-flash`: a deferred tool stays out of
the prompt until a reference loads it, and loading it leaves the cached prefix
valid. On Flash, utraque therefore forwards a reference as it is, and its tool
keeps `defer_loading`, when all of these hold: the tool is declared at the top
level with `defer_loading: true` and an `input_schema`; the request also has a
tool that is not deferred and declares no server tool; and every `tool_result`
that names the tool is a successful one that holds only references. Otherwise,
and always on `deepseek-v4-pro`, which ignores deferral, every reference to that
tool becomes an explicit text marker and its definition loses `defer_loading`,
so the model receives both the discovery result and the callable definition.
DeepSeek refuses deferred tools beside its web server tools, or with no tool that
is not deferred, so when a request declares a server tool or defers every tool,
all its tools lose `defer_loading`, referenced or not. Utraque also drops
`type: "custom"` from tool definitions, which DeepSeek answers with a `422`. A
reference to a tool that the request does not declare is a `400`, as is an
unknown content-block type.

**Documents.** [DeepSeek accepts](https://api-docs.deepseek.com/guides/anthropic_api)
a `document` block in a user message with a `text` source, and utraque forwards
it on both models. A `title` or `context`, which DeepSeek does not document,
goes in a text block before the document instead. A text document inside a
`tool_result` becomes a text block. Enabled citations are a `400`, and so is
every other source: a PDF or a URL, because DeepSeek refuses them, and a `file`,
because DeepSeek means an upload to its own Files API, which utraque does not
use. The error names the source type; paste the document's text instead.

DeepSeek also validates every tool schema `pattern` as a regular expression
before the model runs, in a dialect that is not quite the one Anthropic
clients write for. Utraque translates each pattern to the DeepSeek dialect
before forwarding, so a tool such as Claude Code's Artifact tool — whose
`^[^\0]*$` DeepSeek rejects outright — no longer fails every request on a
DeepSeek route. See *Tool schemas on a GPT or DeepSeek route* for the rules.

**Tools added mid-conversation.** With the `mid-conversation-tool-changes` and
`inline-tools` betas, Claude Code announces tool changes inside a `role: "system"`
message in `messages[]`, as `tool_addition` and `tool_removal` blocks:
`{"type":"tool_addition","tool":{"type":"tool_definition","definition":{...}}}`
defines a tool inline, `{"type":"tool_addition","tool":{"type":"tool_reference","name":"x"}}`
announces one the request already declares, and
`{"type":"tool_removal","tool":{"type":"tool_reference","name":"x"}}` retires one.
`deepseek-flash` applies a reference addition itself. When a request's only
changes are reference additions of deferred tools that Flash can load (see
*Deferred tools*), each in a system message that is neither the first message nor
between a `tool_use` and its `tool_result`, utraque forwards the blocks and
leaves the `tools` array alone, so the prompt cache stays valid. DeepSeek
supports neither removals nor inline definitions, so one of those, or any other
change, puts the whole request on the path that the GPT leg and
`deepseek-v4-pro` always use: utraque advertises upstream the tools that are
active once every block has been applied in message order. An
inline definition moves into the top-level `tools` array, after the declared
tools and in conversation order (while a name is active its first declaration
wins); a reference addition just needs its tool known; on DeepSeek either kind of
addition clears the tool's `defer_loading` flag; a removal takes the tool out of the `tools` array. Earlier
`tool_use` and `tool_result` blocks for a removed tool stay in the history. A
removed tool stays known, so a later reference addition brings it back where it
was declared, and a later definition brings it back with that new definition;
a removal of a tool nothing declares is accepted and changes nothing, and a
reference addition to it is still a `400`. If every tool ends up removed, the `tools` array and any `tool_choice`
are left out. The blocks leave the message, and a system message left empty is
dropped. Both legs check each block by the same rules, on `/v1/messages` and
`count_tokens` alike (the estimate counts the tools that would be sent), and
answer a `400` naming the block rather than a silently missing tool for: an
unknown target type, a missing target, a nameless definition, a removal that is
not a reference, or a reference addition to a tool nothing declares. The block's
`type` is read after JSON decoding, so a spelling that writes a character of it
as a JSON unicode escape is the same block. At DEBUG the Codex translation record
and the DeepSeek rewrite record name the hoisted tools (`inline_tools_hoisted`)
and the tools the request's blocks removed from the advertised set
(`tools_removed`).

## Install & run

### Prerequisites

- **Go 1.27** to build. The macOS launchd deployment additionally needs cgo
  (`CGO_ENABLED=1`, the default) and the Xcode Command Line Tools: adopting
  launchd's socket calls `launch_activate_socket(3)` through a small Darwin
  shim, and a `CGO_ENABLED=0` build cannot do it — it would bind
  `UTRAQUE_LISTEN` itself and collide with the socket launchd already holds.
- **Claude Code**, signed in to the Claude Max account the Anthropic leg should
  bill.
- **The Codex CLI**, signed in to the ChatGPT/Codex account the GPT leg should
  bill. Run `codex login` before the first GPT request, or it answers `503`:
  `utraque` holds no credential of its own to fall back on.
- **A DeepSeek API key** is optional. Without one, DeepSeek models are not
  advertised in `/v1/models` and a typed DeepSeek request returns `503`.
- **No Anthropic API key in the environment.** An `ANTHROPIC_API_KEY` or
  `ANTHROPIC_AUTH_TOKEN` left in a shell profile displaces the subscription
  OAuth credential and quietly bills metered API usage instead — the one thing
  this project exists to avoid.

### Quickstart

From nothing to a GPT model answering inside Claude Code:

```sh
git clone https://github.com/hughescr/utraque.git
cd utraque
go build -o bin/utraque ./cmd/utraque

codex login                    # if you have not already
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN

./bin/utraque &                # or let launchd do it — see below
curl -sf http://127.0.0.1:8317/healthz | python3 -m json.tool | head -20
#   codex_auth.state should read "ok"; if it says "missing", run codex login

export ANTHROPIC_BASE_URL=http://127.0.0.1:8317
export _CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1

claude --model terra-high      # a GPT model, billed to the Codex subscription
```

Inside that session, `/model` switches back to any Claude model, which bills
the Max subscription. One session, both subscriptions.

### About those build commands

Both name the **`./cmd/utraque` package**, not `./...`, and that distinction
matters: `go build ./...` over a multi-package module compiles everything as a
check and then *discards* the binaries, so it produces nothing you can run —
use it to verify the tree, not to install it. `-o` chooses where the binary
lands; `go install ./cmd/utraque` puts it in `$GOBIN` (`$GOPATH/bin`, usually
`~/go/bin`) instead.

### Version stamping

A build from a git checkout self-stamps: Go's `-buildvcs` default embeds the
checkout's revision and whether the tree was modified, and `utraque` turns
that into a version like `1.0.0+0ef929d` (or `1.0.0+0ef929d.dirty` for an
uncommitted tree) with no build flags required. That string is what
`/healthz`'s `version` field reports, what the startup "listening" log line
carries, and what `utraque --version` (or `-version`) prints to stdout before
exiting — the flag is handled before config loads or Codex is contacted, so it
works even with no Codex CLI installed.

`-ldflags "-X main.version=<string>"` overrides the self-stamped value
outright, for a packaged build (a Homebrew formula, a container image) that
wants to pin an exact string instead of trusting the embedded revision:

```sh
go build -ldflags "-X main.version=1.0.0" -o bin/utraque ./cmd/utraque
```

### Pointing Claude Code at it

| Variable | Why |
| --- | --- |
| `ANTHROPIC_BASE_URL=http://127.0.0.1:8317` | **Required.** Sends every request through `utraque`. Use the port of `UTRAQUE_LISTEN`, with `127.0.0.1` or `localhost` as the host. |
| `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1` | **Required.** See below — without it every Claude model silently loses most of its context window. |
| `CLAUDE_CODE_MAX_CONTEXT_TOKENS` | Optional, and **GPT-only**. See below. |
| `ANTHROPIC_CUSTOM_HEADERS="X-Utraque-Token: <token>"` | Required **only** if you set `UTRAQUE_LOCAL_TOKEN`. Without it Claude Code cannot authenticate to your own proxy. |
| `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` | Optional, and inert alongside the variable above — the two are mutually exclusive. See *Using a GPT route*. |

#### `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL` — do not skip this

The HTTP forwarding is transparent, but pointing Claude Code at a local address
changes a decision it makes **client-side**, before any request is sent. Claude
Code treats any `ANTHROPIC_BASE_URL` whose host is not `api.anthropic.com` as
third-party, and third-party Claude models get a 200,000-token default instead
of their real window — 1,000,000 for the current Opus, Sonnet and Fable models.

The loss is worse than a smaller window. Once a session's live context is past
that clamp, auto-compaction has to summarise a history larger than the limit it
is compacting to; that request fails, the context never shrinks, and compaction
re-fires immediately, forever. Setting this variable restores the client's
native window handling. It is accurate rather than a trick: `utraque` really is
a transparent pass-through to `api.anthropic.com` carrying the client's own
credential.

#### `CLAUDE_CODE_MAX_CONTEXT_TOKENS` — GPT routes only

Claude Code applies this value **only when the resolved model name does not
start with `claude-`**. It sizes the GPT routes and can never change a Claude
model's window, so it is not an alternative to the variable above — the two do
not overlap.

The Codex catalog gives each model two numbers. `context_window` is only the
default point at which the Codex CLI compacts a conversation: 500,000 for
`gpt-6.2-sol`, `gpt-6.1-sol` and `gpt-6.1-terra`, and 272,000 for
`gpt-6.3-astra`, `gpt-6.2-astra`, `gpt-6-astra`, `gpt-6-sol`, `gpt-6-luna`
and `gpt-5.6-luna`. `max_context_window` is the ceiling a
Codex CLI user may raise that point to, and it is 872,000 for every listed
model. Neither value is sent to the backend: the window is a client-side
decision about when to compact. OpenAI's API pages list 1,050,000 tokens for
these models; the subscription catalog is what applies here.

The backend does not enforce the default. In a direct test through `utraque`
on 2026-11-17, `gpt-6-luna` (default 272,000) accepted prompts of 450,000 and
800,000 tokens and answered correctly. Other models above their defaults are
untested.

Set `828000`: the 872,000 maximum less the 5% margin the Codex CLI keeps
(`effective_context_window_percent` 95), rounded down. One value covers every
GPT route. Leave it unset if you only use Claude models.

On OpenAI's API, a request with more than 272,000 input tokens is priced at 2x
the input and cached-input rates and 1.5x the output rate for the whole
request. The model pages for GPT-6.3 Astra, GPT-6.2 Astra, GPT-6 Astra and
GPT-6.1 Terra state this. OpenAI does not document how that maps onto subscription
allowance, so assume a session above 272,000 tokens draws the allowance down
faster, most noticeably on Astra. A user who prefers to stay under that
threshold can set `272000` instead and accept earlier compaction.

If the backend ever rejects a long prompt, lower the value. An early
compaction costs context you can re-establish, while a session allowed to grow
past its real window draws a hard "too long" error from the backend and breaks
the conversation outright.

#### If you turn the local token on

With `UTRAQUE_LOCAL_TOKEN` set, every request must carry it back in the
`X-Utraque-Token` header — a dedicated header, so the client's `Authorization`
passes through untouched — and `/healthz` is the only route that answers
without it. Claude Code can send it:

```sh
export ANTHROPIC_CUSTOM_HEADERS="X-Utraque-Token: $(< ~/.utraque-token)"
```

Generate the token randomly (`openssl rand -hex 16`): the startup log's
`local_token` is the first four bytes of an unsalted SHA-256 of it, which cannot
be reversed for a random token but can be guess-checked for a weak one.

Because `/healthz` answers without the token, a healthy-looking probe does
**not** prove the token is wired. Verify with a real request. Without the token,
`/healthz` returns only `status`, `version` and `uptime_s`; send the token for
the full document (see *Health*).

With no Anthropic API key set in the environment, Claude Code's own Max
subscription OAuth credential remains the active credential and is forwarded
untouched, as described above.

#### Browsers, Host names and non-loopback listeners

Every route refuses a request that carries any `Origin` header, or a
`Sec-Fetch-Site` other than `same-origin` or `none`, with a 403
`permission_error`. Unless the request arrived on a listener known to be
non-loopback (see below), the `Host` header must also be
`localhost` (any case), an address in `127.0.0.0/8`, or `::1` (bracketed or
not); the port is ignored. No other name is accepted and no name is ever
resolved. A listener of unknown kind gets the same check as a loopback one.
This stops a web page in your browser, by a cross-site request or DNS
rebinding, from spending your subscriptions or reading the provider report. It
does not stop other local processes, which send neither header: that is the
local token's job. A client whose base URL names `127.0.0.1`, `localhost` or
`[::1]` is unaffected. A client that reaches utraque by another name (a
container using `host.docker.internal`, an `/etc/hosts` alias, a reverse proxy)
is refused, even if that name resolves to loopback; reach utraque through a
loopback address instead, for example a local port-forward.

A listener that is not bound to loopback requires `UTRAQUE_LOCAL_TOKEN`, and the
binary enforces it. At startup every acquired listener is classified by its bound
address; a wildcard, non-loopback or unclassifiable one without the token stops
startup with an error naming the variable, and with the token it serves and logs
one warning. Under launchd a refused start waits up to a minute before exiting,
so it does not respawn in a tight loop. The token over plain HTTP protects
against unauthenticated spending, not against someone who can read the traffic:
on a shared network they can read the token and the caller's Anthropic bearer
credential off the wire.

### Using a GPT route

Three ways in, in the order most people want them:

**1. An agent definition** — the durable option. A file in `.claude/agents/`:

```md
---
name: gpt-terra-high
description: Cross-family substantive work, or review of Claude's own output.
model: terra-high
effort: high
---
```

**2. At launch or in-session** — `claude --model terra-high`, or `/model` and
type the name.

Any of these name forms resolve: a bare alias (`sol`, `terra`, `luna`, `astra`), a
version pin (`sol-6.1`), an effort suffix (`sol-high`, `sol-6.1-ultra`), or the
raw upstream slug (`gpt-6.1-sol`). Effort composes with any of them and is
clamped to what that model actually supports.

**Where the effort comes from.** An explicit suffix wins. Without one, utraque
reads the `output_config.effort` Claude Code puts in the request body (`low`,
`medium`, `high`, `xhigh` or `max`), so an agent file can name a bare `sol`,
`astra`, `luna`, `deepseek-flash` or `deepseek-v4-pro` and still get the effort
its `effort:` line (or `/effort`) chose. Without either, the leg's default
applies (the catalog's `default_reasoning_level` on Codex; DeepSeek's own
default, `high`). The precedence is suffix, then body, then default, and the
request line's `effort_source` says which one won. A body effort utraque does not
recognise is ignored. The Anthropic leg forwards the body untouched, so Claude
sees `output_config` exactly as Claude Code wrote it.

On the Codex leg the chosen level is clamped to what the model's live catalog
lists: a level the model lacks drops to the nearest one below it (`max` on a
model that tops out at `xhigh` is sent as `xhigh`), or rises to the lowest one if
the request sits below all of them. If the catalog is unreachable the level is
sent as asked. `ultra` is a Codex setting (maximum effort plus delegation to
sub-agents), not a level the backend takes, so utraque resolves it as the Codex
CLI does: to the model's `multi_agent_reasoning_effort` (`xhigh` on the models
that set one), otherwise to `max` or the highest level below it. The catalog's
`persistent` level, meant for runs of up to 24 hours, is not offered. On the
DeepSeek leg the endpoint takes only `low`, `high` and
`max` in `output_config.effort`
([thinking mode](https://api-docs.deepseek.com/guides/thinking_mode)), and
utraque applies DeepSeek's documented folding itself: `low` runs `low`;
`medium`, `high` and `xhigh` run `high`; `max` and `ultra` run `max`. A DeepSeek
model name takes no effort suffix, so the body is its only explicit source.

**3. The `/model` picker** — *not available if you took the required context
window fix, and you should.* The two settings are mutually exclusive. Claude
Code gates gateway discovery on four conditions, and the third is the same
predicate `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL` flips:

```js
if(!CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY) return false;
if(providerKind() !== "firstParty")            return false;
if(assumeFirstPartyBaseURL())                  return false;   // <-- here
if(!ANTHROPIC_BASE_URL)                        return false;
return true;
```

Telling the client to treat this proxy as first-party also tells it there is no
gateway to interrogate, so it never calls `GET /v1/models` and no GPT rows
appear in the picker — whatever `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY` is
set to. That is the right trade: the picker is a convenience, while the context
clamp costs 800,000 tokens on every Claude model and can hang a long session.

Typed names and agent frontmatter never depended on discovery and are
unaffected, which is why they are listed first. The merged catalog is still
served and is still useful to any client that does ask for it.

### Tool schemas on a GPT or DeepSeek route

The Codex and DeepSeek backends both validate every tool's parameter schema
before a model runs, and each accepts its own regex dialect, narrower or
merely different from the patterns Anthropic clients send. A tool whose
pattern uses a form the backend rejects fails every request on that route
with `Invalid schema for function ... is not a 'regex'`. Claude Code's
Artifact tool trips both: its `field` pattern has lookahead and a `\p{Cc}`
Unicode class, which Codex rejects (lookahead currently reports a more
specific `Invalid JSON schema: regex lookaround is not supported`), and its
`file_paths` pattern has a `\0`, which DeepSeek rejects.

Both legs run the same schema walker, parameterized by a per-backend dialect
(`internal/toolschema`). Each pattern is either rewritten to the spelling the
backend accepts or, where no compatible spelling exists, dropped from the
schema with its original text appended to the property's description so the
constraint remains in the tool declaration. A dropped pattern is no longer
enforced by backend schema validation, so callers or tool implementations that
require enforcement must validate the input themselves. An untouched schema is
forwarded with its content unchanged: the leg re-encodes the request with Go's
`encoding/json`, which keeps key order and number spelling but compacts
whitespace and escape spellings, so what changes is the formatting, never the
constraint.

**Codex dialect.** Unicode property classes become explicit codepoint ranges
from Go's own Unicode tables, `(?<name>…)` becomes `(?P<name>…)`, `\k<name>`
becomes `(?P=name)`, `\z` becomes `\Z`, and `\x{HHHH}` becomes `\uHHHH`.
Lookaround (`(?=...)`, `(?!...)`, `(?<=...)`, and `(?<!...)`) is dropped
because Codex schema validation rejects it. Atomic groups, possessive
quantifiers, `\Q…\E`, POSIX classes, and a property-class expansion that would
run to hundreds of ranges are also dropped.

**DeepSeek dialect.** The engine is a Rust one with fancy-regex extensions, so
it accepts most of what Codex rejects — lookaround, atomic groups, possessive
quantifiers, `\p{…}` by name, `(?<name>…)`, `\k<name>`, POSIX classes, `\G`,
and the `x` and `u` inline flags all pass through untouched. What it rejects
was established empirically, one pattern per request against the live
endpoint: `\0` (read as a backreference outside a class and refused inside
one) is rewritten to `\x00`, and `\0` followed by octal digits to the matching
`\xHH`; `\Z` becomes `\z` (the reverse of the Codex rewrite); `\p{^Name}`
becomes `\P{Name}`; and inside a bracket expression a bare `[` is escaped,
because the engine reads it as a nested class, as is each `&` or `~` that is
followed by another, which it reads as a set operator. `\C`, `\R`, `\Q…\E`,
`\N{…}`, `\o{…}`, `\g<…>`, unknown letter escapes such as `\y`, and a numbered
backreference inside a class are dropped.

The translation log line for either leg names each rewritten node as
`rewritten_patterns` and each dropped one as `dropped_patterns`, in
`Tool.properties.field` form.


### Unattended, on demand (macOS)

`utraque` does not need to be a resident daemon. launchd can hold the listening
socket and start the process only when a connection actually arrives; after an
idle hour `utraque` exits and launchd starts it again on the next request, which
the client never notices.

```sh
go build -o bin/utraque ./cmd/utraque
(umask 077; openssl rand -hex 16 > ~/.utraque-token)
deploy/install.sh --local-token-file ~/.utraque-token --codex-executable codex
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hughescr.utraque.plist
```

`--local-token-file` is optional (as is `--local-token`, which takes the value
directly) and writes `UTRAQUE_LOCAL_TOKEN` into the plist; pair it with
`ANTHROPIC_CUSTOM_HEADERS` as shown above, and if you omit it understand what
you are choosing — without it any local process can spend the configured Codex
subscription or DeepSeek prepaid balance and read whatever local usage history
and available provider quota or balance data the provider report can collect.
Anthropic requests and live Anthropic usage readings still require the caller's
own bearer credential.

`deploy/install.sh` writes `~/Library/LaunchAgents/com.hughescr.utraque.plist`,
creates `~/Library/LaunchAgents` and `~/Library/Logs/utraque` if they are
missing, and prints the commands, including the `sudo` one that sets up log
rotation; it never runs `sudo`, and never runs `launchctl` unless you pass
`--load`.
Remove it again with `deploy/uninstall.sh --unload`. See
[`deploy/README.md`](deploy/README.md) for the options, how to verify it, and
what to check when it misbehaves.

Started any other way — `go run ./cmd/utraque`, a terminal, your own supervisor —
`utraque` binds `UTRAQUE_LISTEN` itself and never self-exits, because nothing
would be there to bring it back.

## Configuration

Configuration is environment variables only — every one `UTRAQUE_`-prefixed,
except the Codex CLI's own `CODEX_HOME` and DeepSeek's conventional
`DEEPSEEK_API_KEY`. An empty value counts as unset, so a
default cannot be overridden to the empty string. Anything invalid fails at
startup with a named error rather than being quietly ignored.

This is the whole surface.

The four upstream URLs — `UTRAQUE_ANTHROPIC_BASE_URL`,
`UTRAQUE_DEEPSEEK_BASE_URL` (which also decides the DeepSeek balance endpoint),
`UTRAQUE_CODEX_BASE_URL` and `UTRAQUE_CODEX_TOKEN_URL` — each receive a
credential, so each must be `https://`. Plain `http://` is accepted only for a
`127.0.0.0/8` address, `[::1]` or `localhost`, where the bytes never leave the
machine. Anything else fails startup with an error naming the variable, and the
error never echoes the configured value. A private plain-`http` gateway on
another host needs TLS in front of it, or a local tunnel or port-forward with the
variable pointed at `http://127.0.0.1:<port>`.

### Server

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_LISTEN` | `127.0.0.1:8317` | The `host:port` to bind. `ANTHROPIC_BASE_URL` must use its port, with `127.0.0.1` or `localhost` as the host on a loopback listener. Under launchd it is not used to bind (launchd's socket is), but it is still validated and logged at startup. It does not affect which `Host` names are accepted. Binding off loopback needs `UTRAQUE_LOCAL_TOKEN`; see *Browsers, Host names and non-loopback listeners*. |
| `UTRAQUE_LOCAL_TOKEN` | *(none)* | Shared secret, required in `X-Utraque-Token` on every request except `/healthz`, which without it returns only `status`, `version` and `uptime_s`. Required when any listener is not loopback; recommended on otherwise: without it, any local process can spend the configured Codex subscription or DeepSeek balance and read whatever provider-report data is available. Anthropic operations still require the caller's own bearer credential. Generate it randomly (`openssl rand -hex 16`); the startup log shows the first four bytes of its unsalted SHA-256. |
| `UTRAQUE_MAX_BODY_BYTES` | `67108864` (64 MiB) | Largest request body accepted. |
| `UTRAQUE_UPSTREAM_IDLE_TIMEOUT` | `120s` | Bounds the wait for an upstream's first byte **and** silence within a stream, so a stalled SSE response cannot pin a request forever. There is deliberately no overall request timeout: a legitimate stream can run for many minutes. |
| `UTRAQUE_LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error`. |
| `UTRAQUE_LOG_FORMAT` | `json` | `json` \| `text`. |
| `UTRAQUE_LOG_FILE` | *(stderr)* | File to append the log to instead of stderr. A leading `~/` is expanded; the file and its directory are created if absent, and the file's mode is set to `600` even if it already exists. It stays open, and is opened again by name on `SIGINFO` (macOS) or `SIGHUP` (elsewhere), which a log rotator sends after renaming it. A record that cannot be written there goes to stderr. A path that cannot be opened, or is not a regular file, is a warning and not a startup failure: the log goes to stderr until a later signal finds the path usable. `deploy/install.sh` sets it for launchd. |
| `UTRAQUE_PID_FILE` | *(none)* | File that holds the process id while `utraque` serves, so a log rotator knows where to send that signal. A leading `~/` is expanded, and the mode is set to `600`. It is written once the listener is held, so a second instance that cannot bind leaves it alone, and it is emptied, not deleted, on exit. Naming the same file as `UTRAQUE_LOG_FILE` fails startup. Needs `UTRAQUE_LOG_FILE`: without it there is nothing to reopen, so no pid file is written and a warning says so. `deploy/install.sh` sets it for launchd. |

### Anthropic leg

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_ANTHROPIC_BASE_URL` | `https://api.anthropic.com` | Where the passthrough forwards. Rejected at startup unless it is `https` (or `http` on loopback), and if it carries userinfo, a query or a fragment — a credential must never ride in a configured URL. |

### DeepSeek leg

| Variable | Default | What it does |
| --- | --- | --- |
| `DEEPSEEK_API_KEY` | *(none)* | Conventional DeepSeek API key variable. Never forwarded from the incoming request and never rendered in config or logs. |
| `UTRAQUE_DEEPSEEK_API_KEY_FILE` | *(none)* | Path to a plain private key file. A leading `~/` is expanded. When set, it wins over `DEEPSEEK_API_KEY` and any read failure is fatal rather than falling back to a different credential. For launchd, add this variable to the plist because launchd does not inherit the shell environment. |
| `UTRAQUE_DEEPSEEK_BASE_URL` | `https://api.deepseek.com/anthropic` | DeepSeek's documented Anthropic-format endpoint. The override exists for hermetic testing and private compatible gateways; in normal use, leave it alone. Must be `https` (or `http` on loopback); credential-bearing URLs are rejected. |

### Codex/GPT leg

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_CODEX_AUTH_FILE` | `$CODEX_HOME/auth.json`, else `~/.codex/auth.json` | The Codex login token — the same file the Codex CLI reads and writes. A leading `~/` is expanded. |
| `CODEX_HOME` | *(unset)* | The Codex CLI's own variable, honoured unprefixed so pointing both tools at one directory works. |
| `UTRAQUE_CODEX_CACHE_FILE` | `<user cache dir>/utraque/models_cache.json` | `utraque`'s **own** catalog cache. Never the Codex CLI's `models_cache.json`. An empty value counts as unset, so the default applies; the catalog runs memory-only only when no user cache directory can be determined. The record carries the account scope (a SHA-256 derived from the account id, never the id) and the backend endpoint, next to the CLI-shaped `client_version`, `etag`, `fetched_at` and `models`. A record without them, or written for another account or endpoint, is ignored and replaced on the next successful fetch. An older binary reads the new record but ignores the scope, so delete this file when downgrading if its contents must not be reused across logins. |
| `UTRAQUE_CODEX_BASE_URL` | `https://chatgpt.com/backend-api/codex` | The backend root used for both the model catalog and inference. It exists so the test suite can aim the leg at a fake upstream; in normal use, leave it alone. Must be `https` (or `http` on loopback). |
| `UTRAQUE_CODEX_TOKEN_URL` | `https://auth.openai.com/oauth/token` | Where a refresh token is exchanged. Must be `https` (or `http` on loopback). |
| `UTRAQUE_CODEX_REFRESH_SKEW` | `2m` | Refresh pre-emptively once the access token is this close to expiry. |
| `UTRAQUE_CODEX_LOCK_TIMEOUT` | `10s` | How long a refresh waits for the cross-process advisory lock on `auth.json` before giving up. The lock is utraque's own (`auth.json.lock`); a writer that does not take it is only caught best-effort (see *How it works / credentials*). |
| `UTRAQUE_CODEX_TRANSPORT` | `auto` | `auto` \| `std` \| `utls`. See *Transport* below. A typo is a startup error, never a silent fallback. |
| `UTRAQUE_CODEX_CLIENT_VERSION` | detected from `UTRAQUE_CODEX_EXECUTABLE --version` | Sent as the `client_version` query parameter on every model-catalog request. Discovery is bounded and requires `codex-cli <semantic-version>` on stdout; startup fails if discovery cannot supply a real version, because stale versions can hide newly released models. Set this explicitly to bypass executable discovery. |

The discovered Codex version follows Codex CLI upgrades without a restart.
Before each model-catalog fetch, utraque stats the Codex executable — its
`PATH` lookup, symlink target, size, modification time and inode — and re-runs
`--version` only when one of those changed, or when an hour has passed since
the last run (a backstop for an install whose visible file does not change on
upgrade). A changed version is logged once at INFO (`codex client version
changed`, with `previous_client_version` and `client_version`), and the next
catalog fetch is unconditional: the held ETag validated the list served to the
old version, so it is not offered, and the new version's list replaces it. If
re-discovery fails at runtime, the last good version stays in use, a WARN line
says why, and the fetch goes ahead.

The check rides on catalog revalidation, which is demand-driven, so there is
no fixed deadline. The catalog is only re-fetched when something reads it
after its five-minute TTL has lapsed — an inference request on a GPT route or
a model-picker open — and that first stale read still returns the old list
while the refresh runs in the background; the read after it sees the new one.
An idle daemon keeps the old list until such a read arrives. An install whose
visible file does not change on upgrade (a wrapper script that runs a package
runner, say) is only re-checked by the hourly backstop, so its new version can
take up to an hour longer to reach the catalog. (Before this, the version was discovered once at startup and a CLI
upgrade needed a utraque restart.) An explicit `UTRAQUE_CODEX_CLIENT_VERSION`
bypasses discovery entirely — the executable is never run or even stat'ed for
it — and remains in force until the override is changed or removed.
`/healthz` reports the version in use as `codex_catalog.client_version`.

`codex --version` runs with an allow-listed environment, not utraque's own, so
utraque's secrets (the local token, an environment-sourced DeepSeek key) are never
passed to it. The child gets `HOME`, `PATH`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`,
`LANG`, `LC_ALL`, `LC_CTYPE`, `CODEX_HOME`, the XDG base directories
(`XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, `XDG_STATE_HOME`),
`SSL_CERT_FILE`, `SSL_CERT_DIR`, `N_PREFIX`, `PNPM_HOME`,
`BUN_INSTALL`, `NODE_PATH`, and the version-manager families `NVM_*`, `VOLTA_*`,
`FNM_*`, `ASDF_*`, `MISE_*` and `NODENV_*` — but never a name ending in `_TOKEN`,
`_KEY`, `_SECRET` or `_PASSWORD`. A Codex that needs any other variable to start
fails the probe although it works in your shell; set `UTRAQUE_CODEX_EXECUTABLE`
to the real binary or set `UTRAQUE_CODEX_CLIENT_VERSION` to skip the probe.

### Routing

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_ROUTING_ALIAS_OVERRIDES` | *(none)* | Comma-separated `<slug>=<codename>:<version>[:<modifier>]` entries, e.g. `gpt-5.3-codex-spark=spark:5.3`. The short-name grammar assumes a slug looks like `gpt-<version>[-<one tail token>]`; anything else needs an override to be reachable by a short name. It is the escape hatch for a newly-shipped irregular slug, so a model becomes routable without a new build. A malformed entry fails startup — a typo here means a model that silently does not route. |

### Unattended operation

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_IDLE_TIMEOUT` | `1h` under launchd, off otherwise | How long the process may sit idle before self-exiting, as a Go duration. Setting it wins in both directions, and `0` means never exit. A request still running holds the timer open, so a long streamed answer can never be cut off by an idle exit. A request that arrives in the instant after the deadline fires is answered `503` rather than started, since the drain that has already begun could not see it through; under launchd the retry restarts the daemon. |
| `UTRAQUE_LAUNCHD_SOCKET` | `Listener` | The `Sockets` key in the plist whose descriptors `utraque` adopts. Must match the plist. |

### Provider reporting

These settings feed the loopback-only provider report, served at
`GET /utraque/providers/v2` (schema 2) and, frozen and deprecated, at
`GET /utraque/providers/v1` and its original path `GET /v1/utraque/providers`
(schema 1). See *Provider report* below for the documents themselves.

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_CCUSAGE_EXECUTABLE` | *(none)* | Direct path to an installed native `ccusage` binary. When set, this takes precedence over the package runner. Homebrew users can set `/opt/homebrew/bin/ccusage` after `brew install ccusage`. Utraque never downloads or updates it. |
| `UTRAQUE_CCUSAGE_RUNNER` | `bunx` | Package runner used when no native executable is set. |
| `UTRAQUE_CCUSAGE_VERSION` | `latest` | `ccusage` package version requested through the runner. The resolved version is recorded in each report. |
| `UTRAQUE_CODEX_EXECUTABLE` | `codex` | Codex executable queried at startup for the model-catalog client version, and re-queried when it changes on disk (see `UTRAQUE_CODEX_CLIENT_VERSION` above); also used for the report's isolated, short-lived app-server query. It uses the same credential source as inference. Under launchd, configure an absolute path because its `PATH` is intentionally narrow. |
| `UTRAQUE_PROVIDER_REPORT_CACHE_TTL` | `30s` | Lifetime of one coherent local-history and live-quota snapshot. Was `UTRAQUE_PROVIDER_CACHE_TTL`, which is still read as a deprecated alias for one release: it applies only when the new name is unset, and using it logs a WARN line naming both. |
| `UTRAQUE_PROVIDER_REPORT_TIMEOUT` | `90s` | Overall deadline for an on-demand report collection. Was `UTRAQUE_PROVIDER_TIMEOUT`, a deprecated alias on the same terms. |
| `UTRAQUE_CLAUDE_PLAN` | *(none)* | Optional operator-supplied Claude plan label. It is reported as configured metadata, not provider-confirmed data. |
| `UTRAQUE_CLAUDE_PLAN_MULTIPLIER` | *(none)* | Optional positive operator-supplied plan multiplier. There is deliberately no assumed default. |

The startup `listening` line's `config` group renders the two timing values
as `provider_report.cache_ttl` and `provider_report.timeout` (they were
`reporting.cache_ttl` and `reporting.timeout` before the variables were
renamed to match).

Errors about these two values name a variable, and which one depends on the
kind of error. A value that does not parse as a duration is reported against
the variable that was actually read, so `UTRAQUE_PROVIDER_CACHE_TTL=forever`
fails with `config: UTRAQUE_PROVIDER_CACHE_TTL: time: invalid duration
"forever"` and points at the line to fix. A value that parses but is not
positive fails validation of the loaded configuration, which no longer knows
where the value came from, so it is always reported against the canonical
name: `UTRAQUE_PROVIDER_TIMEOUT=0` fails with `config:
UTRAQUE_PROVIDER_REPORT_TIMEOUT must be positive`, the variable you should be
setting anyway. (Both validation errors named the old variables before the
rename.)

The native ccusage executable avoids a Bun/Node runtime dependency. The default
remains `bunx ccusage@latest` for installations that do not set a native path.
ccusage availability is checked on the report request. Codex availability is
checked at startup unless `UTRAQUE_CODEX_CLIENT_VERSION` is set explicitly.
This startup requirement applies even when you intend to use only non-Codex
routes. A launchd host that deliberately has no Codex executable must add the
explicit override to the generated plist as described in
[`deploy/README.md`](deploy/README.md#codex-free-launchd-hosts).

### Observability

| Variable | Default | What it does |
| --- | --- | --- |
| `UTRAQUE_TRACE_DIR` | *(off)* | Writes per-request trace dumps here. See [Logging and traces](#logging-and-traces): a trace holds the conversation, so it has its own switch rather than being reachable by raising the log level. |

Not configurable by environment today: the model picker's own knobs
(`catalog_mode`, the alias-emission strategy, the id template). They are
code-level options with working defaults — the ones described under *The
model picker* — and nothing reads an environment variable for them yet. Do not
go looking for a `UTRAQUE_DISCOVERY_*` key; there isn't one.

## Transport

`UTRAQUE_CODEX_TRANSPORT` chooses which TLS stack the **Codex leg** dials
`chatgpt.com` with. The Anthropic leg is always the standard library: it is the
sanctioned half, nothing there fingerprint-gates anyone, and dressing it up as a
browser would be dishonest for no benefit.

| Value | Behaviour |
| --- | --- |
| `auto` (default) | Start on the standard library; switch to uTLS once, permanently, the first time the upstream answers with a bot/TLS gate. No cost while no gate exists, no outage if one appears. |
| `std` | Standard library only. The stack the whole proxy was built and live-verified against, and the only one that honours `HTTP_PROXY`/`HTTPS_PROXY`. |
| `utls` | Always present a Chrome-shaped TLS ClientHello. Only the handshake differs — no forged browser headers, and the `originator` stays honestly `codex_cli_rs`. |

A hand-rolled TLS stack is a strictly larger attack surface, which is why uTLS
is never the starting point. The three inference legs use two transports: Anthropic
and DeepSeek share one connection pool, while Codex has the other, so a switch on
the Codex side cannot disturb an in-flight Anthropic or DeepSeek stream. The
Codex model catalog dials on the Codex transport too — `{base}/models` and
`{base}/responses` are the same host — so a flip carries the picker and the
effort clamping with it instead of leaving them gated. `/healthz` reports **both**
transports (`anthropic`, shared with DeepSeek, is always `std`; `codex` is the one
that can move), read fresh each time, because `auto` can change it mid-process.
The per-request `transport` field is recorded by the leg that dispatched the
request, immediately before it goes out, so the request that trips a gate reads
`std` and its successor reads `utls`. The startup configuration record, and
the `WARN` written when the Codex leg starts on a non-standard transport, log
the configured MODE (`auto`, `std`, or `utls`) as `codex.transport_mode` (it
was `codex.transport`), which is distinct from that per-request `transport`
key and from `/healthz`'s live kind.

## Logging and traces

The log goes to stderr, or to the file `UTRAQUE_LOG_FILE` names. Under launchd
that file is `~/Library/Logs/utraque/utraque.log`, and panics and errors from
before the logger exists go to `utraque.stderr.log` beside it. utraque does not
rotate its own log: macOS's newsyslog does, once you run the `sudo` command
`deploy/install.sh` prints, and then signals utraque to reopen the file. See
[Log files and rotation](deploy/README.md#log-files-and-rotation).

One structured line per request (`msg` = `request`), carrying `request_id`,
`method`, `path`, `status`, `req_bytes`, `resp_bytes`, `ttfb_ms`, `total_ms`, `route` (`anthropic`, `codex`,
`deepseek`, or `discovery`), `client_model`, `upstream_model`,
`effort_requested`, `effort_source`, `effort_applied`, `stream`, `upstream_status`,
`output_tokens`, `input_tokens`, `cache_read_input_tokens`,
`cache_creation_input_tokens`, `estimated_input_tokens`, `stop_reason`,
`interrupted`, `transport`, `err` when there was one, and a `headers` group
holding the four allowlisted request headers by value and, under
`headers_withheld`, the names of every other header that arrived (see
*Redaction* below).

`effort_requested` is the reasoning effort the client asked for: the
`-<level>` suffix on the model name or, failing that, the request body's
`output_config.effort`, and nothing else. A request that names neither logs an
EMPTY `effort_requested` — the key is present on every routed request,
Anthropic and DeepSeek included, and an empty value means "the client asked
for none", never a default the router resolved (the `anthropic-beta`, config
and catalog fallbacks are applied later, by the Codex translator, and show up in
`effort_applied`). `effort_source` says which of those it was: `suffix`,
`body`, or `default` (nothing named an effort; also what every Anthropic line
reads, because that leg forwards the body untouched). Only a request that never
routed, such as a `/healthz` poll, lacks the keys. `effort_applied` is the
effort actually sent upstream after those fallbacks and the clamp (Codex: the
catalog clamp; DeepSeek: the `low`/`high`/`max` folding). It is absent on
Anthropic lines, on a DeepSeek line whose request named no effort, and on a
Codex request that failed before translation, and once known it is emitted even
when empty (a Codex translation that sent no reasoning effort at all). So an
unsuffixed `sol` request reads `effort_requested="" effort_source=default
effort_applied="low"` when the catalog default is `low`, and the same request
with `output_config.effort` of `xhigh` on a model that lacks it reads
`effort_requested=xhigh effort_source=body effort_applied=high`. (Both replaced a single `effort` field that meant
the requested value before translation and the applied value after it.)

At DEBUG the dispatcher also writes a `routed` record carrying `route`,
`client_model`, `upstream_model`, `effort_requested` (the suffix or body value,
empty when the request named none), `effort_source` (`suffix` or `body` when the
request named an effort, otherwise `""` — the router never resolves the other
sources) and `stream`.
(`route` was `backend`, and `effort_requested` was `effort`, before the
log-schema change that aligned the record with the request line.) The Codex
leg's own DEBUG records are listed under *Prompt caching* (the translation
record) and below (the stream record).

Two of those fields earn their place by being *differences*. `upstream_status`
is the status the BACKEND gave, which is not always the one you were answered
with — an upstream 200 whose body carried no events becomes a 502 downstream,
and an upstream 401 (a challenge page is a 502 instead) becomes a refresh and,
for the same account, one retry. `interrupted` separates "you hung up" from "it
broke", so a cancelled turn never reads as an incident.

On the Codex and DeepSeek legs, `input_tokens`, `cache_read_input_tokens` and
`cache_creation_input_tokens` are the three components of the prompt under
Anthropic semantics, and the whole prompt is their sum. `input_tokens` is the
UNCACHED part billed at full price, `cache_read_input_tokens` the part served
from the cache, and `cache_creation_input_tokens` the part written into it, so
the hit rate is `cache_read_input_tokens / (input_tokens +
cache_read_input_tokens + cache_creation_input_tokens)`. The DeepSeek leg
reports all three from the upstream's own usage block. The Responses API
reports its `input_tokens` inclusive of the cached count and reports no
cache-write count at all; the translator subtracts the cached part out, so the
Codex leg's logged counts do not double count it, and its
`cache_creation_input_tokens` is the `0` the client was told. In a healthy
agentic loop the cached count tracks the prompt as the conversation grows and
`input_tokens` stays small. A cached count that stays FLAT while `input_tokens`
climbs means the replayed history has stopped matching what the model saw, and
every turn is paying full price for the whole conversation — see *Prompt
caching*.

`estimated_input_tokens` is the prompt count utraque computed locally and
seeded into `message_start` before the backend reported the real usage. It is
designed to be a lower bound of the billed prompt, so the invariant to watch is
`estimated_input_tokens <= input_tokens + cache_read_input_tokens`; a line that
breaks it is one on which ccusage's per-message dedup could have kept the seed
instead of the truth — see *Token counts and the message_start seed*.

**Redaction is by allowlist.** Exactly four request headers may be logged with
their values — `anthropic-version`, `anthropic-beta`, `content-type`,
`user-agent`. Every other header is named but never valued — the header group
lists them under `headers_withheld`, the same key the trace manifest uses (it
was `redacted` before the log-schema change) — so the shape of a request stays
debuggable without its contents being disclosed. "Redacted", and the
`[REDACTED]` marker, are reserved for a VALUE that was substituted: a withheld
header was never valued in the first place. `Authorization`,
`x-api-key`, `access_token`, `refresh_token` and `id_token` cannot be logged:
the slog handler is wrapped in a scrubber that blanks any attribute whose key
names a credential — including under a namespacing prefix, so `codex_token` is
blanked by the same rule as `token`, while a count like `output_tokens` is not —
and rewrites any credential-shaped value (a bearer token, a JWT, an `sk-` key, a
token field in a JSON body or query string) before it can reach the output. A
Codex `account_id` logged as an attribute appears only as a hash prefix; an
account id echoed inside upstream error text is removed only when it is at
least 4 bytes long (see below).

Be precise about what that buys. The header layer is a true allowlist: a header
not on the list of four is never valued, whatever it holds. The attribute layer
is a denylist over names plus a shape-matching backstop over values, so a call
site that both invented an un-denied key *and* put a credential of an
unrecognised shape under it would get through. No call site does, and the tests
say so; it is a rule enforced at the edge, not a type system.

Be equally precise about what reaches a log. Normal logs carry request metadata
and no request or response body content. Debug-level records add diagnostic
metadata that comes from the request, such as tool names and schema paths. An
error summary can carry upstream-derived text: the request line's `err` can hold
an upstream error message of up to 512 characters, which goes through the
scrubber like every other string, on the log path and on the trace path alike.
Opt-in trace files, below, are the only place a conversation is written.

The scrubber's JSON-field pattern honours escaped quotes, and an unterminated
value is redacted to the end of the input.

**Trace dumps** are the exception, and they are behind their own switch. Setting
`UTRAQUE_TRACE_DIR` writes `<stem>.request.json` for every request, and — for a
Codex request that got as far as opening a stream — `<stem>.upstream.sse` and
`<stem>.downstream.sse` beside it (a non-streaming answer lands in
`<stem>.downstream.json`). An Anthropic passthrough, a `/healthz` poll, a
`/v1/models` open, or a Codex request that failed before the stream opened leave
the manifest alone. The same scrubber is applied, manifest included, so a
trace is scrubbed for credential shapes only, not anonymised. A credential
cannot be split across a write boundary: the writer holds a possible credential
back until it can be recognised. A credential-shaped value with no newline that
runs past 1 MiB cannot be resolved, so the rest of that trace stream is replaced
by `[REDACTED]`; the live response is unaffected. Traces are source material
for test fixtures: the bytes received and the bytes sent, side
by side, can turn a translation bug into a reproducible case. **A trace holds
the prompt text and the model's output in the clear**, which is why enabling it
logs a loud `WARN` at startup.

A caller may supply `X-Request-Id`; when accepted, it is logged as
`request_id`, and a filesystem-safe form of the id plus a short hash names the
trace files: the `<stem>` is the id with every byte outside `[A-Za-z0-9_-]`
replaced by `_`, a hyphen, and the first eight hex characters of the id's
SHA-256, so `req/1` traces to `req_1-388947b8.request.json` while `req.1`,
which sanitises to the same `req_1`, gets a different hash and its own files.
(Without the hash, the second of two such requests would overwrite the first's
dump.) The manifest's `request_id` is the raw id; a trace-write failure is
logged with `request_id` (raw) and `trace_stem` side by side. Utraque echoes
the chosen request id in the separate `X-Utraque-Request-Id` response header,
leaving a passthrough response's `X-Request-Id` available to Anthropic. An id
that is itself credential-shaped is refused and a generated one used instead.
That is a backstop and not a guarantee: an opaque high-entropy string is
exactly what a request id looks like.

**Debug response headers.** Each non-passthrough leg stamps its own debug headers before it commits a response: Codex and DeepSeek Messages responses set `X-Utraque-Route` (`codex` or `deepseek`) and `X-Utraque-Model` to the upstream model actually requested. Anthropic passthrough responses set neither header. Locally estimated `/v1/messages/count_tokens` responses set `X-Utraque-Token-Count-Method`: DeepSeek reports `estimated; estimator=chars/4`, while Codex reports `estimated; estimator=o200k_base`. The `X-Utraque-*` namespace is reserved: a caller's or an upstream's header in it is never forwarded in either direction, so every such header a client sees was set by the proxy.

**Other per-request records.** The Codex leg writes one record per stream at
DEBUG (`codex stream translated`) or, when the translator met event types it
does not recognise, at INFO (`codex stream carried unrecognised event types`),
carrying `upstream_model`, `effort_requested`, `effort_applied`, `started`,
`terminated`, `errored` and, on the INFO form, `unknown_events` (the total) and
`unknown_event_types` (the per-type map) — the same spelling `/healthz`'s
`codex_stream` block uses. (Before the log-schema change `unknown_events` was
the map, and the record carried no effort.) On this record and the translation
record, `effort_requested` is the level the translator chose by precedence
(suffix, then body, then `anthropic-beta`, config and the catalog default)
before clamping, so it equals the request line's `effort_requested` whenever the
request named an effort and names the fallback otherwise; `effort_applied` is the level sent,
the same value the request line carries. Both are always present on the
stream record, empty when the translation sent no effort. A Codex call that
fails before its response starts is logged with `class` (`auth`, `rate_limit`,
`server_error`, `terminal`, `gate`, `network`, `timeout`), `upstream_status`
and `status`; `server_error` — an upstream 5xx — was spelled `upstream` before
the log-schema change. The error TEXT of such a failure, which is what the
request line's `err` and the trace manifest's `summary.err` carry, still reads
`codex responses: upstream (HTTP 5xx): …`; only the `class` attribute was
renamed. The Anthropic leg's sanitizer logs `stripped synthetic thinking
blocks` with `thinking_blocks_removed` (an int; it was `dropped`).

Every error the proxy produces itself, and every Codex or catalog failure it
renders from an upstream status, is an Anthropic error envelope whose `type`
is one of the values on the published
[Claude API errors](https://platform.claude.com/docs/en/api/errors) page: 400
`invalid_request_error`, 401 `authentication_error`, 402 `billing_error`, 403
`permission_error`, 404 `not_found_error`, 409 `conflict_error`, 413
`request_too_large`, 429 `rate_limit_error`, 500 `api_error`, 504
`timeout_error` (official, not a utraque extension) and 529
`overloaded_error`. A 402 and a 409 rendered from an upstream status are
`billing_error` and `conflict_error`; both were `api_error` (and, on a Codex
rejection, `invalid_request_error`) before the taxonomy was checked against
that page.

The detail a Codex failure shows the client is scrubbed: the Codex access token
and account id are removed from upstream error text (a credential value is
removed by exact match only when it is at least 4 bytes long), an unexpected
redirect is reported without its target, and a network or TLS failure shows its
classification without the raw cause. Error text that arrives inside an
already-open stream (a `response.failed` or `error` event) gets the same
treatment as an HTTP error body: the credential that signed that request and
its account id are removed, credential-shaped text is scrubbed and the upstream
detail is capped at 512 runes (the cap applies to that detail, not to the whole
message utraque renders around it). A message ending in the first 16 or more
bytes of the access token has that fragment removed too. The same holds for the DeepSeek leg's
error envelope and its in-stream `error` event (see *How it works /
credentials*) and for catalog failures on `/healthz`.

That is a guarantee about error messages and logs. It does not reach the
content of a successful completion, which is relayed unscrubbed, or an opt-in
trace, which is scrubbed for credential shapes only. Removal of a
known credential matches its exact text, so an encoded or otherwise transformed
copy is caught only if it has a credential's shape. A DeepSeek non-streaming
`2xx` response whose JSON body is itself an error object is relayed as received.

## Prompt caching

The Codex backend caches a prompt prefix and bills the cached part at a
discount. The cache is automatic — nothing turns it on — but it only pays out
while the conversation utraque replays still matches the token sequence the
model actually saw, and that sequence includes the **reasoning items** the model
emitted. Replay an assistant turn without them and the prefix diverges at the
first assistant message, so the hit stops there and never grows again: every
later turn re-reads the whole conversation at full price.

That is not hypothetical. Before this was fixed, real sessions ran at an 11.7%
cache hit rate — 246M prompt tokens in total, of which 28.7M were cached — while
the Codex CLI on the same backend runs at 95–99%. (Those figures were measured
when the log still carried the Responses API's inclusive `input_tokens`; under
today's Anthropic-semantics log the same sessions would read 217M uncached
against 28.7M cached, and the rate is `cached / (input + cached)` — the same
11.7%.) The tell was a `cache_read_input_tokens` pinned at exactly the same
number, turn after turn, while the prompt climbed from 56k to 113k.

Four things keep the prefix matching.

**The system prompt goes first.** It is sent as a developer message at the start
of the input, not in the top-level `instructions` field. From GPT-6.2 on, OpenAI
[places `instructions` after the input](https://developers.openai.com/api/docs/guides/prompt-caching)
and bills them uncached on every request. The Codex CLI does the same.

**Reasoning replay.** Every request asks for
`include: ["reasoning.encrypted_content"]`. Under `store:false` — which utraque
always sends, because it keeps no conversation on the backend — that encrypted
blob is the only form of a reasoning item that can be replayed at all. utraque
is stateless per request, so the blob has to come back from the client: it rides
in the signature of the synthetic thinking block utraque already mints for every
reasoning item, the client replays that block in the next turn's history, and
the request translator turns it back into a reasoning input item. The
Anthropic-leg sanitizer strips these blocks before they could reach Anthropic,
which signs its own thinking blocks and rejects one it did not issue.

A blob that does not come back is a cache miss, never a broken request. A
thinking block from a Claude turn, or one of ours minted before its encrypted
content arrived, is dropped exactly as before and counted as
`reasoning_unreplayable` on the translation log line.

**`prompt_cache_key`.** The backend routes a request to whichever machine holds
its cached prefix by hashing the prompt's opening tokens, and spills elsewhere
when one prefix draws too much concurrent traffic — which is what a fleet of
subagents looks like. The key makes that routing explicit. It hashes exactly the
part of a request that does not change as a conversation grows: the model, the
system prompt, the tool declarations, and the opening conversation item.

**The client's billing header is dropped.** Claude Code prepends a system block
carrying its own billing metadata for Anthropic, including a `cch` value that
changes on every turn. It sits first, so left in it would change the opening
tokens of every prompt and invalidate the cached prefix from its first token —
no amount of reasoning replay further down would matter. It is addressed to
Anthropic's billing system and means nothing to the Codex backend, so the Codex
leg drops it and records `system:billing-header` as a drop. The Anthropic leg is
untouched: that is a byte-for-byte passthrough and the header reaches Anthropic
exactly as Claude Code wrote it.

**Documents.** A PDF, inline or by URL, goes to the Codex backend as an
`input_file`; a text or content document goes as the text and images it holds.
One found inside a tool result follows that result in a user message, as images
do. A document the backend cannot be given (an Anthropic Files API id, for
example) is replaced by a `[document not delivered: <reason>]` note, so the
model can say that it did not see it. An image inside a document that cannot be
sent leaves an `[image not delivered]` note, and the rest of the document is
still sent.

**Serial tool calls.** The Codex leg sends `parallel_tool_calls:false` when a
request contains any tool in its built-in mutating-tools set or when the client
sets `tool_choice.disable_parallel_tool_use`. Its `MutatingTools` override is
programmatic only; there is no environment or configuration setting for it. The
DEBUG translation record (`translated a Messages request for the codex
backend`) says why with `parallel_tool_calls_reason` (`""` when the field was
left unset, `client_flag`, `tool_trigger`, or `both`) and, when a tool
triggered it, `parallel_tool_calls_triggers` (the sorted tool names). The
older bool `parallel_tool_calls_disabled` is still emitted beside them for one
release and will then be removed. The record also carries `upstream_model`,
`effort_requested`, `effort_applied` (it was `effort`), `effort_source`, and
`effort_clamped`, plus applicable `reasoning_replayed`,
`reasoning_unreplayable`, `dropped_params` (the Anthropic parameter names the
backend ignores) and `dropped_system_blocks` (the `system:*` markers; the two
were one `dropped` list), `orphaned_tool_results`, `dropped_images`,
`dropped_documents` (why each undelivered document was not sent),
`rewritten_patterns`, and `dropped_patterns`.

**`session_id`.** Derived from the same hash, so the header and the body always
name the same conversation. The Codex CLI sends one, the backend is
undocumented, and a request must never claim one identity in the header and a
different one in the body.

## Token counts and the message_start seed

Two numbers on the Codex leg are computed locally rather than reported by the
backend: the `usage.input_tokens` seeded into `message_start` before the
upstream has said anything, and the answer to `POST /v1/messages/count_tokens`,
which the Codex API does not offer and which drives Claude Code's context bar.
Both come from the real GPT tokenizer, o200k_base, compiled into the binary
(the vocabulary is embedded Go source; nothing is fetched at runtime).

**Why the seed must be a lower bound.** Claude Code writes one transcript line
per content block, all sharing one `message.id`. The first line carries the
`message_start` seed; the last carries the real usage from `message_delta`.
ccusage dedups lines sharing an id by keeping the one with the LARGER total
(`input + cache_create + cache_read + output`). A seed that overshoots the real
prompt by more than the answer's size therefore wins the dedup, and that turn's
cache reads and output vanish from the report. (The previous chars/4 estimate
did exactly this on short-answer turns.) So the seed is counted to stay at or
below what the backend bills:

- **Only text that actually goes upstream is counted** — each message part
  (the system prompt is the first), each function call's name and arguments, each function
  result, each tool's name, description and the prose inside its parameter
  schema (property names, descriptions, enum values, types; never the JSON
  punctuation or schema keywords, which the backend does not show the model).
  It is counted from the request AFTER translation, so the dropped billing
  header, dropped thinking text and the rest are already gone.
- **Each field is tokenized separately and the counts summed.** The backend
  frames every field in its own turn or declaration, so a per-field count is
  the faithful model.
- **No framing overheads are added.** The backend adds its own — role and turn
  markers, tool namespace syntax, a hidden preamble — and guessing at them
  could only push the count over.
- **Opaque blobs are skipped.** Encrypted reasoning items, image data URLs,
  PDFs, anything base64: tokenizing ciphertext would overshoot wildly, and the
  backend counts the real content utraque cannot see.

**The consequence.** The count is knowingly low, and in one case low by a lot:
a session with heavy reasoning replay carries thousands of reasoning tokens
per turn inside the encrypted items, so `count_tokens` — and the context bar
it drives — reads a few percent low in such sessions. That is accepted. A low
bar is harmless; a seed that wins the dedup is not.

**Cost.** The count runs concurrently with the upstream request, never ahead
of it: `message_start` waits for it only if the tokenizer is slower than the
backend's first event, which on a warm cache it never is, and a request whose
client has gone away does not wait at all. Per-field counts are memoized in a
bounded in-process cache keyed by content hash, because an agentic loop
resends the same history every turn — a 400 KB prompt costs ~30 ms cold and
~55 µs on the next turn.

The work is bounded per field. The tokenizer library's regex engine is
quadratic on a block of mixed spaces and newlines — 100 KB of `" \n"` takes
about 20 seconds. So a run of one character class 1 KB or longer is never
handed to it: the run, widened to the nearest guaranteed piece boundaries, is
charged the provable floor of one token per 128 bytes (the longest o200k
token), and everything else is counted exactly. Ordinary prose, code and JSON
never contain such a run; for the rare field that does, the count reads low,
which is the accepted direction. A 400 KB field of such runs counts in ~170 ms
at worst, and a single 400 KB run in under a millisecond.

Invalid UTF-8 never reaches the tokenizer as raw bytes: each invalid byte is
first replaced by its own U+FFFD, which is what the backend receives once the
request is JSON-encoded, so the count cannot exceed the backend's on text that
is not valid UTF-8.

### Testing the round trip without spending quota

The one part of this that no unit test can settle is whether a real client
replays the synthetic thinking blocks with their signatures intact. That trip is
client → utraque → client and never reaches OpenAI, so `cmd/fakecodex` stands in
for the backend and answers it for free:

```
go run ./cmd/fakecodex -listen 127.0.0.1:8411
UTRAQUE_CODEX_BASE_URL=http://127.0.0.1:8411 utraque
# then drive a normal session against any gpt-* route
```

The blob size matters when testing this. Real `encrypted_content` runs about
1–11KB (measured across Codex CLI rollouts, mean ~2.5KB), so a stub that hands
out a short string proves nothing about whether a client returns a realistic one
intact. `-blob-bytes` sets the size and `-tool-turns` sets how many reasoning
items pile up in one conversation; the defaults are a realistic 3000 bytes and a
single tool call.

Measured with a real Claude Code session: 735 reasoning items totalling 2.2MB
came back in one request byte-for-byte, and single blobs of 100KB — an order of
magnitude past anything the real backend issues — survived intact. Nothing in
the chain truncates or rewrites a signature.

It prints a verdict per turn. `ROUND TRIP OK` means the client carried the
encrypted content back and utraque replayed it. `reasoning_replayed=0` turn
after turn on a growing conversation means the client is not carrying the blocks
back, and the stateless design does not hold.

## Short model names

Short names (`sol`, `sol-6.1`, `sol-high`) are derived from the model list the
Codex backend itself serves, not from a table compiled into the binary. Each
non-empty list the proxy commits — from a fetch, a revalidation or the disk
cache, triggered by the per-request lookup that clamps reasoning effort, a
picker open or the startup warm — republishes them, so a codename OpenAI ships
today starts resolving as soon as anything reads the catalog, and a retired slug
stops. A successful but empty list publishes nothing and leaves the current
names in place. Until the first
catalog loads, a compiled-in seed applies. After a `codex login` switch the
previous account's names keep routing until a non-empty list for the new
account is published (see the Codex/GPT leg description above). Raw `gpt-*`
slugs always route regardless.

A model name that resolves to no leg at all is answered locally with a 404
`not_found_error` whose message lists the accepted model names — the
Anthropic globs, the DeepSeek ids, `gpt-*` and the bare aliases currently in
force — so the reply says what would have worked:

```json
{"type":"error","error":{"type":"not_found_error","message":"model \"banana\" not recognised; accepted model names: claude-*, anthropic-*, deepseek-flash, deepseek-v4-pro, gpt-*, 5.5, astra, luna, sol, terra"}}
```

(The message read "known route families" before the list was renamed: it
mixes globs, exact ids and bare aliases, and "family" now means nothing in
the router.) When the aliases are republished from the live catalog, the
INFO line `router aliases republished from the live codex catalog` carries
them as `bare_aliases` (was `families`).

## Health

`GET /healthz` is answered locally and never contacts any upstream. It
reports process status, version and uptime, plus, for the Codex leg:

```sh
curl -fsS http://127.0.0.1:8317/healthz
curl -fsS -H "X-Utraque-Token: $UTRAQUE_LOCAL_TOKEN" http://127.0.0.1:8317/healthz
```

With no local token configured the first form returns everything below. With one
configured, a request without the correct `X-Utraque-Token` gets only `status`,
`version` and `uptime_s`, and the full document needs the second form.

- `codex_auth` — `state`: the credential state (`ok` / `stale` / `missing`),
  `reason` when it is `stale` (`expiring` for a token within the refresh skew
  of expiry — `UTRAQUE_CODEX_REFRESH_SKEW`, 2 minutes by default — or past it,
  `invalidated` when the backend rejected it; omitted otherwise), and
  `expires_in_s`, the seconds until the access token expires. The token value
  never appears. `file_mode` is the auth file's permission bits (e.g. `"0600"`);
  it is omitted when the mode is `0000` or could not be read. `mode_warning`
  appears, with fixed text, when that mode permits group or other read or write
  access. A health poll changes no operational state (credentials,
  invalidation, catalog, quota, routes); it may update the file-mode diagnostic
  and log its one-time mode warning. (`state` was `status`, and there was no `reason`,
  before the healthz revision that aligned it with `codex_catalog.state`.)
- `codex_catalog` — how many models the held snapshot holds, how old it is, and
  `state`: **why** it looks like that. A bare `models: 0` is several different
  situations wearing one face, so they are named — `loaded`, `empty` (a fetch
  succeeded and the backend really listed nothing), `failed` (with
  `last_error`), `unavailable` (no `codex login` here), `warming`, or `cold`.
  After a failed or refused attempt, `last_error` is fixed explanatory text,
  `last_error_code` is one of a closed set (`bad_request`,
  `credential_rejected`, `redirect_refused`, `upstream_status`,
  `unexpected_not_modified`, `transport`, `timeout`, `canceled`,
  `credential_acquisition_failed`, `no_credential`, `decode`,
  `invalid_request`), and `last_error_status` is the real upstream HTTP status
  (omitted when there was no response). `last_attempt_age_s` is the seconds
  since the last attempt, once there has been one. Upstream response text and
  redirect targets never appear on health or in the log.
  The catalog is also warmed in the background at startup, so the count is a
  fact about the backend rather than a fact about whether anyone has used the
  proxy yet. `client_version` is the Codex client version the catalog sends
  (e.g. `"client_version": "0.155.0"`), which decides which models the backend
  lists; a stale one hides newly released models. It is read from the catalog,
  so a health poll never runs the Codex executable, and it is omitted when no
  version is known. The snapshot and the last attempt are shown only for the
  account `auth.json` names now: after a `codex login` switch they read
  `loaded: false`, `models: 0`, `state` `cold` and no `last_error` until there
  has been an attempt for that account (a failed first fetch shows `failed` and
  `last_error`). When `auth.json` is missing or cannot be read, whatever was last
  recorded stays visible, for the catalog and for `codex_quota` alike, so
  `codex_auth.state` and the age fields (`expires_in_s`, the catalog's `age_s`
  and `last_attempt_age_s`, the quota's `age_s`) are what tell a monitor how
  current it is. A health poll only reads what is held: it fetches nothing
  and does not read the disk cache, which the startup warm, a picker open or
  the first Codex request loads.
- `codex_routing` — `bare_aliases`, the bare (rolling) aliases the router
  currently resolves: the quickest way to see whether the live catalog has
  been loaded or the compiled-in seed is still in force. It is process-wide,
  not per account: after a login switch it lists the previous account's names
  until a non-empty list for the new account is published. (The key was
  `families` before the same revision.)
- `codex_quota` — the rolling usage windows the backend reports on its own
  response headers, with the age of that reading, so subscription burn-down is
  visible. Always present, carrying `reported: false` until the backend has
  said anything: an absent quota block reads as "quota is fine". The reading
  belongs to the account whose request carried it, and is shown only while
  `auth.json` names that account (or cannot be read), so after a switch it
  reads `reported: false` until a request under the new login answers. A quota
  number the upstream sends that is not valid (NaN, infinite, negative or out
  of range) is ignored rather than reported.
- `codex_stream` — how many Codex stream events the translator did not
  recognise, by type (`unknown_events`, `unknown_event_types`,
  `streams_with_unknowns`). A type name is shown only when it matches
  `^[a-z][a-z0-9_.]{0,63}$`; others are counted under `(malformed)`, and at most
  64 keys are kept, with the overflow counted under `(other)`. A non-zero count
  is the early warning that the upstream protocol has drifted; the live contract
  test below is the deliberate version of the same check. These counters are
  process-wide, not per account, so after a login switch they can still reflect
  the previous login. The backend's two routine frames, `response.metadata`
  and `keepalive`, are recognised and ignored, so they do not count.
- `transport` — which HTTP transport is in force per leg (`anthropic`, always
  `std`; `codex`, which `kind` repeats because it is the only one that can
  change), read live, since the auto transport can switch stacks mid-process.
- `trace` — whether per-request trace dumps are being written, and where. A
  directory of conversations accumulating on disk should never be a surprise.

And, for the DeepSeek leg:

- `deepseek` — `configured`: whether the leg was built at all, which it is
  exactly when a DeepSeek API key was configured. Without it a `deepseek-*`
  request is answered 503 "deepseek leg is not configured"; this is that
  state, visible before the first request. The DeepSeek leg rides the
  Anthropic transport, so it has no entry of its own under `transport`.

## Provider report

`GET /utraque/providers/v2` returns schema version 2 JSON for Anthropic,
Codex, and DeepSeek: each provider's live quota reading, its share of the
local `ccusage` history, public reference prices, and derived estimates.
Utraque-owned routes live at `/utraque/<endpoint>/<version>` (`/healthz`,
older than the scheme, stays where it is); only the Anthropic-alike routes
live under `/v1/`. Schema version 1 is still served,
frozen, at `GET /utraque/providers/v1` and at its original path
`GET /v1/utraque/providers` — see [Schema 1 (deprecated)](#schema-1-deprecated)
for the migration mapping. There is no query-parameter negotiation: the path
is the version.

Every report path is restricted to loopback clients, judged by the direct peer
address, so behind a reverse proxy on the same host every caller looks like
loopback; set a local token if one fronts utraque. The browser guard (see
*Browsers, Host names and non-loopback listeners*) also applies. When
`UTRAQUE_LOCAL_TOKEN` is configured, the ordinary server middleware also
requires the matching `X-Utraque-Token`; without that optional setting, a
loopback caller needs no local-auth header. The caller must supply its Claude
OAuth bearer credential for the Anthropic usage reading; utraque sends that
bearer only to Anthropic's official usage endpoint and does not capture it
from OAuth files, the environment, or a keychain.

```sh
curl -sS \
  -H 'Authorization: Bearer <claude-oauth-token>' \
  http://127.0.0.1:8317/utraque/providers/v2
```

Add `-H 'X-Utraque-Token: <local-token>'` when `UTRAQUE_LOCAL_TOKEN` is
configured.

Every response is `Cache-Control: no-store`. The endpoint returns `200` even
when one provider is partial or unavailable; each provider carries its own
status and classified errors. It returns the normal local-auth `401` for a
missing or wrong `X-Utraque-Token` when that optional protection is
configured, `403` for a non-loopback caller or a request the browser guard
refuses, `405` for methods other than GET
or HEAD, `504` when collection exceeds `UTRAQUE_PROVIDER_REPORT_TIMEOUT`, and
`503` when reporting is not configured or collection failed outright.

### How a report is collected

Utraque collects 30 inclusive UTC dates of local `ccusage` history while
reading each provider's live quota once, concurrently; the quota read never
waits for history. One collection is cached for
`UTRAQUE_PROVIDER_REPORT_CACHE_TTL` per credential set, and both schema
versions are projections of the same cached collection, so requesting one and
then the other never consults a source twice. Concurrent requests coalesce.
Providers fail independently, so a DeepSeek balance can still be returned
when local history fails, and local history can still be returned when a
live provider reading fails.

A cached response keeps each source's original timestamps and says so in
`source_freshness` (`cached`, `stale`, `age_seconds`). When the attempt that
produced the current document was partial or failed for a provider, the last
attempt in which every section for that provider succeeded together is
retained as `last_complete_snapshot`, a separate object that is always marked
cached and stale. Freshness post-processing replaces `calibration` with
`cached_measurement_expired` on a stale document or a retained snapshot and
with `quota_window_reset_after_collection` when an active quota window's
reset time has passed since the reading, and drops
`conditional_remaining_token_estimates` in both cases.

When a provider quota endpoint returns `429`, utraque honors its `Retry-After`
time for that provider account. During that cooldown, reports return the safe
`rate_limited` classification and retry time without contacting the endpoint
again. Missing or unusable retry guidance uses a bounded increasing backoff.

`/healthz` remains network-free and contains none of this financial or usage
detail. Report failures do not affect inference routes.

### Schema 2 field reference

Times are RFC 3339 UTC, durations and ages are seconds, percentages use
`percent_0_100`, token fields are counts, and provider amounts are decimal
strings in the provider's own representation. Keys marked *optional* are
omitted when they have nothing to say.

Top level:

| Field | Meaning |
| --- | --- |
| `schema_version` | `2`. |
| `generated_at` | When this response was rendered; advances on cache hits. |
| `collection_started_at`, `collection_ended_at` | Bounds of the collection this document describes. |
| `history_range` | `{since, until}`: the 30 inclusive UTC dates of local history. |
| `providers[]` | One section per leg, always in the order `anthropic`, `codex`, `deepseek`, whether or not that leg is configured. |
| `unattributed_history[]` | *optional.* History rows whose model name maps to no leg (`provider: "unknown"`), in the `models[]` row shape below. |

`providers[]`:

| Field | Meaning |
| --- | --- |
| `provider` | The leg: `anthropic`, `codex` or `deepseek`. |
| `status` | `ok` (quota and history both present, no errors), `partial` (one of the two present) or `error` (neither). |
| `last_attempt` | When the most recent collection attempt for this provider ended. Remembered across attempts for the life of the cache entry. Never moved to the quota leg's real upstream attempt: that instant is `errors[].attempted_at`. |
| `last_success` | *optional.* The end of the most recent attempt in which at least one section (quota or history) succeeded — a partial attempt counts. Remembered across attempts: a failed attempt keeps the previous value, and the key is omitted until one attempt has succeeded. Memory is per cache entry (credential set, history range and plan), so a different credential never inherits another account's timestamps, and it is forgotten when the entry is evicted (the cache holds 16). |
| `source_freshness` | `{cached, stale, age_seconds}` for this provider's sections. |
| `errors[]` | Classified failures: `{section, code, retryable, retry_at?, attempted_at?, message}`. `message` is a fixed safe phrase, never provider text. `retry_at` accompanies `rate_limited`. `attempted_at` appears only on a `quota` error that carries the leg's most recent real upstream attempt (a live 429, or a cooldown-suppressed read stamped with the attempt that started the cooldown) and can predate `collection_started_at`. |
| `quota` | *optional.* The live quota reading (below). |
| `history` | *optional.* This provider's share of local history (below). |
| `reference_prices` | *optional.* Public reference prices for this provider's models (below). |
| `calibration` | *optional; Anthropic only.* `{quota_id?, block?, used_percent?, observed_tokens?, conditional_remaining_tokens?, model?, assumptions?, unavailable_reason?}`. The routine report never brackets history collection with a second live quota read, so every fresh Anthropic section carries `unavailable_reason: paired_quota_measurement_unavailable`; freshness post-processing may replace it as described above. |
| `conditional_remaining_token_estimates[]` | *optional; DeepSeek only.* `{model, currency, remaining, tokens?, historical_effective_usd_per_token?, assumptions?, unavailable_reason?}`: a USD balance divided by that model's fully priced historical rate, with the assumptions stated. `remaining` is the `balances[]` row's `remaining`. |
| `configured_plan` | *optional; Anthropic only.* `{label?, multiplier?, provenance}` from `UTRAQUE_CLAUDE_PLAN` / `UTRAQUE_CLAUDE_PLAN_MULTIPLIER`. `provenance` is always `configured`: operator metadata, never provider-confirmed. |
| `last_complete_snapshot` | *optional.* The retained complete measurement: `{measured_at?, source_freshness, quota?, history?, calibration?, conditional_remaining_token_estimates?}`. `measured_at` is the end of the attempt in which every section succeeded together. |

`quota` (the live reading; its leg is the enclosing `provider`):

| Field | Meaning |
| --- | --- |
| `collected_at` | When the reading was taken. |
| `quotas[]` | *optional.* Rolling usage windows (Anthropic limits, Codex primary/secondary windows). DeepSeek reports none. |
| `balances[]` | *optional.* Funds on hand only: DeepSeek's account balance, Codex workspace credits. Anthropic reports none. |
| `spend_limits[]` | *optional.* Spending ceilings with consumption against them: one per Codex bucket that reports one, and Anthropic's extra usage. DeepSeek reports none. |
| `plan` | *optional; Codex.* `{type}`, the account's plan. |
| `reset_credits` | *optional; Codex.* `{available_count}`. |
| `available` | *optional; DeepSeek.* The account's `is_available` flag. |

`quotas[]` rows:

| Field | Meaning |
| --- | --- |
| `id` | `bucket[:slot][:scope]`, unique within the reading for every provider. `:slot` is appended when the provider splits a bucket into slots (Codex: `codex:primary`, `codex:secondary`); `:scope` is `:model=<id>:surface=<id>` (each label by id, or display name when it has no id) when the window is scoped (Anthropic: `weekly_all:model=claude-opus-5:surface=code`). Anthropic ids are the same as in schema 1. |
| `bucket` | The upstream identity the id is derived from: Codex's `limitId`, Anthropic's limit kind (or legacy window key such as `five_hour`). |
| `kind` | Utraque's own vocabulary for what the window is, the same for every provider: `session` (the short rolling window: Anthropic `session`/`five_hour`, Codex `primary`), `weekly` (the long window over all models: Anthropic `weekly_all`/`seven_day`, Codex `secondary`), `weekly_scoped` (a weekly window limited to one model or surface: Anthropic `weekly_scoped`, any weekly row carrying a `scope`, and the legacy `seven_day_opus`/`seven_day_sonnet`/`seven_day_oauth_apps`), or `other` (anything the table does not place, such as the legacy `cinder_cove`). The mapping is by upstream kind or group on Anthropic and by slot position on Codex, not by duration; nothing is lost, because `bucket` keeps the upstream value verbatim. |
| `name` | *optional; Codex.* The bucket's `limitName`. |
| `group` | *optional; Anthropic.* The upstream limit group. |
| `slot` | *optional; Codex.* `primary` or `secondary`. |
| `used_percent`, `unit` | Utilisation on the `percent_0_100` scale. |
| `duration_seconds` | *optional.* The window length when known. |
| `resets_at` | *optional.* When the window resets. |
| `scope` | *optional; Anthropic.* `{model?: {id?, display_name?}, surface?: {id?, display_name?}}`. |
| `active` | *optional; Anthropic.* The upstream `is_active` flag. |
| `plan` | *optional; Codex.* `{type}` for this window. |
| `reached_type` | *optional; Codex.* The upstream `rateLimitReachedType`. |

`balances[]` rows — money on hand, always spendable:

| Field | Meaning |
| --- | --- |
| `kind` | `account_balance` (DeepSeek: `remaining` is the sum of `parts`) or `workspace_credits` (Codex: `remaining` is never broken down). |
| `limit_id` | *optional; Codex.* The bucket the credits belong to — the paired `quotas[].bucket`. |
| `currency` | *optional; DeepSeek.* Three-letter code, `USD` or `CNY`. |
| `amount_unit` | `currency` (DeepSeek) or `credits` (Codex). |
| `remaining` | *optional.* The funds on hand. |
| `parts[]` | *optional; DeepSeek.* `{name, amount}`: `granted` and `topped_up`. |
| `available`, `unlimited` | *optional; Codex.* The upstream `hasCredits` and `unlimited` flags. |

`spend_limits[]` rows — a ceiling and consumption against it. Codex and
Anthropic report different subsets, so every field is optional and absent
means "not reported":

| Field | Meaning |
| --- | --- |
| `limit_id` | Codex: the bucket (the paired `quotas[].bucket`). Absent for Anthropic, whose extra usage is account-wide. |
| `enabled` | Anthropic: the `is_enabled` flag. |
| `limit`, `used`, `amount_unit` | The ceiling and consumption, in `provider_units`. Codex: `individualLimit`'s `limit`/`used`; Anthropic: `monthly_limit`/`used_credits`. |
| `currency` | Anthropic: the extra-usage currency. |
| `used_percent`, `unit` | Consumption on the `percent_0_100` scale. |
| `resets_at` | Codex: when the ceiling's window resets. |
| `reached` | Codex: the independent `spendControlReached` flag. A bucket can report this without a `limit`, or a `limit` without this. |

`history`:

| Field | Meaning |
| --- | --- |
| `started_at`, `finished_at` | The `ccusage` run. |
| `collector` | `ccusage`. |
| `coverage` | Always `local_only`; this is not whole-account coverage. |
| `cost_basis` | Always `calculated_api_reference_usd`: ccusage's API-list-price references, not subscription charges or prepaid deductions. |
| `tool_version` | *optional.* The resolved `ccusage` version. |
| `invocation_mode` | `bunx` or `native`. |
| `unit_prices_available`, `unit_price_unavailable_reason` | Always `false` / `ccusage_does_not_report_unit_prices`: per-model effective rates are weighted historical observations and remain unavailable when any included usage is unpriced. |
| `seven_days`, `thirty_days` | `{since, until, models[]}` aggregates for this provider. |
| `models[]` rows | `{log_source, model, provider, input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, total_tokens, cost_usd, cost_status, historical_effective_usd_per_token, unit_price_unavailable_reason?}`. `log_source` is the ccusage agent label of the local log the rows came from (`claude`, `codex` or `opencode`) and never names a provider; `provider` is the leg inferred from the model name. |
| `blocks[]` | Claude-log session blocks that touched this provider, in `ccusage`'s own row shape; their `source` is the agent label and is always `claude`. |
| `issues[]` | `ccusage` sections that were missing, `{section, code, missing, message}`; `null` when there were none. |

`reference_prices`:

| Field | Meaning |
| --- | --- |
| `catalog` | `models.dev`. |
| `observed_at`, `stale` | When the catalog was read; `stale: true` when this is the last good snapshot after a failed refresh. |
| `unit` | `usd_per_million_tokens`. |
| `models[]` | `{model, input, output, cache_read?, cache_write?, eligible}`. Model ids are exact author-catalog ids. |
| `assumptions[]` | *optional.* `cache_write_5m` and `base_tier` state which source price was selected. |

`eligible` is derived by the report, not by the catalog: `true` identifies
current selectable candidates — the held live Codex routing catalog (or its
startup seed), the built-in current Claude fallback list, and the two
DeepSeek routes when configured. A model seen in local history is included
with `eligible: false` when it is no longer in that candidate set, which
keeps old usage interpretable without making a retired cheap model the
estimate target. The Claude candidate flag therefore reflects the fallback
list rather than any credential-scoped live Anthropic catalog. The `codex`
section carries the OpenAI API list prices that models.dev labels `openai`.
The public catalog read carries no provider or caller credential; utraque
caps it at 8 MiB and five seconds, coalesces concurrent reads, revalidates
its five-minute cache with ETag, and reports a catalog failure under the
`reference_prices` section without blocking quota or history collection.

### Vocabularies

Every closed value set the document uses, from the typed constants in the
source (a test fails when this list and the constants drift):

- `status`: `ok`, `partial`, `error`.
- `errors[].section`: `quota`, `history`, `reference_prices`.
- `errors[].code`: raised by the report itself — `unavailable`,
  `credential_unavailable` (no credential was supplied for the reader),
  `configuration_error` (the reader is not configured),
  `account_scope_changed` and `account_scope_unverified` (the Codex
  credential's account changed, or could not be re-read, between collection
  start and end); carried unchanged from the quota readers — `unauthorized`,
  `rate_limited`, `invalid_response`, `response_too_large`, `timeout`,
  `unsupported_protocol` (plus `configuration_error`, `credential_unavailable`
  and `unavailable` with the same meanings); from the history collector —
  `invalid_request`, `command_failed`, `timeout`, `canceled`, `output_limit`,
  `incompatible_tool_output`; from the reference-price reader —
  `configuration_error`, `unavailable`, `timeout`, `response_too_large`,
  `invalid_response`. The set is open on the reader side: a new reader code
  arrives with its value unchanged.
- `unavailable_reason` (on `calibration`):
  `paired_quota_measurement_unavailable`, `cached_measurement_expired`,
  `quota_window_reset_after_collection`; (on
  `conditional_remaining_token_estimates[]`): `unsupported_balance_currency`
  (not USD), `historical_effective_rate_unavailable` (no fully priced rate for
  the model), `invalid_balance_decimal`.
- `quotas[].kind`: `session`, `weekly`, `weekly_scoped`, `other`.
- `balances[].kind`: `account_balance`, `workspace_credits`.

### Abbreviated example

```json
{
  "schema_version": 2,
  "generated_at": "2026-09-11T12:00:00Z",
  "collection_started_at": "2026-09-11T11:59:58Z",
  "collection_ended_at": "2026-09-11T12:00:00Z",
  "providers": [
    {
      "provider": "codex",
      "status": "ok",
      "last_attempt": "2026-09-11T12:00:00Z",
      "last_success": "2026-09-11T12:00:00Z",
      "source_freshness": {"cached": false, "stale": false, "age_seconds": 0},
      "errors": [],
      "quota": {
        "collected_at": "2026-09-11T12:00:00Z",
        "quotas": [
          {"id": "codex:primary", "bucket": "codex", "kind": "session", "name": "Codex", "slot": "primary", "used_percent": 25, "unit": "percent_0_100", "duration_seconds": 18000, "resets_at": "2026-09-11T14:00:00Z", "plan": {"type": "plus"}},
          {"id": "codex:secondary", "bucket": "codex", "kind": "weekly", "name": "Codex", "slot": "secondary", "used_percent": 40, "unit": "percent_0_100", "duration_seconds": 604800, "resets_at": "2026-09-18T12:00:00Z", "plan": {"type": "plus"}}
        ],
        "balances": [
          {"kind": "workspace_credits", "limit_id": "codex", "amount_unit": "credits", "remaining": "12.50", "available": true, "unlimited": false}
        ],
        "spend_limits": [
          {"limit_id": "codex", "limit": "50.00", "used": "12.25", "amount_unit": "provider_units", "used_percent": 24.5, "unit": "percent_0_100", "resets_at": "2026-09-18T12:00:00Z", "reached": false}
        ],
        "plan": {"type": "plus"}
      },
      "history": {
        "collector": "ccusage",
        "coverage": "local_only",
        "cost_basis": "calculated_api_reference_usd",
        "unit_prices_available": false,
        "unit_price_unavailable_reason": "ccusage_does_not_report_unit_prices",
        "thirty_days": {"since": "2026-08-13T00:00:00Z", "until": "2026-09-11T00:00:00Z", "models": [
          {"log_source": "claude", "model": "gpt-5.6-sol", "provider": "codex", "total_tokens": 120000, "cost_usd": 1.2, "cost_status": "available", "historical_effective_usd_per_token": 0.00001}
        ]}
      },
      "reference_prices": {
        "catalog": "models.dev",
        "observed_at": "2026-09-11T12:00:00Z",
        "unit": "usd_per_million_tokens",
        "models": [{"model": "gpt-5.6-sol", "input": 4, "output": 20, "cache_read": 0.4, "eligible": true}],
        "assumptions": ["base_tier"]
      }
    }
  ]
}
```

### Schema 1 (deprecated)

Schema version 1 is served at `GET /utraque/providers/v1` and, byte for byte
the same, at its original path `GET /v1/utraque/providers`. Both are
frozen: no key, value or ordering changes, and both will be removed once
clients have migrated. The two `/v1` documents are rendered from the same
cached collection as schema 2.

The field-by-field mapping from schema 1 to schema 2:

| Schema 1 | Schema 2 |
| --- | --- |
| `providers[].quota_after` | `providers[].quota`. The one live reading was never "after" anything; the name was a holdover from a discontinued before/after bracket. |
| `providers[].quota_before`, `providers[].paired_measurement` | Removed; the collector never produced them. `calibration.unavailable_reason` (`paired_quota_measurement_unavailable`) already says why no bracketed measurement exists. Same removal inside `last_complete_snapshot`. |
| `errors[].section: "quota_after"` | `errors[].section: "quota"`. |
| `quota_after.source` | Removed; it duplicated `providers[].provider`. |
| `history.source` (`ccusage`) | `history.collector`. |
| `seven_days.models[].source`, `thirty_days.models[].source`, `unattributed_history[].source` (`claude`/`codex`/`opencode`) | `log_source`. `history.blocks[].source` is unchanged (it is `ccusage`'s own row and always `claude`). |
| `reference_prices.source` (`models.dev`) | `reference_prices.catalog`. |
| `configured_plan.source` (`configured`) | `configured_plan.provenance`. |
| `quotas[].id` | Same rule on Anthropic (unchanged ids). On Codex, the two rows that shared the bare bucket id (`codex`, disambiguated only by `slot`) are now `codex:primary` and `codex:secondary`. |
| *(no equivalent)* | `quotas[].bucket`: the upstream identity the id is built from. |
| `quotas[].kind` | Schema 1 carried the upstream value verbatim on Anthropic (`session`, `weekly_all`, `five_hour`, …), left it empty on Codex windows, and used `spend_control` for the Codex ceiling row. Schema 2's `kind` is the closed `session`/`weekly`/`weekly_scoped`/`other` vocabulary for every provider; the upstream value is `bucket`. |
| `quotas[]` row with `kind: "spend_control"` (id `<bucket>:spend_control`) | Removed; it was one of three renderings of the Codex bucket's `individualLimit`. Its `used_percent` and `resets_at` are `spend_limits[].used_percent` / `resets_at`. |
| `balances[]` row with `kind: "spend_control"` | Removed; `total` was a ceiling, not funds. Its `total` is `spend_limits[].limit` and its `components[{name: "used"}]` is `spend_limits[].used`. |
| `balances[].total` | `balances[].remaining` (now always money on hand). |
| `balances[].components` | `balances[].parts`. |
| `balances[].scope_id` | `balances[].limit_id`; the value was always a Codex limit bucket, never a scope. |
| `spend_controls[]` (`{scope_id, reached}`) | Removed; `reached` is `spend_limits[].reached` on the row whose `limit_id` matches. |
| `extra_usage` (Anthropic: `{enabled, monthly_limit, used_credits, amount_unit, used_percent, unit, currency}`) | Removed; it is the `spend_limits[]` row with no `limit_id`, with `monthly_limit` → `limit` and `used_credits` → `used`. |
| `conditional_remaining_token_estimates[].balance` | `remaining`. |
| `providers[].last_success` | Same key, different scope. Schema 1: set only when *this* attempt had a successful section, omitted on a failed attempt. Schema 2: cross-attempt memory, kept through failed attempts. |
| `providers[].last_attempt` | Same key. Schema 1: this collection's end, except that a quota rate-limit error with a recorded real upstream attempt moved it to that attempt time, which could predate `collection_started_at`. Schema 2: always the most recent collection end for the provider; the real upstream attempt stays on `errors[].attempted_at`, which both schemas carry. |
| `last_complete_snapshot.last_success` | `last_complete_snapshot.measured_at`. |
| `schema_version: 1` | `schema_version: 2`. |

Everything not listed — `generated_at`, the collection bounds,
`history_range`, `status`, `source_freshness`, `errors[]` apart from the
section value, `calibration`, `reference_prices.models[]`, `plan`,
`reset_credits`, `available`, and the per-row window fields — is the same in
both schemas.

## The model picker (merged `/v1/models`)

`utraque` serves its own `GET /v1/models`, merging Anthropic's model list with
the Codex models it can route to and, when configured, two static DeepSeek rows.
Set `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` in
the client's environment to turn discovery on — but note that it has no effect
while `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL` is set, which the Claude leg
needs. *Using a GPT route* explains the trade; this section describes what is
served to a client that does ask.

The options named in this section — `catalog_mode`, the emission strategy, the
id template — are code-level defaults today. None of them reads an
environment variable yet, so what a build serves is what you get.

Everything in this section is built to the client's actual behaviour, verified
against the Claude Code binary rather than inferred:

- The client fetches `GET {base}/v1/models?limit=1000` with a **3-second
  timeout** and treats **any redirect as a hard failure**. `utraque` therefore
  never redirects on this route and answers within an internal **1.5s
  deadline**, falling back rather than running late.
- It reads only `id` and `display_name`, and **discards any id that does not
  match `/(claude|anthropic)/i`** — a case-insensitive, unanchored substring
  test.
- The id is sent back verbatim as the request's `model` when a row is picked,
  so every id `utraque` advertises is registered in the router's alias registry
  and is guaranteed to route.
- An empty list always beats an error: every failure path still returns HTTP
  200 with a well-formed `{"data":[…]}` body.

### Anthropic models

`catalog_mode` picks where the Claude rows come from:

| Mode | Behaviour |
| --- | --- |
| `merge` (default) | Read Anthropic's own catalog using the credential on the incoming request, then union it with a built-in static list so nothing is missing. |
| `upstream` | Only what the upstream read returned. If it fails, no Claude rows. |
| `static` | Never contact Anthropic. |

A failed or refused upstream read is **negative-cached for ~60s**, so a
credential that cannot read that endpoint costs one slow picker open, not every
one. Note also that Claude Code will not request this catalog at all in the
recommended setup: `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1` disables its
gateway discovery, as *Using a GPT route* explains. The Anthropic half is served
from the static list in normal use, which is why the fallback, not the upstream
read, is the load-bearing path.

### Codex/GPT models

Codex models are advertised under a configurable id template, defaulting to the
prefixed compat form **`anthropic-compat.{alias}`** — chosen because it passes
both today's "contains" filter and a plausible future "starts-with" one. Only
models the Codex catalog marks `visibility: "list"` are offered unless
`include_hidden` is set.

Four emission strategies, alias emission **on by default**:

| Strategy | Emits |
| --- | --- |
| `template` (default) | The rolling and pinned aliases: `anthropic-compat.sol`, `anthropic-compat.sol-6.1` |
| `effort_variants` | The above plus one row per supported reasoning effort: `anthropic-compat.sol-high`, `anthropic-compat.sol-6.1-ultra` |
| `raw` | One row per raw upstream slug: `anthropic-compat.gpt-6.1-sol` |
| `off` | No Codex rows. GPT names still route when typed or set in agent frontmatter — they just don't appear in the picker. |

An id template that could not produce a filter-passing id is rejected at
startup rather than silently yielding a picker with no GPT rows in it.

### DeepSeek models

When a DeepSeek key is configured, discovery adds
`anthropic-compat.deepseek-flash` and
`anthropic-compat.deepseek-v4-pro`. The prefix exists solely to survive Claude
Code's model filter; the router sends the canonical model name upstream and
puts that same canonical name in non-stream responses and streamed
`message_start` events. These ids also resolve without the in-memory picker
registry, so a chosen model remains usable after the daemon restarts.

## Tests

```sh
./scripts/validate.sh        # the whole local/CI suite; hermetic
```

The validator checks every module Go file, builds `./cmd/utraque` into a
disposable output (never over the deployed `bin/utraque`), runs the ordinary
and native-cgo race suites, checks every deployment and project shell script,
and exercises the pre-push hook against disposable local repositories. The
`shell` partition also runs `tests/install-loopback.sh`, which checks
`deploy/install.sh`'s loopback classifier everywhere and drives the whole
installer against a disposable `HOME` with a stub `launchctl` (that part skips
itself where `plutil` is absent). Use `./scripts/validate.sh go` or
`./scripts/validate.sh shell` for one partition.

Run `./scripts/install-hooks.sh` once per repository to enable the
version-controlled pre-push hook. The installer leaves an existing hooks path
or executable `.git/hooks` setup untouched. Because `core.hooksPath` is shared
by linked worktrees, the installer refuses that setup and leaves manual hook
integration to you. The hook requires a clean checkout whose pushed updates
resolve to `HEAD`; deletion-only pushes remain available.

**The default suite contacts nothing.** Every upstream in it is an
`httptest` server and every credential is a throwaway written under
`t.TempDir()`. The real `chatgpt.com`, the real `auth.openai.com`, the real
`api.anthropic.com`, the real `api.deepseek.com` and the real
`~/.codex/auth.json` are never read, written or contacted by `go test ./...`,
and the leak test drives the production logger at `debug` to prove no
token-shaped material reaches a log line.

**Fuzz tests** (`func FuzzXxx`) mostly cover credential isolation and redaction. Plain
`go test` replays their seed corpus and any failures saved under a package's
`testdata/fuzz/`. List the targets with `grep -rn 'func Fuzz'
--include='*_test.go' .`, and run one target's random search with, for example,
`go test ./internal/obs -run '^$' -fuzz '^FuzzScrubCredential$' -fuzztime 60s`.
A failure found this way is saved under `testdata/fuzz/`; commit it with the fix.

### The live contract test

Two files are excluded from that run by a build tag, because they do the one
thing the suite otherwise refuses to do — talk to the real backends:

```sh
go test -tags live ./...                          # both, plus the hermetic suite again
go test -tags live -run TestLiveContract ./...    # only the contract smoke test
go test -tags live -run 'TestLive(UTLS|Std)' ./...  # only the transport reachability check
```

The build **tag** is the gate, not the name. (One hermetic test is called
`TestLiveCatalogRepublishesTheRouterAliases` — "live" there means live catalog
*data* off a fake backend — which is why the real ones carry their own
prefixes.)

- `cmd/utraque/live_test.go` — **the upstream-drift tripwire.** One real request
  per leg. For the Codex leg it captures the raw upstream SSE (via a trace dump
  into `t.TempDir()`) and asserts the set of event types the backend actually
  sent is a **subset of the translator's mapping table**,
  `stream.HandledEventTypes()`. A new or renamed Codex event type fails the test
  by name and says what is being silently dropped. It cross-checks `/healthz`'s
  own drift counters, and asserts the translated stream is a well-formed
  Anthropic SSE sequence.
- `internal/transport/live_test.go` — checks that both TLS stacks still reach
  the Codex edge and get an API answer rather than a challenge page. It sends no
  credential; a `401` is a pass.

It spends real quota and reads the real `~/.codex/auth.json`, so it is a
deliberate act, not part of CI. Run `codex login` first. The Codex case fails
loudly (rather than skipping) when there is no usable credential, because a
tripwire that quietly declines to fire is worse than no tripwire. The Anthropic
case needs a credential you supply — `UTRAQUE_LIVE_ANTHROPIC_TOKEN` (sent as a
bearer token) or `ANTHROPIC_API_KEY` (sent as `x-api-key`) — and skips when
neither is set. `UTRAQUE_LIVE_CODEX_MODEL` and `UTRAQUE_LIVE_ANTHROPIC_MODEL`
override which model each case asks for, so a rename upstream does not need a
new build.

What to do when the tripwire fires: add a case for each named event type to
`Translator.handle` and list it in `handledEventTypes`
(`internal/translate/stream/translator.go`). The hermetic
`TestHandledEventTypesMatchTheDispatchSwitch` keeps that list and the dispatch
switch from drifting apart, so the table can be trusted as the thing the live
test compares against.

## Is this allowed?

As far as we can tell, yes — for personal use of your own two subscriptions.
The two legs rest on different kinds of evidence, so they are worth separating.

**The Anthropic leg is documented behaviour.** Claude Code's own docs describe
pointing `ANTHROPIC_BASE_URL` at a gateway while a subscription login stays
active:

> Claude Code checks these plan requirements only when it connects to the
> Anthropic API directly. If you point `ANTHROPIC_BASE_URL` at an
> [LLM gateway](https://code.claude.com/docs/en/llm-gateway#subscriptions-and-gateways)
> and your saved claude.ai login stays the active credential, Claude Code
> doesn't check your plan's usage credits.

— [Model configuration](https://code.claude.com/docs/en/model-config). That is
exactly this arrangement: the client stays genuine Claude Code, the proxy holds
no Anthropic secret, and the subscription's own limits and billing apply.

**The OpenAI leg is endorsed in public but not written into the terms.** OpenAI
has repeatedly pointed people at this pattern. Romain Huet, OpenAI's Head of
Developer Experience,
[said in March 2026](https://x.com/romainhuet/status/2038699202834841962):

> "We want people to be able to use Codex, and their ChatGPT subscription,
> wherever they like! That means in the app, in the terminal, but also in
> JetBrains, Xcode, OpenCode, Pi, and now Claude Code."

More directly, Thibault Sottiaux, who led Codex, published a five-minute recipe
in July 2026 for pointing Claude Code at GPT-5.6 Sol through a third-party
translating proxy on a ChatGPT subscription —
[the same architecture as this project](https://x.com/thsottiaux/status/2076119366647894371).

The line OpenAI does draw is between personal reuse and resale: Codex
leadership has called out "sub2api" setups, which pool one subscription and
re-serve it as shared API traffic, as unsupported, while naming sign-in through
official or open-source clients as the supported path. `utraque` is single-user
by construction and has no multi-tenancy of any kind.

**What is missing is a written guarantee.** Asked directly whether "Sign in with
ChatGPT" is permitted from a forked or custom client, an OpenAI maintainer
[confirmed only that forking is fine under the Apache licence](https://github.com/openai/codex/discussions/8338)
and declined to answer the credential question. The endpoint is undocumented and
could change or be restricted without notice. Use your own subscription, for
yourself, and take that risk knowingly.

## License

Apache-2.0. See [LICENSE.md](LICENSE.md) and [NOTICE](NOTICE).

## On the name

*Utraque* is Latin, from *sub utraque specie* — "under both kinds." It was
the rallying phrase of the **Utraquists**, a movement within the Hussite
reform in 15th-century Bohemia who insisted that lay communicants receive
the Eucharist in both kinds: not just the bread, as the Catholic Church of
the time gave the laity, but the wine as well, chalice included. The chalice
became their emblem, and the demand for communion *sub utraque specie* was
written into the Four Articles of Prague in 1420, one of the founding
documents of the wider Hussite schism that followed the execution of Jan
Hus.

The allusion is meant fairly literally: one communicant — you, the user of a
single Claude Code session — receiving in both kinds, both subscriptions,
neither one withheld.
