# Usage Guide

**English | [简体中文](usage.zh-CN.md)** · [← Back to README](../../README.md)

## API Proxy

**Claude API Proxy (Requires Auth)**:

First, configure API access token in Web admin interface `http://localhost:8080/web/tokens.html`, then use that token to access API:

```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-4-6",
    "max_tokens": 1024,
    "messages": [
      {
        "role": "user",
        "content": "Hello, Claude!"
      }
    ]
  }'
```

**OpenAI Compatible API Proxy (Chat Completions)**:

```bash
curl -X POST http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "model": "gpt-4o",
    "messages": [
      {
        "role": "user",
        "content": "Hello!"
      }
    ]
  }'
```

**Image Generation (Images API)**:

`POST /v1/images/generations` is OpenAI Images-compatible, with its own body-size limit controlled by `max_image_body_bytes`. When the channel model is an xAI conversational model at `grok-4.6` or later, ccLoad bridges the request into an xAI Responses `image_generation` tool call: non-streaming requests aggregate into standard Images JSON, and streaming requests emit `partial_image` / `completed` SSE events.

**Codex CLI (recommended configuration)**:

Define a custom provider for ccLoad and select it with `model_provider`.

```toml
# ~/.codex/config.toml
model_provider = "ccload"   # top-level key: keep it before any [...] section

[model_providers.ccload]
name = "OpenAI"
base_url = "http://localhost:8080/v1"
wire_api = "responses"
experimental_bearer_token = "your-api-token"
supports_websockets = true
```

Replace `your-api-token` with your ccLoad token. Codex uses the token directly without a login. The token is stored in plaintext in `config.toml`. Set `supports_websockets = true` to enable Responses WebSocket for the custom provider. Custom providers omit the `version` header, so the Codex backend does not apply per-model `minimal_client_version` gating to these requests.

Select a mode in Codex with `/model`. Ultra requires Codex 0.144.0 or later. Persistent on GPT-6.3 Astra requires 0.177.0 or later. A mode appears only when every available route for the model name supports it. Use an eligible Codex OAuth account or set the upstream protocol of a compatible relay to `codex`. Direct API key routes to `api.openai.com` use a different Persistent request format, so the catalog omits that mode.

**Codex Responses WebSocket**:

The downstream and upstream WebSockets are independent. Authenticated clients can always upgrade `GET /v1/responses` or the Codex direct-route aliases `GET /v1/codex/responses` and `GET /backend-api/codex/responses`; a channel's `websockets` field only controls whether ccLoad tries a native Codex upstream WebSocket. Channels without that field still participate through the HTTP/SSE bridge and remain eligible for failover.

In `/web/channels.html`, select a channel with a Codex-capable URL, enable **Native WebSocket**, and run **Probe**. For the Admin API, the relevant fields are shown below. Keep the URL as an `http://` or `https://` URL; ccLoad converts the scheme to `ws://` or `wss://` for native upstream WebSocket requests:

```json
{
  "urls": [{"url": "https://upstream.example.com", "protocols": ["codex"]}],
  "websockets": true
}
```

For example, connect to the downstream endpoint with `websocat`:

```bash
websocat \
  -H='Authorization: Bearer your-api-token' \
  -H='Session-Id: stable-conversation-id' \
  ws://localhost:8080/v1/responses
```

Send text frames after connecting. The first turn must use `response.create` and include `model`; later turns may use `response.append` with the previous response's `response.id`:

```json
{"type":"response.create","model":"your-model","input":[{"type":"message","role":"user","content":"Hello"}]}
```

```json
{"type":"response.append","previous_response_id":"resp_xxx","input":[{"type":"message","role":"user","content":"Continue"}]}
```

Read Responses events until `response.completed`, `response.done`, `response.incomplete`, `response.failed`, or `error`. Only text frames are accepted; binary frames receive an `unsupported_frame` error.

Failover applies only to upstream errors classified as retryable key-, model-, or channel-level failures. Client input errors, unrepresentable protocol conversions, and oversized messages do not fail over. Switching across keys, URLs, channels, or transports occurs only before any visible non-heartbeat event has been committed downstream. One same-upstream native WebSocket reconnect uses the separate semantic boundary described below.

| Current upstream | Next action | ccLoad behavior | Client behavior |
|---|---|---|---|
| HTTP/SSE fails before a visible event is committed | Try another HTTP/SSE candidate | Switches internally and replays the complete transcript | None |
| Native WS disconnect or `previous_response_not_found` before a semantic event | Reconnect the same upstream | Reconnects once internally and replays the complete transcript | None |
| Native WS fails before a visible event is committed | Switch to HTTP/SSE or another native WS candidate | Switches internally and replays the complete transcript | None |
| Native WS handshake rejection or EOF | Fall back to HTTP/SSE on the same channel, key, and URL | Falls back internally and replays the complete transcript | None |
| HTTP/SSE | The next candidate is native WS | Sends `502/server_error/upstream_unavailable`, then closes downstream with code `1011` | Reconnect with the same session hint and send the complete conversation input without `previous_response_id` |

For the same-upstream native WebSocket reconnect, `response.created`, `response.queued`, and `response.in_progress` are non-semantic, so ccLoad may still reconnect once after those events; every other event crosses that reconnect boundary. Those three lifecycle events are still visible events committed downstream, so they do not imply that cross-candidate failover remains available. Once text, reasoning, a tool call, or another actual output has been forwarded, ccLoad does not switch or replay, avoiding duplicate output, tool calls, and charges. Oversized messages close with code `1009` and do not fail over; the close reason names `max_body_bytes` and its current value. Neither oversized WebSocket messages nor HTTP requests rejected with 413 appear in the request log. Look for the `[WARN]` line in the server log, which includes the path, token ID, and limit.

