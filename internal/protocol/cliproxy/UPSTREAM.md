# CLIProxyAPI translator provenance

- Repository: `https://github.com/router-for-me/CLIProxyAPI`
- Module source path: `github.com/router-for-me/CLIProxyAPI/v8`
- Last synchronized commit: `fb3ba1e15de80ffc2465c635ce82f8e4fe70fe0d` (official `v8.1.35`)
- Synchronized at: `2026-12-22`

This directory is maintained by one atomic synchronization operation. It currently
contains the four-protocol conversion core. Allowlisted provider-specific pure
translators enter `providers/` through that same operation; the provider section
below records what is actually present. Core and imported provider adapters always
share the same upstream commit and synchronization date. Authentication,
configuration, routing, cache services, plugins, dynamic registries, executors,
and network refreshers are intentionally excluded. ccLoad-specific generic wire
adaptation lives in `internal/protocol/builtin`.

The machine-readable core scope and the reviewed core/provider per-file delta
for the latest atomic synchronization live in
`.agents/skills/sync-cliproxy-core/references/core-snapshot.manifest`. Full sync
verification compares the previous immutable commit with the commit above and
fails on every unclassified or unstamped core change. The manifest deliberately
does not carry a second commit or date; the previous commit is anchored to the
version of this file stored in Git `HEAD` before the synchronization edits.

## Core snapshot

The four-protocol snapshot maps `internal/translator` to
`internal/protocol/cliproxy`. Pure helpers from `internal/signature`,
`internal/thinking`, `internal/util` and `internal/client/codex/apply-patch`
live under `signature`, `thinking`, `util` and `applypatch` respectively.
In this interval Chat-to-Responses streaming tolerates `finish_reason` that
arrives before the tool arguments end or repeats on every frame, and recovers a
complete bare `apply_patch` body through the `ChatApplyPatchHandler` context
hook. The edit callback added by `38bebf425`
(`SanitizeOrphanResponsesToolOutputsInputDocWithCallback` and its Codex request
caller) is not imported: it only avoids repeated serialization in the excluded
executor and changes no wire output.
Gemini image capability resolves shared model IDs within the Gemini, Vertex,
AI Studio, Antigravity and Gemini CLI static catalogs through the local
`registry.LookupStaticModelInfoByChannel`. It omits the dynamic-registry
pass and the upstream `Type`/`MetadataModelID` checks because the local
`ModelInfo` has neither field. Interactions-only helpers
(`common/interactions_tool_choice.go`, `util/json_schema_refs.go` and
`NormalizeJSONSchemaNumericConstraintsDoc`) are not imported.
The Gemini-to-Gemini response converter and its tests remain excluded.

## Maintained integration differences

The [protocol guide](../../../.claude/agent-guide/protocol.md) documents the
Registry contracts. The [proxy guide](../../../.claude/agent-guide/proxy.md)
and [upstream guide](../../../.claude/agent-guide/upstream.md) document the app
ports for stream termination, retry, authentication and provider wire behavior.
The manifests record individual source mappings and test exclusions.

### Request and response boundaries

- Snapshot JSON paths use `moego/ojson` through the local `util/gjson.go`
  aliases. The app's tidwall readers use their own event views. The core stays
  independent of the upstream runtime, endpoint handlers and dynamic registry.
- Same-protocol traffic uses the Registry's passthrough path. Native Gemini
  retains the original usage fields and frames. ccLoad does not run the
  upstream request normalizer or append a synthetic usage event.
  Vertex and Antigravity apply their own wire transformations at their outbound
  boundaries.
- Cross-protocol requests preserve remote media and valid file references where
  the target can represent them. If unsupported input empties an actual user
  turn, the Registry reports `RequestTranslationError` so the proxy can try
  another compatible route and return HTTP 400 if none can represent it.
  For example, Chat-to-Codex keeps the supported parts of a mixed user turn
  and rejects a video-only turn.
