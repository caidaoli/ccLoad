# ccLoad

**Self-hosted AI API gateway for Claude Code, Codex, Gemini, and OpenAI-compatible clients.**

**English | [简体中文](README.zh-CN.md)** · [Website](https://ccload.xyz)

[![Release](https://img.shields.io/github/v/release/caidaoli/ccLoad)](https://github.com/caidaoli/ccLoad/releases/latest)
[![Test](https://github.com/caidaoli/ccLoad/actions/workflows/test.yml/badge.svg)](https://github.com/caidaoli/ccLoad/actions/workflows/test.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/caidaoli/ccLoad)](go.mod)
[![License](https://img.shields.io/github/license/caidaoli/ccLoad)](LICENSE)

[![Watch the 47-second ccLoad overview](images/ccload-promo.en.jpg)](https://ccload.xyz/assets/video/ccload-promo.en.mp4?v=20261002)

▶ [Watch the 47-second overview](https://ccload.xyz/assets/video/ccload-promo.en.mp4?v=20261002) · [中文版](https://ccload.xyz/assets/video/ccload-promo.zh-CN.mp4?v=20261002)

## What Is ccLoad

You may have several AI sources: official API keys, third-party relay services, and ChatGPT or Claude subscriptions. Each client has to be configured separately, and when one quota runs out or an upstream fails, a running Claude Code or Codex session stops.

ccLoad is a gateway you run on your own computer or server. It manages all of those sources, and every client only needs the ccLoad address and a ccLoad token:

```text
Claude Code / Codex / Gemini / OpenAI-compatible tools
                │  one address + one ccLoad token
                ▼
             ccLoad   pick an upstream → retry the next one on failure → convert protocols if needed → record usage and cost
                │
   ┌────────────┼──────────────┬──────────────────────────┐
Official API keys  Relay services  Codex / Claude and other subscriptions  …
```

Three terms are used throughout the steps below:

- **Channel**: one upstream source, such as "a relay service's URL plus key" or "a signed-in Codex account". Each channel lists the models it serves.
- **API token**: the key ccLoad gives to your clients. Clients only talk to ccLoad with this token and never see the real upstream keys.
- **Admin console**: open `http://your-host:8080/web/` and sign in with the admin password `CCLOAD_PASS` to add channels, create tokens, and view logs and costs.

## Who It's For

- **Developers with several AI subscriptions**: Combine ChatGPT, Claude and other plans with spare API keys, so Claude Code and Codex keep running when one quota runs out.
- **Teams sharing model access**: Give each teammate a token with model, budget and concurrency limits. Upstream credentials stay in one place and access can be revoked at any time.
- **Operators running many channels**: Manage channels with priorities, health-based ordering, scheduled checks, CSV import and export, and a log entry for every request.

## Quick Start

Five steps get Claude Code or Codex working through ccLoad.

### Step 1: Install and start

Pick one method. Every method **requires the admin password `CCLOAD_PASS`**; without it the service exits immediately. The service listens on port `8080` by default.

**Docker (recommended)**:

```bash
docker run -d --name ccload \
  -p 8080:8080 \
  -e CCLOAD_PASS=your_admin_password \
  -v ccload_data:/app/data \
  ghcr.io/caidaoli/ccload:latest
```

Data lives in the Docker volume `ccload_data`, so removing or upgrading the container keeps it.

**Docker Compose**:

```bash
curl -o docker-compose.yml https://raw.githubusercontent.com/caidaoli/ccLoad/master/docker-compose.yml
curl -o .env https://raw.githubusercontent.com/caidaoli/ccLoad/master/.env.docker.example
# Edit .env and set CCLOAD_PASS to your admin password
docker compose up -d
```

**Homebrew (macOS / Linux)**:

```bash
brew tap caidaoli/ccload https://github.com/caidaoli/ccLoad.git
brew install caidaoli/ccload/ccload

# Create .env in the config directory with one line: CCLOAD_PASS=your_admin_password
mkdir -p "$(brew --prefix)/var/ccload"
cd "$(brew --prefix)/var/ccload"
(umask 077; touch .env)
${EDITOR:-vi} .env

brew services start caidaoli/ccload/ccload
```

**Download the binary**: get the file for your platform from [Releases](https://github.com/caidaoli/ccLoad/releases/latest) (`ccload-linux-amd64`, `ccload-linux-arm64`, `ccload-darwin-arm64`, `ccload-darwin-amd64`, `ccload-windows-amd64.exe`). On Linux:

```bash
chmod +x ccload-linux-amd64
CCLOAD_PASS=your_admin_password ./ccload-linux-amd64
```

Data is stored in `data/ccload.db` under the current directory by default.

Without a server, you can deploy for free on Hugging Face Spaces; see [Deployment](docs/guide/deployment.md#method-4-hugging-face-spaces-deployment).

Check that the service is up:

```bash
curl http://localhost:8080/health
```

> On a server, replace every `localhost` in this guide with the server's IP address or domain.

### Step 2: Sign in to the admin console

Open `http://localhost:8080/web/` and sign in with the `CCLOAD_PASS` from step 1.

### Step 3: Add a channel

Go to **Channels** and click **Add Channel**:

- **API-key upstreams** (official APIs, relay services): the easiest way is **Auto-fill channel configuration**. Paste the address and key your provider gave you (for example `OPENAI_BASE_URL=https://api.example.com` and `OPENAI_API_KEY=sk-...`); ccLoad checks the connection and fetches the model list. When filling the form by hand, enter only the base URL, without `/v1` or an endpoint path. OpenCode Zen / Zen Go have their own entry that prefills the address, so you only add the key.
- **Subscription accounts** (Codex/ChatGPT, Claude, Antigravity, xAI, CodeBuddy, Accio, Qoder, Loomy, Z.ai Coding Plan, Cursor): choose the account type in Channels and follow the prompts to authorize in the browser or import credentials. Accio supports browser authorization or credential JSON; Qoder also accepts a PAT. Select the matching China or international region for both. Loomy uses SMS sign-in and supports daily check-in. For Antigravity accounts with Google’s AICode scope and an eligible license, select the v1alpha endpoint in the [configuration guide](docs/guide/configuration.md).
- **Google Vertex AI**: import a Google Cloud service account key (JSON); ccLoad exchanges it for access tokens and serves Gemini models.

**The model list decides whether a channel is used.** ccLoad picks channels by the model name the client requests: if the client asks for `claude-sonnet-4-6`, some channel must list `claude-sonnet-4-6`. Add models with **Fetch Models** or **Common Models**; when the upstream uses a different name, put the upstream name in **Redirect Target**.

After saving, click **Test** on the channel to confirm it responds.

### Step 4: Create an API token

Go to **API Tokens** (`/web/tokens.html`), create a token and copy it. Every client uses it to reach ccLoad; `/v1/*` and `/v1beta/*` requests without a token return `401`.

### Step 5: Point your clients at ccLoad

Test with curl first. Replace `your-api-token` with the token from step 4 and the model with one configured on your channel:

```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-4-6",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello, Claude!"}]
  }'
```

**Claude Code**:

1. Edit `~/.claude/settings.json` (`%USERPROFILE%\.claude\settings.json` on Windows). Create it if it does not exist; if it already has other settings, merge just these two entries into `env`:

   ```json
   {
     "env": {
       "ANTHROPIC_BASE_URL": "http://localhost:8080",
       "ANTHROPIC_AUTH_TOKEN": "your-api-token"
     }
   }
   ```

   Leave `/v1` off the address; Claude Code appends `/v1/messages` itself. Settings in this file apply to every terminal and IDE extension, so no shell profile changes are needed.

2. Make sure the model names match. Besides the main model, Claude Code uses a Haiku model (such as `claude-haiku-4-5`) for background tasks like title generation, and every one of these names must appear in some channel's model list. If your channels lack them, point them at models your channels do have; the full file becomes:

   ```json
   {
     "env": {
       "ANTHROPIC_BASE_URL": "http://localhost:8080",
       "ANTHROPIC_AUTH_TOKEN": "your-api-token",
       "ANTHROPIC_DEFAULT_OPUS_MODEL": "model-name-from-your-channel",
       "ANTHROPIC_DEFAULT_SONNET_MODEL": "model-name-from-your-channel",
       "ANTHROPIC_DEFAULT_HAIKU_MODEL": "model-name-from-your-channel"
     }
   }
   ```

3. Verify: run `claude -p "hello"`; a reply means it works. In interactive mode, `/status` shows the current base URL.

**Codex CLI**:

1. Log in with your ccLoad token (this replaces any existing ChatGPT login in Codex; the same command works in Windows PowerShell):

   ```bash
   echo your-api-token | codex login --with-api-key
   ```

2. Edit `~/.codex/config.toml` (`%USERPROFILE%\.codex\config.toml` on Windows), If the file does not exist, create it and paste everything below. If it already has content, add the two parts separately: the `model_provider = "ccload"` line at the **very top of the file** (before any `[...]` section, or it will not take effect), and the whole `[model_providers.ccload]` block at the **end of the file**:

   ```toml
   model_provider = "ccload"

   [model_providers.ccload]
   name = "OpenAI"
   base_url = "http://localhost:8080/v1"
   wire_api = "responses"
   requires_openai_auth = true
   supports_websockets = true
   ```

   `base_url` must include `/v1`. `requires_openai_auth = true` makes Codex use the token from the previous step, and `supports_websockets = true` enables Responses WebSocket.

3. Verify: run `codex exec --skip-git-repo-check "hello"`; a reply means it works.

   > **If you use the app-server daemon** (for example `codex agents` or `codex remote-control`): the daemon is a long-running process, so not every change applies right away. After you edit `config.toml`, sessions already open keep the old settings and only new sessions pick up the change; after you run `codex login` again with a new token, the daemon keeps using the old token until it restarts. After changing the config or logging in again, run:
   >
   > ```bash
   > codex app-server daemon restart
   > ```
   >
   > To check whether the daemon is running, run `codex app-server daemon version`; a `failed to connect` error means it is not running and needs no restart.

**Other OpenAI-compatible tools** (Cherry Studio, SDKs, and so on): set the base URL to `http://localhost:8080/v1` and the API key to your ccLoad token.

The client protocol does not have to match the upstream; ccLoad converts between them when they differ. More endpoints and options are in the [Usage Guide](docs/guide/usage.md).

## Troubleshooting

- **The service exits right after starting**: `CCLOAD_PASS` is not set. If the password contains `$`, wrap it in single quotes in `.env`, for example `CCLOAD_PASS='abc$def'`.
- **Requests return `401`**: the client sends no token or a wrong one. Use the ccLoad token from step 4, not an upstream key or the admin password.
- **`404 model: xxx` or `503 no available upstream`**: no channel lists that model name, or every usable channel is cooling down. Check the channel's model list and see each attempt's failure reason on the **Logs** page.
- **Port 8080 is in use**: set the `PORT` environment variable, or change the left side of `-p` for Docker.
- **Other machines cannot connect**: check the firewall and port mapping. For public deployments, put ccLoad behind an HTTPS reverse proxy; see [Security](#security).

## Why ccLoad

A reverse proxy forwards requests. ccLoad is built for coding agents that stream long responses, run for hours, and spend real money, so every design choice is about keeping the session alive and the bill predictable.

- **Subscription accounts, not just API keys**: Sign in Codex (ChatGPT), Claude, Antigravity, xAI, CodeBuddy, Accio, Qoder, Loomy, Z.ai Coding Plan and Cursor accounts, or import Vertex AI service accounts, as channels. Tokens refresh where supported, and quota windows or credit balances follow each provider.
- **Any client on any upstream**: Anthropic Messages, OpenAI Chat, Codex Responses and Gemini clients can all use every channel that serves the model. Requests and streamed responses are converted when the protocols differ, including Codex Responses over WebSocket.
- **Failover your client never sees**: If an upstream fails before the first byte reaches the client, ccLoad retries the next candidate. Errors disguised as HTTP 200 and rate limits inside SSE streams count as failures too.
- **Cooldown at the right scope**: A revoked key, a rate-limited model, or a dead URL cools down on its own with exponential backoff and honors upstream reset times. The rest of the channel keeps serving.
- **Thinking depth chosen per turn**: With dynamic reasoning effort on, ccLoad has a fast decision model read the conversation before each turn and pick how hard the model should think, with no client changes: quick follow-ups stay fast, hard problems get deep thinking.
- **Secrets stay in the gateway**: Optionally replace keys, passwords, personal data and your own terms with placeholders before a request leaves for the upstream, then restore them in the reply so the client still sees the original text.
- **Cost you can check and cap**: Pricing covers cache reads and writes, long-context tiers, OpenAI `service_tier` and image generation. Cap spend per channel per day and per token in total, per day or per month.
- **Light to run**: One Go binary with embedded SQLite and a built-in admin console. Add MySQL or PostgreSQL only when you need them, or run it for free on Hugging Face Spaces.

## Features

### Routing and failover

- **Priority routing**: High-priority channels are selected first; channels at the same priority use smooth weighted round-robin by channel weight (default: the usable key count), with health-based dynamic sorting. Keys inside a channel can be weighted too.
- **Scoped failover**: Errors are classified as key-, model-, channel-, or client-level, and only the failed scope is skipped. Cooldowns use one exponential-backoff policy and honor explicit upstream reset times.
- **Model-aware cooldown**: A failing model cools down alone; other models on the same channel stay available. The channel cools only when every configured model or every enabled key is cooling.
- **Soft-error detection**: HTTP 200 responses that carry an error body, SSE `error` events with explicit rate limits, and quota errors trigger the same failover path as regular upstream failures.
- **Multiple URLs per channel**: Latency-weighted selection with independent per-URL cooldown.
- **Channel limits**: Daily cost, RPM, concurrency, availability time window, and per-key model allowlists take a channel out of routing without cooling it.
- **Per-channel upstream proxy**: http/https/socks5/socks5h, with isolated connection pools.
- **Scheduled checks**: Background probing detects failed channels.

### Protocols and clients

- **Four client protocols on every channel**: Anthropic, OpenAI, Codex (Responses), and Gemini. Each upstream URL declares the wire protocols it accepts, or ccLoad detects and caches them; requests are converted between protocols when client and upstream differ.
- **Responses WebSocket**: Codex clients keep a downstream WebSocket while each candidate uses native Codex WebSocket or HTTP/SSE.
- **Account-based channels**: Codex (ChatGPT) OAuth and personal access tokens, Anthropic (Claude), Antigravity, and xAI OAuth, CodeBuddy, Accio, Qoder, Loomy, Z.ai Coding Plan, Cursor, and Vertex AI service accounts, with token refresh where supported, batch import, quota refresh, and automatic disabling of permanently rejected credentials.
- **ZCode trial plans**: Browser sign-in supports trial-only and paid accounts. Eligible trial quota is preferred by default; ordinary models may fall back to paid service before output starts, while explicit `-Trial` models never do. Coding Plan API keys alone provide paid access. See the [usage guide](docs/guide/usage.md#zai-coding-plan-zcode).
- **Model thinking suffix**: `model(high)` or `model(16384)` maps to the upstream protocol's thinking parameters while routing uses the base model name.
- **Multimodal fallback**: Requests with images or files are moved from non-vision models to configured fallback models before routing.
- **Custom request rules**: Per-channel header and JSON body rewriting, with protected authentication headers.
- **Local token counting**: `/v1/messages/count_tokens` is answered locally without an upstream call.

### Dynamic reasoning effort

Most turns of a coding agent read files, run commands or make small edits and need little thinking; a few involve design decisions or hard debugging and need a lot. A fixed reasoning level either wastes time and money or falls short when it matters. Dynamic reasoning effort lets a decision model judge every turn:

- **Transparent to clients**: Claude Code, Codex and other clients need no changes. The chosen level is written into the thinking parameters of the protocol actually sent upstream (Anthropic `thinking`, OpenAI/Codex `reasoning.effort`, Gemini `thinkingLevel`) and clamped to the levels the model supports; `max` is offered only when the model's catalog lists it.
- **Several decision providers**: System One (Jev, vllm-sr, SubQ), Alibaba Cloud, Gemini Decisions and OpenAI Decisions. Built-in prompts are tuned per provider and matched automatically, and the instructions and five-level criteria can be edited in Settings.
- **Decision channels fail over too**: Configure one decision model on several decision channels, even across providers: the decision channel presets map `decision-auto` to each provider's model, so setting `decision_model` to `decision-auto` fails over between them; they are routed by priority, health and cooldown and retried within the shared decision timeout (2 s by default, 0.1–10 s).
- **Failures never hold up the request**: On a timeout, error or low-confidence answer, the session keeps its previous level, or the request is sent as is. Explicit client levels such as `model(high)`, `(none)` or a numeric budget skip the judge.
- **Observable**: Request logs show each decision's suggested level, confidence, the difference from the client's level, and the cost of the decision call.
- **Opt-in per model**: Pick the covered request models in Settings; changes apply immediately without a restart.

Decision models are recognized by the name prefix of the actual upstream model after channel redirects, which selects the native API and built-in prompt:

| Decision model | Provider | Upstream API |
| --- | --- | --- |
| `jev-*` | Jev (System One) | `/v1/systemone` |
| `vllm-sr/d3*` | vllm-sr (System One) | `/v1/systemone` |
| `subq-snap-1.3*` | SubQ (System One) | `/v1/systemone` |
| `decision-model*` | Alibaba Cloud | `/compatible-mode/v1/systemone` |
| `gemini-decision*` | Google Gemini | `/v1beta/decisions` |
| `gpt-6-luna*` | OpenAI | `/v1/decisions` |

Other names use the System One API with the Jev prompt. Covered request models must have at least two reasoning levels in the model catalog; Settings lists only models that qualify.

Setup: [Usage Guide](docs/guide/usage.md#dynamic-reasoning-effort).

### Cost, access control and privacy

- **API tokens**: Per-token cost limits, model restrictions, channel allowlist/denylist, and concurrency caps. Upstream credentials stay in the gateway.
- **Cost accounting**: OpenAI `service_tier` multipliers, tiered long-context pricing, cache-token discounts, and image-generation tool billing.
- **OAuth quota cost**: Per-credential weekly and monthly standard cost aligned with upstream quota windows.
- **Read-only token login**: After an administrator enables `api_token_login_enabled` (off by default; restart required after saving), an API token can sign in to the web console and see its own usage. Channel information stays hidden unless `api_token_show_channels` is enabled.
- **Privacy masking**: Keys, passwords, personal data and custom word lists or rules are replaced with placeholders before the upstream sees them, and restored in HTTP, SSE and Responses WebSocket replies. Mappings are isolated per caller token and kept in memory only.

### Observability

- **Dashboard**: Active requests, trends, logs, token usage, time to first byte, and cost by channel, model, and token, plus process metrics (CPU, RSS, GC).
- **Request control**: Abort an in-flight request from the logs page; it fails over like an upstream disconnect.
- **Debug logs**: Raw upstream request and response capture with sensitive headers masked.
- **Model testing workbench**: Test by channel, by model, or in a chat, with image upload, reasoning level, built-in search, and image generation.

![ccLoad Dashboard](images/ccload-dashboard.webp)
![ccLoad Logs](images/ccload-logs.webp)

### Deployment

- **Single binary** with embedded SQLite; MySQL or PostgreSQL optional, including a hybrid mode that keeps SQLite on the hot path.
- **Multi-arch Docker images** (`linux/amd64`, `linux/arm64`) on GHCR, and Hugging Face Spaces deployment.
- **Release channels**: Stable or preview updates, verified by SHA-256 before the binary is replaced; containers update by pulling a new tag.
- **CSV import and export** for channel configuration.

## How It Works

![ccLoad program architecture](images/ccload-architecture.jpg)

A request is authenticated with a ccLoad token, matched to candidate channels by model, priority, and limits, and forwarded to an upstream URL and key. If the upstream fails before any output reaches the client, ccLoad cools the failed scope and retries the next candidate. Protocol conversion happens only when the client protocol and the selected upstream protocol differ. Details: [Architecture](docs/guide/architecture.md).

## Documentation

| Topic | Contents |
|-------|----------|
| [Deployment](docs/guide/deployment.md) | Docker, binary, source build, Hugging Face Spaces, databases, image tags, updates, troubleshooting |
| [Usage Guide](docs/guide/usage.md) | API endpoints, Codex CLI and Responses WebSocket, thinking suffix and dynamic reasoning effort, privacy masking, channel management, request rules, CSV import/export, admin console |
| [Configuration](docs/guide/configuration.md) | Environment variables, storage modes, system settings, channel sorting, API tokens, authentication |
| [Architecture](docs/guide/architecture.md) | Protocol routing, dependencies, module layout, database structure |

The website has the same topics as guided pages: [Install](https://ccload.xyz/install.html) · [Configure](https://ccload.xyz/config.html) · [Use](https://ccload.xyz/usage.html) · [Feedback](https://ccload.xyz/feedback.html).

## Security

- Set a strong `CCLOAD_PASS`; the service does not start without one.
- Give clients ccLoad API tokens, never upstream keys. Tokens are managed at `/web/tokens.html`.
- Upstream API keys and account credentials are stored in the database and included in CSV exports. Protect the database and delete exported files after use.
- To keep keys or personal data away from upstreams, turn on **Settings → Privacy redaction**. It handles recognizable text only, can miss or over-match, and does not replace access control.
- The browser stores only a random web-session token that expires after 24 hours.
- Put the service behind an HTTPS reverse proxy, and set `TRUSTED_PROXIES` so forwarded client addresses cannot be spoofed.

## Contributing

Issues and pull requests are welcome: https://github.com/caidaoli/ccLoad/issues

Go commands need the `sonic` build tag. Before sending a change, run the checks that match the touched area:

```bash
go test -tags sonic ./internal/...
make verify-web     # frontend node:test checks
make race           # race detector, sharded across processes
golangci-lint run ./...
bash .agents/skills/sync-cliproxy-core/scripts/verify.sh --tests  # protocol translation changes
```

## License

MIT License. The synchronized translator snapshot under `internal/protocol/cliproxy` retains its upstream [MIT notice](internal/protocol/cliproxy/LICENSE) and [provenance record](internal/protocol/cliproxy/UPSTREAM.md).