`upstream_connection_reuse_limit_seconds` limits how long upstream HTTP/1.1, HTTP/2, and WebSocket connections remain reusable, including connections in channel proxy pools. The default `0` leaves reuse unlimited. When a connection reaches a positive limit, it stops accepting new requests; an idle connection closes immediately, while an active request or turn finishes before closure. The next request opens a new physical connection. A native WebSocket reconnect replays the complete session transcript because an upstream Response ID is scoped to the physical WebSocket connection; this planned rotation is not reported as a request failure and does not cool down the channel.

All channel-upstream HTTP transports, including Antigravity's credential-isolated HTTP/1.1 pools, enable connection reuse with up to 20 idle connections per host and a 90-second idle timeout. At startup, each transport's total idle-connection capacity is sized to twice the persisted channel count, with a minimum of 2 and a maximum of 1024. Channel proxies and Antigravity credentials own isolated transports, so 1024 is a per-transport limit rather than a process-wide socket cap.

Reconnects must use the same API token and stable execution headers. `Session-Id` identifies the top-level Codex session; when `Thread-Id` is present, ccLoad combines both headers so the parent and every subagent thread own independent transcripts, Response IDs, and turn locks. Clients without `Thread-Id` retain the `Session-Id`-only contract. `prompt_cache_key`, body `session_id`, and other cache-routing hints do not identify an execution session and never serialize or share local conversation state. An execution session is in-memory and process-local: new installations retain at most 256 sessions with a process-wide transcript payload budget of 256 MiB. Existing database records are not migrated. The idle TTL remains 15 minutes by default (10 minutes is suitable for small-memory hosts). After all downstream attachments have been gone for five minutes, the one-minute cleanup loop closes the physical upstream connection, so actual reclamation takes about 5–6 minutes while the transcript remains until the session TTL. A stable session and its committed transcript are never evicted by session-capacity or memory-budget pressure before that TTL expires. When the session ceiling is full, only a new session identity is rejected; an existing stable session may continue. Once the committed payload is over budget, every new turn, including turns on existing sessions, is rejected before upstream work starts. Both limits use a WebSocket `429/rate_limit_error/rate_limit` event; retry after TTL reclamation, or change the setting and restart. A restart loses in-memory sessions, so the client must then resend the complete conversation input without `previous_response_id`.

The transcript budget is an admission threshold, not a strict allocation cap: turns already admitted are allowed to complete and commit. The finite worst-case overshoot is `responses_ws_max_sessions × max_body_bytes` in addition to the configured budget. Process restarts do not restore sessions or cumulative session metrics. Multi-instance deployments need sticky routing so reconnects reach the same instance. Otherwise, the client must send the complete conversation input without `previous_response_id`. Adjust session count, TTL, and transcript budget with `responses_ws_max_sessions`, `responses_ws_session_ttl_minutes`, and `responses_ws_max_transcript_bytes` in system settings. `GET /admin/runtime-metrics` reports the current effective payload as `transcript_bytes`; it excludes the Go runtime, WebSocket buffers, and temporary request-processing objects. The same response exposes WebSocket rejection counters, log queue/drop/persistence-failure counters, and—when hybrid storage is enabled—primary-sync backlog, failures, dropped tasks, and the last successful sync time.

**Codex Alpha Search (Native Passthrough Only)**:

`POST /v1/alpha/search` accepts the native Codex search payload. The `model` field is optional. This request family has no local conversion path: ccLoad tries the native endpoint, caches endpoint-missing responses per URL, and moves to the next URL or channel.

```bash
curl -X POST http://localhost:8080/v1/alpha/search \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "query": "golang channels"
  }'
```

For a regular channel base URL, ccLoad appends `/v1/alpha/search`. For an exact URL, set `exact: true` and make `url` point to the complete endpoint, for example `{"url":"https://upstream.example.com/v1/alpha/search","exact":true,"protocols":["codex"]}`. Responses-only fields `prompt_cache_key` and `prompt_cache_retention` are removed before forwarding.

## Model Thinking Suffix

Every protocol entry point accepts a thinking suffix appended to the model name, such as `claude-sonnet-4-6(high)`, `gpt-5.2(xhigh)`, or `gemini-3.1-pro(8192)`. ccLoad strips the suffix for routing, then writes the level into the request body's thinking parameters for the protocol actually forwarded upstream (Anthropic `thinking`, OpenAI/Codex `reasoning.effort`, Gemini `thinkingBudget`):