- Native JSON response conversion uses the original objects and usage fields.
  The stream boundary consumes tool-input validation errors and finalizes
  incomplete argument fragments after source terminal handling. Semantic
  completion can supply a missing terminator for cross-protocol conversion.
- The local Codex commentary carrier preserves commentary separately from the
  final answer, including replay through native Anthropic passthrough.
  Upstream's opt-in visible-commentary mirror and executor context stay excluded.
- Gemini and Antigravity preserve partial visible output on
  `MALFORMED_FUNCTION_CALL`. Zero visible output after that abnormal finish
  takes the error path. The app owns failover before output, committed-stream
  error delivery, and retention of tail usage. Bare Tink signatures associated
  with Vertex are removed only at confirmed incompatible outbound dialects.
- Antigravity conversion retains `functionResponse.response.result` for the
  existing Cloud Code wire and uses structured replacement of
  `cpaUsageMetadata` to produce `usageMetadata`. Summary visibility,
  account-scoped replay, and request finalization live in the app.

AICode uses the channel's Google OAuth client, a verified single-scope token
and the account's catalog on each request. Credentials and catalog entries
stay within that request. A Cloud Code continuation rechecks the original
account. ccLoad keeps its existing account-scoped signature replay cache.
Client-supplied signatures remain subject to the selected wire dialect's
validation; ccLoad does not build a cross-tenant index of signature owners.
Upstream Home's shared registry, CLI file ownership, pool-wide pause and
telemetry/client identity are outside this integration. Local cooling and
paid-credit admission remain per channel and credential.

### Tool and model contracts

- Responses client `tool_search` replays through Chat and Gemini. The
  Anthropic bridge rejects the client tool-search event types. Claude
  `tool_addition` remains available for ordinary tool declarations targeting
  Chat and Responses.
- Custom `apply_patch` uses the single string input envelope when bridged
  through function tools. Snapshot converters preserve identity and exact
  patch bytes; the app propagates conversion errors before reporting terminal
  success. Native Chat calls for nested custom declarations retain
  `type:"custom"` and raw input.
- Local catalog entries preserve configured models and describe the app's
  supported single-segment output, thinking capabilities and media types.
  Routing and account entitlement remain app concerns.
- Codex reasoning modes stay distinct from ordered effort levels. The app
  applies client version limits and leaves active Persistent requests alone.
  Vertex argument streaming remains opt-in through native requests or channel
  body rules. Interrupted calls fail explicitly and late signatures retain
  their standalone carrier when the adjacent call cannot be identified.

- `builtin/bare_apply_patch.go` implements the `ChatApplyPatchHandler` hook that
  upstream's executor supplies, with the same patch grammar and no diagnostic
  logging in `Reject`. The Registry supplies `[DONE]` after a semantic finish, so
  a complete bare patch is still recovered when the source omits `[DONE]`;
  upstream rejects it.

## Provider adapter snapshot

The canonical synchronization operation audits the semantic boundary in
`.agents/skills/sync-cliproxy-core/references/provider-adapters.md` and the sole
machine-readable file/exclusion/wiring/test allowlist in the adjacent
`provider-adapters.manifest`. Provider adapters are never synchronized in a
second pass or assigned an independent version.

Antigravity is the first eligible provider adapter:

- Upstream sources: `internal/translator/antigravity/{claude,gemini,openai/chat-completions,openai/responses}`
- Local destination: `internal/protocol/cliproxy/providers/antigravity`
- Snapshot status: synchronized at shared commit
- Delta: no non-Interactions changes to the Antigravity adapter in this interval.
- Excluded: dynamic `init.go` registration, noop/allocation tests, runtime cache/logging services, executors, auth, Interactions, and the two Claude request/response suites coupled to those runtime services
- The provider manifest lists the imported tests for each protocol. HTTP wire contracts cover requests, non-stream responses and streams from Claude, Responses, Gemini and Chat clients.

## Runtime review