- **Levels**: `minimal` / `low` / `medium` / `high` / `xhigh` / `max`; a level beyond the upstream model's capability clamps to the nearest supported tier
- **Disable**: `(none)` or `(0)` turns thinking off
- **Auto**: `(auto)` defers to the upstream default thinking behavior, unless the model is covered by [dynamic reasoning effort](#dynamic-reasoning-effort)
- **Numeric budget**: a non-negative integer such as `(16384)` is forwarded as a token budget (Anthropic `budget_tokens`, Gemini `thinkingBudget`). OpenAI and Codex map 24,577–32,768 to `xhigh` and larger budgets to `max` where supported, clamping to the levels available on the model.

The suffix is not a model identity: routing, auth, cooldown, logging, and the upstream model name always use the base name, so channel model lists do not need suffixed entries. The HTTP proxy, Responses WebSocket, and admin channel testing all honor the suffix; channel custom request rules run later and can override the fields it writes. A parenthesized model name whose suffix is not a known level or non-negative integer (an upstream really named `foo(bar)`) passes through unchanged.

## Unified decision API

Create a decision channel under **Channels → Add → System One channel**, then call `POST /v1/systemone` with a ccLoad API token. Dynamic reasoning can stay disabled. Use the same `decision-auto` alias on several channels for cross-provider failover, or specify another configured decision model.

```bash
curl http://localhost:8080/v1/systemone \
  -H "Authorization: Bearer your-api-token" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "decision-auto",
    "state": "I was charged twice.",
    "questions": {
      "route": {
        "type": "choice",
        "instructions": "Which team should handle this request?",
        "criteria": {"billing": "Payment issues", "support": "Other issues"}
      }
    }
  }'
```

Read the selected team from `answers.route.choice`. The response is non-streaming JSON keyed by the original question names. It includes `usage.input_tokens` and `usage.output_tokens` when reported. Usage counts against the caller’s token.

- For portability, use `noul` for binary questions, `choice` for single selection and `score` for ordered levels indexed from zero. Use text for instructions and criteria.
- Jev, vllm-sr and custom System One channels retain their native format. Alibaba Cloud, Gemini and OpenAI receive structured `state` values as JSON text. Gemini and OpenAI support the three question types above. For unsupported requests such as `box` questions or extra media fields, ccLoad tries another eligible channel and returns HTTP 400 if none can represent the request.

## Dynamic Reasoning Effort

System setting `reasoning_auto` lets a fast decision model pick the reasoning effort turn by turn for the models you list. It is off by default.

1. Create a System One channel from **Channels → Add → System One channel**: pick a preset (TypeSafe, Gemini, OpenAI, Alibaba Cloud, vllm-sr or Custom) and enter the API key; the editor opens with the URL and a `decision-auto` → provider model redirect prefilled. Ordinary chat channels are too slow and are rejected both when saving the setting and at runtime.
2. Open **Settings → Dynamic reasoning effort**, enable it, pick the decision model, select the request models to cover (exact base names, no wildcards; an empty list enables nothing), and set the decision timeout (0.1–10 s, default 2 s). Apply, then **Save All Changes**; it takes effect immediately without a restart.

Configure the same decision model on multiple System One channels to enable failover. The provider is detected from the actual model after redirects, so choosing `decision-auto` as the decision model fails over across providers created from presets. Decisions use the existing channel priority, health and cooldown rules, trying the next candidate after a failure within the shared decision timeout. Existing configurations keep their decision model; `decision_channel_id` no longer restricts routing.

For covered models:

- Requests with no thinking suffix or with `(auto)` normally go to the judge, whose result overrides the baseline effort. Explicit levels, `(none)` and numeric budgets skip the judge.
- In automatic mode, Claude Code's standard compaction summary uses `medium`. The resumed task gets a fresh decision and does not inherit the summary's effort.
- A Codex subagent that starts with only an encrypted assignment keeps the client's effort until readable task details or tool results arrive.
- When judging a turn, ccLoad sends inline PNG, JPEG and WebP images from the current user or tool input to the decision channel and potentially to backup channels during failover. Jev, GPT, Gemini, SubQ, Alibaba Cloud and vllm-sr are supported. Earlier images appear as placeholders. Resizing and padding for Jev affect only the decision copy. External URLs, file IDs, other attachments and image batches that no candidate can accept trigger effort fallback.
- **Image privacy**. Text redaction does not detect or mask information in screenshots. Debug logs may store images sent for judging. Before enabling this feature, confirm that all decision channels can receive these images.
- Codex Persistent skips judging and reuse of previous decisions. Select it directly, since `(auto)` clears the baseline effort. The latest effort update in a session takes precedence over the baseline. Codex resolves Ultra to a fixed effort that remains subject to dynamic adjustment.
- Candidate levels come from the requested model's catalog (low–xhigh when unknown), so `max` is a candidate only when the catalog lists it; each attempt is then clamped to the actual upstream model, as with suffixes.
- A timeout, error or low-confidence answer keeps the session's previous level; when there is none, the request is sent as is and `(auto)` falls back to the model default.
- The decision never changes the model name or routing; channel custom request rules still run last and can override it.

## Multimodal Fallback

For Responses requests, images and files returned by functions and custom tools also trigger fallback. A string result qualifies only if it encodes an array of text or image parts with at least one usable image.

System setting `model_multimodal_fallback` maps non-vision models to fallback models as a JSON object `{"text-model":"fallback-model"}` (max 64 mappings / 8 KB; keys are normalized to the lower-cased base name, values may carry a thinking suffix). When a request contains non-text content — images, files — ccLoad rewrites the incoming model to the fallback **before** thinking-suffix handling and token, channel, and Key filtering, so routing, cooldowns, and logs all follow the fallback model. HTTP entries inspect the client-protocol body; Responses WebSocket turns inspect the complete conversation transcript, so an image that entered the history keeps every later turn on the fallback deterministically. Open **Multimodal Fallback Models** on the settings page to edit the mapping. Like the other hot-reloaded settings, saving only this mapping takes effect immediately; a commit that touches any other setting still restarts the process about two seconds later.

## Privacy Redaction

Open **Settings → Privacy redaction**, next to **Dynamic reasoning effort**. Masking is off by default. Enable it, select **Apply to settings** to validate the draft, then **Save All Changes** to put it into effect immediately without restarting.

- **Basic rules** has group switches for **Keys and passwords** (such as API keys, private keys, and JWTs) and **Personal information** (such as email addresses, Chinese mobile and ID numbers, and bank cards). Choose whether to redact or block each detected type. Extended types with independent detection can also be turned off. Home-directory usernames and `user@host` have separate detection switches and share the same action for username matches. Hostname matches have their own action. The allow list matches whole values case-insensitively and exempts them from both redaction and blocking.
- **Custom rules** lets you configure the word list and prefix or RE2 rules. Set an action for the word list and for each custom type. All rules that produce the same type share its blocking action, including built-in rules.
- **Test preview** uses the draft as if privacy redaction were enabled, even before you apply it. This ccLoad instance processes the sample locally to show the blocking decision, redacted text, and replaced values. The editor keeps the sample in memory, reruns it when you return to the tab, and clears it when you close the editor.

Matches are redacted by default. A match set to block stops the outbound request. HTTP requests return 400, and the admin log records the rejection without a channel. The error and log list the blocked types in the first matching text or tool result, without the original values. For example, `request blocked by privacy policy: PRIVATE_KEY, API_KEY`. Clients can see custom type names, so keep sensitive information out of those names. If a type selected for blocking can no longer be detected, the editor flags it. Restore a rule that can detect it or remove the invalid blocking action before applying. English password fields use `SECRET`. Connection string passwords and Chinese, Japanese, and Korean password labels use `PASSWORD`.

Custom words and rules work independently of the two built-in switches. The word list supports case-insensitive and whole-word matching. To import rules, paste a JSON array, one prefix per line, or tab-separated rows with the type, `prefix` or `regex`, and the pattern. Preview the additions and skipped duplicates, append them to the draft, then apply and save. Copy the rules as JSON to export them.

Each **API Token** follows the global switch by default. Force masking on to use the configured rules even when global masking is off. **Forcing it off skips both masking and blocking for new content.** Existing mappings can still restore replies. Changes apply to subsequent requests and WebSocket turns.

Matched text becomes a stable placeholder before being sent upstream and is restored in HTTP, SSE, and Responses WebSocket replies. Reversible mappings are isolated by caller API token and held only in this process. Existing mappings continue restoring replies after masking is disabled; they expire after 24 idle hours or a process restart. When mapping capacity is full, values unused for over an hour are evicted, least recently used first; if capacity is still insufficient, the request is rejected rather than sent in clear. A client must replay full history if hidden upstream history still references placeholders that are no longer mapped.

Secret detection recognizes credentials in common command-line options, code assignments, environment variable lists, HAR records, and Markdown labels and tables. Unquoted values are masked only when they look like a password or a random string. For syntax specific to less common commands, add a custom rule.

Secret detection also covers credential query parameters such as `token` and `sig`, and long path segments that look like tokens in links in message text. If a model percent-encodes a placeholder in a link, ccLoad restores it and URL-encodes the original value.

ccLoad restores visible reasoning text for display. On subsequent requests, return that text together with the complete signature and preserve the original parts. This lets ccLoad reconstruct the signed text even after a restart or after masking is disabled. If a placeholder spans both signed and unsigned Gemini thought parts, ccLoad keeps that placeholder as received so each part can be replayed accurately.

With debug logging enabled, logs contain only placeholders, never the replaced values. The debug log dialog highlights placeholders and summarizes, at the top, how many values were masked in the upstream request, how often they occur, and their types.

The **Privacy redaction** group in **Settings → View Runtime Status** shows whether masking is enabled, how many requests were masked, average masking time, replacements per category, placeholder restoration counts, requests blocked by masking failures, and the mapping dictionary's tokens, entries, and size. Counts accumulate for this process and reset on restart.

**Restored placeholders** counts each successful restoration in the response. **Unrestored placeholders** counts complete placeholders with a confirmed restoration failure, once per distinct placeholder in a request or WebSocket turn. Unknown markers and incomplete prefixes, such as markers from code examples or expired placeholders, pass through as received. **Responses with unrecognized markers** counts each request or turn containing such a marker once and writes a server log line: `unknown_placeholder=true` means a complete placeholder had no known mapping, and `incomplete_prefix=true` means an incomplete prefix appeared.

In the log table, a purple 🛡 badge in the **Message** column means that attempt sent placeholders upstream. The badge counts distinct replaced values. Hover over it to see the categories.

In message text, ccLoad masks credentials in authorization headers, quoted curl `-H` and `--header` arguments, Cookie and Set-Cookie. Recognized long credentials stay masked when the same caller repeats them alone. Short values and Digest signatures require context to avoid matching ordinary words. Actual HTTP authentication headers remain unchanged.

When rules overlap, the preview lists the types that triggered blocking separately from the replacements. Requests blocked before sending add no new mappings to the shared dictionary. An automatic reasoning decision has its own outbound check. Blocking it stops further attempts to select a reasoning level. The main request follows the usual fallback and still goes through its own check.

Admins can view redaction time in the log details. Reasoning decisions have their own scan times. The first business attempt includes the initial scan. Retries count only additional scanning. Runtime status averages the total per scanned request or WebSocket turn and counts both policy blocks and masking failures, excluding requests where only the reasoning decision was blocked. Documentation placeholders such as `YOUR_API_KEY` in request text are not masked.

Masking covers recognized text, not image/audio/file content, authentication headers, protocol identifiers, or encrypted reasoning. Rules can miss values or produce false positives; custom rules and allowed values can refine them. Existing logs are not scrubbed. Capacity or processing failures reject the request rather than sending it unmasked.

## Local Token Counting

Quickly estimate request token consumption (no upstream API call needed):

```bash
curl -X POST http://localhost:8080/v1/messages/count_tokens \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "model": "claude-sonnet-4-6",
    "messages": [
      {"role": "user", "content": "Hello, how are you?"}
    ],
    "system": "You are a helpful assistant."
  }'

# Response example
# {
#   "input_tokens": 28
# }
```

**Features**:
- ✅ Compliant with Anthropic official API spec
- ✅ Local estimate: no upstream call, no API quota consumption
- ✅ Supports system prompts, tool definitions, large-scale tool scenarios
- ✅ Requires auth token (configure at `/web/tokens.html`)

## Channel Management

If a Codex OAuth channel reports that automatic renewal has failed, reauthorize the account. Its current access token can continue serving requests while valid. When a refresh outcome is uncertain, such as a response lost after the provider processed the exchange, ccLoad persistently records the attempt and stops resubmitting that refresh token. Restarting, deleting the channel, or importing the same credential does not clear the restriction. Reauthorization with a new grant restores automatic renewal.

Back up and restore the complete authoritative database, including credentials and refresh records. In hybrid storage mode, refresh records are written only to the local SQLite database after it is enabled, so back up both. If the local database is lost, restored credentials claim a refresh once, which may in rare cases trigger the provider's replay detection.

Manage channels via Web interface `/web/channels.html` or API. The admin API examples below use an Admin API Key (v5.5.0 or later), generated in Settings; see [Token Authentication System](configuration.md#token-authentication-system) for its permissions:

```bash
# Add a channel with per-URL protocol capabilities
curl -X POST http://localhost:8080/admin/channels \
  -H "X-Admin-API-Key: your_admin_api_key" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Claude-API",
    "api_key": "sk-ant-api03-xxx",
    "urls": [
      {"url": "https://api.anthropic.com", "protocols": ["anthropic"]},
      {"url": "https://api2.anthropic.com"}
    ],
    "protocol_transform_mode": "auto",
    "priority": 10,
    "rpm_limit": 0,
    "max_concurrency": 0,
    "models": [{"model": "claude-sonnet-4-6"}, {"model": "claude-opus-4-6"}],
    "enabled": true
  }'
```

**OpenAI-compatible upstream example**:

```bash
# Add a channel using the OpenAI wire protocol
curl -X POST http://localhost:8080/admin/channels \
  -H "X-Admin-API-Key: your_admin_api_key" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "OpenAI-Compatible",
    "api_key": "sk-xxx",
    "urls": [
      {"url": "https://api.openai.com", "protocols": ["openai"]}
    ],
    "protocol_transform_mode": "auto",
    "priority": 10,
    "rpm_limit": 0,
    "max_concurrency": 0,
    "models": [{"model": "gpt-4o"}],
    "enabled": true
  }'
```

> This works with any OpenAI-compatible provider by changing `urls[].url` to its API base URL. Omit `/v1` and endpoint paths because ccLoad appends them for the selected protocol. The `protocols: ["openai"]` declaration routes the channel as an OpenAI upstream.

> **Protocol behavior**: Each `urls` entry may list `protocols` (`anthropic`, `codex`, `openai`, `gemini`). A non-empty list is authoritative. See [Protocol Routing](architecture.md#protocol-routing) for how the `upstream`, `auto`, and `local` modes choose the upstream protocol.

> **Multi-URL Note**: `urls` is an ordered array of `{url, exact, protocols}` objects. `exact: true` means the URL is already the complete upstream request URL. The system uses latency-weighted selection and independent URL cooldown; local mode first partitions explicitly declared URLs ahead of automatic ones while preserving order inside each group.

> **Model Entry Note**: each `models` element is `{model, redirect_model, disabled, pricing}`. A channel may configure the same `model` on multiple rows with distinct `redirect_model` targets. Enabled, uncooled rows rotate in order, each with its own disabled state and price; retries across keys, URLs, and protocols keep the selected row. After an exact redirect, the target's first enabled row may supply one further redirect (`A→B→C` sends A to C); the lookup stops there and does not advance B's rotation cursor. The model disappears from the channel only when every row is disabled. Admin tests may specify `redirect_model` to test one row; scheduled checks use enabled rows only.

> **Per-key model allowlist**: each `api_keys` entry may carry an `allowed_models` string array restricting which models that Key serves. Omitting it, leaving it empty, or passing `"*"` means unrestricted, preserving the previous behavior. Every listed model must already exist in the channel's `models` (unless the channel declares a wildcard model), otherwise the save is rejected; on save the names are normalized to the channel's canonical casing, deduplicated, and capped at 2000 encoded bytes. Matching runs on the **channel-side logical model**: fuzzy matching happens first, the allowlist is checked next, and `redirect_model` rewriting happens afterwards, so list channel model names rather than upstream ones. Keys are filtered by model before the key-retry loop; when no Key in a channel serves the requested model, that channel is skipped without cooldown and without recording a failure. In the web UI use **Model Scope** on the Key row, and **Detect This Key** to probe the upstream models and match them against the channel models. This fits relays where different Keys carry different model entitlements.

> **Independent-key relay fallback**: In the channel editor, open **Advanced → Other** and enable **Try another key on failure** only when the channel's Keys reach independent upstream providers behind the same relay. For retryable model- or channel-level upstream failures (such as 5xx, connection errors, and first-byte timeouts), ccLoad then cools the current Key and tries another Key in that channel before moving to another channel. The option is off by default, preserving the normal model/channel cooldown behavior.

> **RPM Limit Note**: `rpm_limit` is a per-channel request cap over a rolling 60-second window; `0` means unlimited. Proxy forwarding, manual tests, single-URL tests, and scheduled checks all count toward the cap. Multi-URL failover counts each actual upstream HTTP request. The counter is in-memory: restart clears it, and multiple instances count independently.

> **Concurrency Limit Note**: `max_concurrency` is a per-channel cap on simultaneous in-flight upstream requests; `0` means unlimited. A slot is acquired before the upstream request starts and released when the response body is closed, so streaming requests hold the slot until the stream ends. Over-limit channels are skipped without cooldown. The counter is in-memory and per instance.

> **Weight Note**: channel `weight` (0–10000) splits traffic among channels of the same priority with smooth weighted round-robin. `0` (default) is automatic and uses the usable key count; a positive weight replaces it, so partial key cooldown does not shrink the channel's share. Each `api_keys` entry may also set `weight` (0–10000, `0` counts as 1) to split traffic among keys of the same key priority; key weights never change the channel weight. Session affinity takes precedence over weights. On update, an omitted `weight` keeps the stored value and an explicit `0` resets to automatic. OAuth channels reject key weights.

### Z.ai Coding Plan (ZCode)

In the channel manager, choose **Z.ai Coding Plan**, select **International Z.ai** or **China BigModel**, then authorize in the browser or import a Coding Plan API key for that site. Accounts from different sites are saved separately, even when they share the same email address. API-key import remains available when the provider's browser OAuth flow is unavailable.

Browser authorization supports both ZCode trial plans and paid Coding Plan subscriptions, including accounts with only a trial plan. Paid models come from the account catalog, with models.dev and the built-in list as fallbacks. Trial models come from the account's actual plans and include `-Trial` aliases. The channel card shows paid quota windows and trial balances with their start and expiry times.

In the Z.ai channel credential editor, **Prefer trial quota** is enabled by default and saves immediately when toggled. Ordinary models use eligible trial quota first and may fall back to paid service if the trial request fails before output starts. Turn it off to prefer paid service; accounts with only a trial plan still use their trial quota. Explicit `-Trial` models never fall back to paid service. This preference uses the existing credential JSON and requires no database migration.

API keys alone only provide paid access. Trial access requires a ZCode login, which must be renewed when it expires. Reauthorizing an existing channel adds newly discovered models; you can also refresh the model list manually.

### Cursor

In the channel manager, choose **Cursor** and import a Cursor user API key. ccLoad exchanges it for a control-plane session; browser login and session `accessToken` import are intentionally unavailable because they cannot authenticate inference. Identity and quota refresh use `api2.cursor.sh`; model discovery calls the SDK Bridge's `ListModels`, keeps native model IDs, and lists speed and context options supported by the account. For example, `composer-2.5-slow` selects standard speed and `claude-haiku-5-5@300k` selects the 300k context window. A combined context and speed option appears only when the catalog lists that combination. After import or **Fetch models**, Codex and Gemini listings report the nominal context window from the account catalog. For example, `@300k` reports `300000`. Fetch models once on existing channels to populate context windows and reasoning levels. Codex lists the supported levels, and automatic reasoning selects from the levels shared by eligible routes. When visible routes disagree or lack a recorded window, the listing uses its usual static metadata. At startup, a Cursor channel makes ccLoad locate and probe an existing `cursor-sdk-bridge` in the background; if none works, it downloads the pinned official archive, verifies its embedded SHA-256, and atomically installs it under `cursor-sdk/bin/<version>` beside `SQLITE_PATH`, or in the OS user cache when `SQLITE_PATH` is unset (system temp is the final fallback). This does not block HTTP startup, and no Cursor CLI installation is required. Manual and offline downloads are available from the [official Cursor SDK Bridge release page](https://github.com/cursor/sdk-bridge/releases).

The SDK Agent allows only Cursor's `mcp` capability group: SDK custom tools are exposed through Cursor's synthetic `custom-user-tools` MCP server, while shell, file, and other built-in tools remain disabled on the gateway host. Client functions are registered through `LocalAgentOptions.custom_tools`. ccLoad serves the authenticated loopback `SdkCustomToolCallbackService`, returns each native callback as an Anthropic `tool_use` or OpenAI `tool_calls` item, and keeps that Agent suspended until the client sends the matching result on its next turn. When a parent and its subagents share one Cursor channel, each thread should send its own stable `Thread-Id` and keep the original `Session-Id` on each request. Claude Code Messages can use its native session identifier and `X-Claude-Code-Agent-Id`. Submitting a tool result or replaying a reply requires the same identifiers as the original call.

To continue a Responses request with `previous_response_id`, send the same `Session-Id` on both requests. Give each concurrent thread its own stable `Thread-Id`. You can also resend the full history and omit `previous_response_id`. Cursor supports ccLoad summaries through `/v1/responses/compact`. Return all results from a parallel tool batch together. If a result was missing, you can retry the complete batch with the original call IDs. For one tool at a time, set `parallel_tool_calls: false` or, with Anthropic Messages, `tool_choice.disable_parallel_tool_use: true`.

When returning tool results to an active run, omitting the tools list inherits its current permissions. An explicit empty list disables subsequent calls. Tool results can include inline screenshot and text blocks.

The channel card can refresh included / API / Auto spend windows from `DashboardService/GetCurrentPeriodUsage`.

### Vertex AI

In channel management, click **Add → Vertex** and upload or paste a Google Cloud service account key JSON (a CLIProxyAPI Vertex credential file also works). The location is optional and defaults to `global`; `us` and `eu` use regional endpoints (REP), and other regions such as `us-central1` use their regional host. The location only sets the upstream URL of a new channel. ccLoad signs a JWT with the service account to mint access tokens and serves Gemini models through the Vertex publisher endpoint. Model fetch is supported; quota queries are not. Re-importing the same service account replaces the key on its existing channel and enables it instead of creating a new channel.

### OpenCode Zen / Zen Go

In channel management, click **Add → OpenCode** and choose Zen or Zen Go. The URL is prefilled (`https://opencode.ai/zen` or `https://opencode.ai/zen/go`); enter an OpenCode API key, then fetch or configure models. OpenCode serves different protocols per model, so ccLoad probes them and remembers which protocol works for each model. Zen Go channel cards can refresh quota windows.

### Endpoint reachability

Enable **Endpoint reachability check** on an API-key channel to see status below its name and URL. Hover for details or click to check all enabled addresses now. Checks are off by default and run independently of scheduled model tests. The normal interval is 1–1440 minutes. New channels default to 15 minutes. Existing channels keep their settings. Each HEAD request uses the channel proxy, omits credentials and query parameters, and makes no inference call.

Each address has its own schedule. Network failures and 5xx service errors count toward the same failure streak. A 501 response can mean the server does not support HEAD, so it counts as reachable, as do 403 and 404.

After each of the first two consecutive failures, the gateway checks the address again after 10 seconds. The third consecutive failure temporarily removes it from normal routing. Checks then run at intervals of 5, 10, 20 and 30 minutes, continuing every 30 minutes until recovery. Recovery resets the failure count, clears only the reachability cooldown and restores the normal interval. If every enabled address enters cooldown, the all-cooled fallback setting applies. Three days of continuous failures trigger a warning without disabling the channel. Probe history resets on restart.

### Management Account (API-Key Channels)

Click **Check balance** before saving to query a draft account without a model or inference key. Use the panel URL and management credentials, including the New API user ID if required. Sub2API accepts an active login session or account credentials. This preview does not save the draft.

API-key channels can optionally bind an upstream management account for balance queries and daily check-ins. In the channel editor, open **Advanced → Management Account**, choose a profile, and enter the upstream credentials:

| Profile | Balance | Check-in | Notes |
|---------|---------|----------|-------|
| **New API** | ✅ | ✅ | Optional `user_id` for multi-tenant sites |
| **Sub2API** | ✅ | ❌ | Balance only |
| **Sub2API Pro** | ✅ | ✅ | Subscription-based balance with daily/weekly/monthly windows |

**Daily auto check-in**: Enable it in the management account panel and set a time (HH:MM, server local time). ccLoad scans every minute; a missed window is caught up on the next scan. Check-in results are recorded as `checkin` audit log entries visible on the logs page. Profiles without check-in support (Sub2API) are silently skipped.

**Manual operations**: The channel card provides **Refresh Balance** and **Check-in** buttons. The same operations are available via Admin API:
```bash
# Refresh balance
curl -X POST http://localhost:8080/admin/channels/:id/management-account/balance \
  -H "X-Admin-API-Key: your_admin_api_key"

# Manual check-in
curl -X POST http://localhost:8080/admin/channels/:id/management-account/checkin \
  -H "X-Admin-API-Key: your_admin_api_key"
```

> **CSV round-trip**: Export includes `management_daily_checkin_enabled` and `management_daily_checkin_time` columns; import can update check-in settings without touching credentials. The `oauth_credential` column carries both OAuth credentials and management envelopes for cross-instance migration.

## Custom Request Rules (Advanced)

The "Advanced" button in the channel editor opens a secondary modal that lets you rewrite the **HTTP headers** and **JSON request body** forwarded upstream at channel granularity. Typical use cases include `User-Agent` override, forcing API version headers, or tweaking fields like `thinking` / `max_tokens`. Rules apply in configured order and take effect for all subsequent requests on that channel as soon as they are saved.

**Action matrix**:

| Target | `remove` | `override` | `append` |
|---|---|---|---|
| HTTP Header | Delete the named header (supports token-level removal on multi-value headers such as `Anthropic-Beta`) | `Header.Set` replaces all values | `Header.Add` appends a value (multi-value semantics) |
| JSON Body | Delete a field/array element by dotted path | Set the value at a path, creating intermediate nodes as needed | Not supported (ambiguous in JSON) |

**JSON path syntax**:
- Dotted path + numeric array index: `thinking.budget_tokens`, `messages.0.role`, `generation_config.temperature`
- Values accept any JSON literal: number `0.7`, boolean `true`, string `"claude-opus-4-6"`, object `{"type":"adaptive"}`, array `["a","b"]`

**Safety constraints** (hard-enforced server-side even if the frontend is bypassed):
- **Auth header blacklist**: any rule targeting `Authorization`, `x-api-key`, or `x-goog-api-key` (case-insensitive) is silently ignored and logged via `slog.Warn`
- **CRLF injection guard**: header names/values must not contain `\r\n`
- **Non-JSON body passthrough**: requests without `application/json` content type, empty bodies, or bodies that fail to deserialize are forwarded untouched without blocking
- **Capacity caps**: ≤ 32 header rules and ≤ 32 body rules per channel, each value ≤ 8 KB; violations return HTTP 400

**Typical example**:
```jsonc
{
  "custom_request_rules": {
    "headers": [
      { "action": "override", "name": "User-Agent", "value": "claude-cli/1.0 (custom)" },
      { "action": "remove",   "name": "Anthropic-Beta", "value": "context-1m-2025-08-07" },
      { "action": "append",   "name": "Accept", "value": "application/json" }
    ],
    "body": [
      { "action": "override", "path": "thinking", "value": {"type":"adaptive"} },
      { "action": "override", "path": "max_tokens", "value": 4096 },
      { "action": "remove",   "path": "stop_sequences" }
    ]
  }
}
```

> **Interaction with built-in logic**: Custom rules run **after** the anyrouter `anthropic-beta` injection and anyrouter adaptive-thinking fallback, so they can override or remove those fields. Generated Anthropic requests use `thinking.type=adaptive` plus `output_config.effort` for thinking depth; anyrouter `/v1/messages` additionally fills missing thinking and normalizes legacy `thinking.type=enabled`. Authentication headers remain unmodifiable at all times.

## Batch Data Management

Supports CSV format for channel config import/export:

**Export Config**:
```bash
# Web interface: Visit /web/channels.html, click "Export CSV" button
# API call:
curl -H "X-Admin-API-Key: your_admin_api_key" \
  http://localhost:8080/admin/channels/export > channels.csv
```

**Import Config**:
```bash
# Web interface: Visit /web/channels.html, click "Import CSV" button
# API call:
curl -X POST -H "X-Admin-API-Key: your_admin_api_key" \
  -F "file=@channels.csv" \
  http://localhost:8080/admin/channels/import
```

**CSV Format Example**:
```csv
name,api_key,urls,priority,model_entries_json,enabled
Claude-API-1,sk-ant-xxx,"[{""url"":""https://api.anthropic.com"",""protocols"":[""anthropic""]}]",10,"[{""model"":""auto"",""redirect_model"":""claude-sonnet-4-6""},{""model"":""auto"",""redirect_model"":""claude-opus-4-6""}]",true
```

**Features**:
- Auto column name mapping (Chinese/English)
- Smart data validation with error messages
- Incremental import and overwrite update
- UTF-8 encoding, Excel compatible
- `oauth_credential` includes both OAuth credentials and API-key channel management envelopes for cross-instance migration; treat exported CSV files as sensitive and delete them after use

Upgrade note: new CSV exports use only `model_entries_json` for ordered model rows, disabled states, and prices. Legacy `models`/`model_redirects`/`model_pricing` columns remain importable on their own; mixing them with the new column is rejected. The existing two-step `A→B→C` redirect remains available alongside multiple A targets; a third redirect is not followed.

## Monitoring and Admin Console

The admin console shows requests, logs, token usage, and channel state in real time:

![ccLoad Dashboard](../../images/ccload-dashboard.webp)
![ccLoad Logs](../../images/ccload-logs.webp)
*Real-time Monitoring Dashboard: Claude Code, Codex, OpenAI, and Gemini platform metrics at a glance*

**Core Features**:
- 📈 **24-hour Trend Charts** - Request volumes clearly visualized with peaks and valleys
- 🔴 **Real-time Error Logs** - Instantly detect which channel has issues; abort an in-flight request directly from the logs page — the abort is classified as an upstream disconnect, so the request fails over instead of looking like a client cancellation
- 📊 **Channel Call Statistics** - See which channels are performing well with data-backed insights
- 💬 **Model Testing Workbench** - Test by channel, by model, or in a chat-style model testing workflow:
  - Upload or paste images in chat mode to verify multimodal requests directly
  - Toggle reasoning level, built-in search, and streaming to inspect transformed upstream behavior
  - Export conversations as Markdown or HTML for review, incident notes, or regression records
  - Generate images in a dedicated tab via the Images API or Chat Completions, with the prompt preserved across page reloads
- ⚡ **Performance Metrics** - Latency, success rates, and bottleneck detection
- 💰 **Token Usage Stats** - Know exactly where your budget goes:
  - Custom time range selector for flexible analysis
  - Per API token ID classification for multi-tenant billing
  - Supports Gemini/OpenAI cache token visualization
- 📶 **Proxy Traffic** - The Received and Sent columns on the statistics, logs and API tokens pages add up the bytes received from and sent to both clients and upstreams; requests still in progress show live figures on the logs page, and the Traffic card on the overview page shows the total and trend for the selected range, where Usage Breakdown also lists both directions by model, channel, request protocol and channel type. The trends page can switch to Traffic to plot both directions. Only body bytes as transferred are counted (no headers or TCP/TLS overhead), so figures differ from NIC counters and cloud bills. When a request switches channels, its client-side bytes are counted on the last channel's log. Figures come from the request logs and are kept as long as the logs are; the All range on the API tokens page shows cumulative totals, which do not include traffic. For Cursor channels only the data between ccLoad and the local Bridge is counted, not the internet traffic to Cursor's servers, so it cannot be used to estimate bandwidth cost. Turn off **Show traffic** under UI Preferences in System Settings to hide all of this
- 🎛️ **Log Column Customization** - Click the gear icon to show/hide columns, settings auto-saved to browser