The official `v8.1.32..v8.1.35` interval contains 23 non-merge commits. Three
only change README sponsor content. Of 20 runtime commits, four were ported,
14 were inapplicable and two are outstanding. None were covered or rejected.

### Ported

- `eaa493953` recovers complete bare `apply_patch` bodies in
  `internal/protocol/builtin/bare_apply_patch.go`.
- `d65cad05e` keeps tool arguments open across early or repeated
  `finish_reason`. When the source ends with incomplete arguments,
  `internal/app/proxy_forward.go:handleTranslatedStreamSuccessResponse` reports
  a truncated stream and the Responses client receives `response.failed`.
- `d13d5ee17` reads quota resets and `model_cooldown` from `response.error` in
  `internal/util/classifier.go:parseStructuredQuotaError`. Its duplex 1012
  replay does not apply.
- `811425bc4` ignores late results from attempts that started before a
  recovery. `internal/cooldown/manager.go` keeps the recovery times in process
  memory and compares them with the attempt start time. Only cooldowns with an
  explicit deadline are fenced. Exponential backoff, credential rejections and
  late successes keep their previous behavior.

### Outstanding

- `0545bd09a` and `f43c96fd6` translate Responses SDK Persistent requests and
  hosted `clock` tools for Codex OAuth. ccLoad has no such translation.

### Inapplicable

- Allocation and buffering changes without wire effects (`f7286dbea`,
  `a5624fe75`, `96c567ee3`, `1d02cfde0`, `b50ad772f`, and the runtime part of
  `38bebf425`).
- Plugin hooks, plugin shutdown and the plugin model catalog (`9ba759c9d`,
  `7b7df7a2f`, `04c87be99`).
- Configuration file handling: per-key account IDs and `-check-config`
  (`31461bdd1`, `8928acc3d`).
- Windows standby refresh gate (`d5188c837`).
- Collaboration namespace renaming (`04920b21a`). ccLoad passes native Codex
  tool namespaces through unchanged.
- Persistent state removal from compaction (`56eaf7974`). Local compaction runs
  only for translated requests, which never carry Persistent state.

## Synchronized tests

The core and provider manifests identify the mapped sources, tests and
reviewed exceptions. Both use the commit recorded above.

Tests for excluded packages are not copied. Performance-only benchmarks are
also excluded: the translator-wide benchmark requires the excluded dynamic
Registry and Interactions paths, while the Claude-to-Codex
benchmark measures allocation details rather than a wire contract. Upstream
`noop_optimization_test.go` files and allocation-reuse assertions are likewise
excluded because they test private implementation and memory reuse instead of
the public conversion contract. This also excludes
`TestParseGJSONBytesNoCopyReferencesInput`, `TestSortByDepthUsesSegmentsAndIsStable`,
and `TestByteEntropyRatio_SingleByteReturnsZero`: pointer identity, internal path
sorting, and entropy for a one-byte buffer rejected by the public validator's
length check do not define converter behavior. JSON parsing, nested schema
cleanup, and malformed/low-entropy signature rejection remain covered.
The Claude issue 8933 regression measures the two public sanitizers on 200
clean tool calls and verifies byte preservation and drop counts. The legacy
duplicate-key mutation test conflicts with local last-value semantics.
The `thinking` package keeps only the pure
conversion sources (`convert.go`, `suffix.go`, `text.go`, `types.go`); upstream's
runtime thinking application (`apply.go`, `configuration_update.go`, `strip.go`, `summary.go`,
`validate.go`, `errors.go`, `provider/`) and its tests stay excluded, as does
the upstream SDK translator Registry and its summary test. The OpenAI-to-OpenAI
Chat Completions no-op converter and its post-`[DONE]` tests are excluded because
ccLoad's Registry defines same-protocol traffic as byte-for-byte passthrough and
never registers same-protocol converters.
The `common/antigravity_tools.go` and `common/devin_tools.go` helpers and their
tests are also excluded: their tool-name mapping is used exclusively by the
unsupported Interactions translators, not the registered generateContent or
Chat Completions adapters. Gemini
Responses `trailing_signature.go` and its tests are excluded because they bind
the converter to the runtime reasoning replay cache; ccLoad keeps the explicit
pure-wire signature carrier and removes it before emitting Gemini wire data.

## Local contract fixes

The snapshot is intentionally maintained in ccLoad instead of imported as a
runtime module. ccLoad carries protocol fixes required by its Registry contract,
including canonical Anthropic JSON/SSE non-stream responses, terminal SSE
events, cross-chunk tool arguments, reasoning/signature propagation, usage
details, and mixed Chat Completions/Responses ingress handling.

The synchronized tests keep their upstream behavior coverage, with only these
documented adaptations:

- module imports point at `ccLoad/internal/protocol/cliproxy`;
- the excluded upstream SDK Registry helper calls the exported core stream
  converter directly;
- assertions follow ccLoad's public wire contract for native non-stream JSON,
  Gemini camelCase fields, Codex top-level `instructions`, system-only prompts
  preserved as the sole user content, terminal `[DONE]`, protocol-specific
  cache-creation usage, and unsigned Anthropic thinking preserved as OpenAI
  reasoning.
- Codex-to-OpenAI Chat Completions maps cache-write usage to both
  `prompt_tokens_details.cached_creation_tokens` and `cache_write_tokens` in
  streaming and non-streaming responses. It also preserves a valid upstream
  `service_tier` across the streaming lifecycle, and does not expose Codex
  encrypted reasoning carriers; readable reasoning summaries remain available
  as `reasoning_content`; the local top-level `cache_creation_input_tokens` alias
  remains accepted.
- Codex-to-Claude web search fixtures use `gpt-5.4` as the response model.
- Codex-to-Claude maps both top-level `cache_creation_input_tokens` and
  `input_tokens_details.cache_write_tokens` (including its
  `cache_creation_tokens` alias) to Anthropic
  `cache_creation_input_tokens`, and subtracts cache reads and writes from the
  reported uncached input count.
- OpenAI-to-Claude also subtracts both cache reads and writes from uncached input.
  It accepts ccLoad's `cached_creation_tokens` extension and top-level
  `cache_creation_input_tokens` alongside upstream's cache-write aliases, in
  streaming and native non-stream JSON. Upstream's tests are adapted to avoid
  counting cache writes twice.
- Claude-to-OpenAI relays `tool_result` images and documents in the following
  user message, matching upstream; OpenAI-compatible providers reject media parts
  inside `role: tool` content.
- Claude-to-OpenAI streaming emits the trailing empty-choices usage chunk only
  when the original request sets `stream_options.include_usage=true`; otherwise
  `message_stop` maps directly to the terminal `[DONE]` frame.
- Codex-to-OpenAI accepts both `reasoning_summary_text` and `reasoning_text`
  stream events. Non-stream output preserves ccLoad's full-content-first rule:
  reasoning `content` wins when present, with `summary` as the fallback, rather
  than concatenating two representations of the same reasoning. Chat
  separates visible messages with blank lines and puts commentary in
  `reasoning_content`. An indexed delta can wait for an item or terminal
  snapshot to establish phase, preserving the existing per-part recovery and
  citation positions. A failure terminal releases buffered message parts
  before the error; an error without any translated output remains eligible
  for failover. Chat-to-Codex retains uniquely identified explicit tool
  calls across intervening turns, with local turn inference for missing IDs.
- Codex-to-Gemini requests keep the caller's `stream` flag and do not force
  `reasoning.summary`.
- OpenAI Chat Completions-to-Responses keeps ccLoad's custom-tool namespace and
  usage extensions around the synchronized terminal state machine. Plain-text
  streams may still complete on `[DONE]` without `finish_reason`; reasoning-only
  streams without an explicit finish and partial/invalid tool streams do not
  report false completion. All buffered tool states participate in that guard,
  even before an ID or name arrives. An explicit reasoning stop still completes,
  while `length` and `content_filter` terminate as `response.incomplete` even
  when no message or tool item was emitted.
- OpenAI Chat Completions-to-Codex maps `web_search_options` to a Responses
  `web_search` tool while preserving its search context and user location.
- Claude-to-Codex keeps top-level system text in `instructions`, supports the
  broader ccLoad URL/file/redacted-thinking input shapes, and omits an empty
  `input` array for instructions-only requests.
- Claude-target Responses requests map a plain string `input` to a single user
  message. The former local branch was adopted upstream and removed locally.
- Claude/OpenAI Responses now preserves server-side web search as a replayable
  `web_search_call`, including encrypted result carriers and citation indices.
  Streaming and non-streaming output keep text/search/text order and contiguous
  output indices. The pure core intentionally omits upstream debug logging.
- Claude Fable, Opus 5, and Sonnet 4.6 targets drop a trailing assistant prefill
  and synthesize a user fallback when that was the only turn; compatibility mode retains the prefill.
  Claude-to-OpenAI Chat Completions assigns tool calls their own zero-based,
  contiguous indices instead of leaking Anthropic content-block indices.
- Claude-to-Codex maps `output_config.format` JSON schema settings to Responses
  `text.format`. Gemini-to-Claude reports cached prompt tokens separately as
  `cache_read_input_tokens` and subtracts them from uncached input tokens.
- Claude-to-Gemini preserves an absent adaptive effort and performs the
  excluded runtime `ApplyThinking` level normalization inline: exact target
  levels are retained, unsupported valid levels are clamped to the nearest
  declared level (lower wins ties), and Antigravity level-suffixed Gemini model
  names resolve capabilities through their base model.
- Claude Responses native non-stream JSON keeps ccLoad request-field echoing,
  cache-creation and reasoning usage details, and the same marked
  redacted-thinking carrier used by the synchronized SSE path.
  Both native JSON and SSE now report `max_tokens` as `incomplete`, mark the
  final partial output item, and carry `max_output_tokens` in incomplete details.
  Stream item completion waits until the next content block or message stop,
  when the final status is known; summary deltas can finish at content-block stop.
- Responses-to-Claude merges adjacent reasoning without moving it across tool
  calls and removes unsupported trailing thinking blocks. Default output limits
  are 32000 tokens (64000 for Fable), capped using the embedded catalog's
  `max_completion_tokens`; the local static loader now exposes that pure field.
- Claude-to-Codex and Claude-to-OpenAI retain tool-call/result adjacency across
  system reminders, including reversed parallel results. Claude-to-Codex downgrades
  incompatible strict JSON schemas instead of forcing optional fields to required.
- Gemini and Antigravity preserve mid-conversation reminders, merge eligible
  adjacent user turns, and retain model/signature boundaries. Tool-result images
  in Responses-to-Gemini are nested inside `functionResponse.parts`. Schema
  cleaning supplies missing array `items` for tool schemas without changing the
  Antigravity response-schema contract.
- Gemini Responses selects the primary candidate by index in JSON and SSE.
  Extra candidates contribute images with independent signature carriers.
  Primary text is flushed before those images. The Chat adapter keeps
  ccLoad's pending finish handling for sparse usage and blank finish reasons.
- Codex-to-Gemini accounting (`89d0772b0`) uses the shared usage mapper,
  including explicit zero counts and nonnegative visible output.
- Gemini Responses `[DONE]` finalization is upstream behavior as of
  `fork/v8.57.0`; the previously documented local divergence was adopted
  upstream.
- Gemini signature sanitization keeps upstream signature ownership and parallel
  function-call semantics without importing its runtime debug logger.
- Antigravity adapters keep only request-local conversion state. Runtime signature
  caches, dynamic model registries, and logging side effects remain outside the
  provider packages; OpenAI summary aliases are normalized locally as wire data.
  Claude-target finalization preserves compatible Claude thinking signatures and
  assigns Antigravity's validator-bypass signature to the first function call in
  each model turn; parallel sibling function calls remain unsigned. All supported
  ingress paths converge on this rule, preventing sequential tool history from
  being rejected before execution.
  OpenAI Responses reasoning effort does not inject `includeThoughts` in the
  pure converter; summary visibility remains an application runtime policy.
  The shared Antigravity wire finalizer also performs the excluded runtime
  `ApplyThinking` effort-alias normalization (`minimal` to `low`, `xhigh`/`max`
  to `high`) for every client protocol before the request is sent.
  Chat tool-result data URL images travel under `functionResponse.parts`
  while the response payload retains `response.result`. Removing an empty
  Claude model turn merges adjacent plain user turns while keeping paired
  tool-result turns separate. Stream terminal detection accepts string
  reasons from both field spellings and preserves later usage without
  treating placeholder reasons or unknown numeric values as completion.
  Signature-carrier validation now considers neighboring semantic blocks and
  carrier direction. Provider-native signature output was adopted upstream;
  the app owns account-scoped signature recovery. The app's
  existing protocol-mismatch guard still rejects OpenAI-only `developer` roles
  on the Anthropic Messages endpoint; synchronization does not broaden ingress.
  The complete provider-test audit also restored two omitted sanitizer cases.
  Signature cleanup now reuses the already decoded `UseNumber` object before
  serialization, matching upstream's duplicate-key handling while preserving
  large numeric arguments and ccLoad's first-call bypass signature. The former
  raw-path deletion could leave a signature hidden in a duplicate parent key.
  At `fork/v8.75.0`, upstream's Claude response adapter also tries to cache
  trailing signature-only carriers with an empty thinking-text key. Its cache
  rejects empty text. ccLoad preserves these carriers on the wire.
- Antigravity-to-Claude reports cached prompt tokens the same way Gemini-to-Claude
  does: `usage.input_tokens` excludes `cachedContentTokenCount` and the cached
  amount is reported separately as `cache_read_input_tokens`. Upstream subtracts
  in the streaming path only, so its non-stream JSON double-counts cached input at
  the full input price. Both `totalTokenCount`-based output fallbacks also add the
  cached amount back before subtracting the prompt, since `totalTokenCount`
  includes cached tokens while the adjusted prompt count does not; upstream omits
  this and bills cache-hit input as output tokens.
- Antigravity Chat and Gemini streams build the tool name map once per stream,
  including when no tool was renamed. Upstream (through `v8.1.36`) rescans the
  whole client request on every chunk in that case for Chat, and always for Gemini.
- Antigravity stream payloads are framed at the app boundary because the upstream
  executor normally supplies SSE delimiters; ccLoad writes provider chunks directly.
  The same boundary supplies the Gemini converter's legacy `ctx["alt"]` mode value;
  without it the synchronized converter intentionally emits no stream chunks.
  The app boundary preserves the client's streaming mode when choosing
  `generateContent` versus `streamGenerateContent`; both modes share the same
  ordered provider base-URL fallback policy.
- Executor/runtime parity remains implemented at the app boundary rather than in
  this snapshot. Antigravity uses refresh-token-scoped HTTP/1.1 pools with native
  keepalive limits and bounded LRU eviction. Its User-Agent is a fixed Hub
  version/changelist pair (the official updater manifest omits the changelist)
  shared by data, project/model, and quota requests (the OAuth token
  endpoint retains its native client UA); its request finalizer performs one
  object-tree rewrite per attempt. Claude OAuth preserves confirmed native and
  measured Haiku-helper request shapes, owns cache placement only for cloaked
  callers, rejects legacy mid-conversation system messages locally for Anthropic's
  first-party origin, and removes only automatically injected context management
  that outlives eligible thinking.
- ccLoad has no Kimi OAuth authenticator or executor. The upstream
  `models.json` may still include a top-level kimi catalog; ccLoad's
  `modelCatalog` does not deserialize that key, so Lookup never sees those
  models. Generic API-key channels remain model-agnostic and retain Kimi
  pricing and wire-format compatibility. The ccLoad-local
  `LookupThinkingLevels` reads every top-level catalog (including kimi, xai,
  meta and gemini-cli) for automatic reasoning levels only; translators keep
  using Lookup.
- `fork/v8.65.0` also rewrites Gemini function-call pairing validation to use
  short-circuiting `gjson.ForEach`; ccLoad carries that pure control-flow update
  while preserving its local `ccLoad/internal/protocol/cliproxy/util` import and
  established error strings.
- The target snapshot's Responses-to-Chat conversion still keeps ccLoad wire
  extensions for `reasoning.content`, cache-creation usage, `input_file`, and
  Responses `web_search` to `web_search_options`; these are intentional local
  contract differences and must survive future upstream syncs.
- Claude-target request converters derive a deterministic `metadata.user_id`
  from caller-supplied identity or stable request signals (prompt cache key,
  session/conversation ID, or the first user prompt). Explicit caller values
  remain unchanged; no process-global mutable identity or credential state is
  introduced.
- Responses tool namespace discovery and sanitization live in the pure
  `util/responses_tools.go` helper. Top-level declarations win over
  `additional_tools`, namespace children retain qualified names, and the
  helper carries no runtime registry or network dependency. The Claude bridge
  resolves a bare tool name only for a unique namespace child with no direct
  declaration (`a2f218938`).
- The embedded capability catalog exposes Antigravity models to Gemini wire
  conversion. `gemini-3.7-flash-high` follows the canonical entry added by
  `router-for-me/models` commit `cbe1e6c59429bc92dd8d6654873670fc0c274cad`;
  that catalog provenance is independent of the CLIProxyAPI snapshot commit above.
- `util/gemini_schema.go` and its test carry four lint-forced equivalent
  rewrites required by ccLoad's zero-warning `golangci-lint` gate:
  `escapeGJSONPathKey` uses `strings.ContainsAny` instead of upstream's
  `strings.IndexAny(...) == -1` (staticcheck S1003), `mergeDescriptionRaw` uses a
  tagged `switch` (QF1002), and the test's two `json.Unmarshal` calls check their
  error (errcheck). Behavior is identical to upstream; each site is annotated
  in place.
  The synchronized cleaner also handles `contains` hints, preserves parent object
  properties while flattening `anyOf`/`oneOf`, prefers typed union branches over
  untyped/null shells, and removes orphan `required` arrays.
- `util/claude_attribution.go` and its test are now part of the snapshot. The
  previous `private-helper-test` exclusion no longer holds: the file is an
  exported pure string transform on Claude system prompts, and its test asserts
  that public contract. Its sole upstream caller stays in the excluded runtime
  executor layer, so the function has no ccLoad call site yet, exactly like
  `CleanJSONSchemaForAntigravityTool`.
- `util/header_helpers.go` and its test are excluded as runtime HTTP helpers.
  The target revision makes the file depend on `github.com/gin-gonic/gin`, which
  confirms it belongs to upstream's HTTP serving layer rather than the pure
  conversion core.
- The synchronized signature-carrier switch and two terminal-event test switches
  use equivalent tagged switches to satisfy ccLoad's staticcheck QF1003 gate.

## Updating from CLIProxyAPI

Run every upstream alignment through the repository skill: `$sync-cliproxy-core`
in Codex or `/sync-cliproxy-core` in Claude Code. Its canonical procedure lives in
`.agents/skills/sync-cliproxy-core/SKILL.md`. The last synchronized commit above
means both that the snapshot matches it and that every upstream runtime commit up
to it has been reviewed for fixes to port into ccLoad.
