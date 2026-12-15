# aimon — AI subscription & credit monitor

A small, self-hosted Go web app that watches your **AI credit balances** and
**subscription usage** across providers on one live, dark-themed dashboard.

- 🔄 Polls every provider on an interval (default **60s**) and writes each
  snapshot to **SQLite** — so you get history, not just a current number.
- ⚡ **Live UI** over Server-Sent Events: plain numbers — USD credits left or
  % quota left, one row per quota window (`92%/5h, resets 4h32m`) — with
  count-up animations, an aurora backdrop, and a refresh countdown.
- 🔐 Manual **OAuth (PKCE)** connect flow for subscription providers.
- 🐳 Ships as a **~14 MB `scratch` image** — fully static, rootless (uid 65532),
  read-only rootfs, TLS-capable.

---

## Supported providers

| Provider | What it shows | Credential | Status |
|---|---|---|---|
| **DeepSeek** | Prepaid balance (`/user/balance`) | `api_key` | ✅ verified |
| **OpenRouter** | Credit balance + rate-limit (`/credits`, `/key`) | `api_key` | ✅ verified |
| **Serper** | Prepaid credits in USD (`/account`), at `credit_price` | `api_key` | ⚠️ endpoint not in Serper's public docs |
| **ElevenLabs** | Monthly credits left (`/v1/user/subscription`) | `api_key` with `user_read` | ✅ documented |
| **Anthropic API** | Month-to-date spend, or **credits left** (baseline) | `admin_key` (`sk-ant-admin-…`) | ✅ verified |
| **Claude Pro/Max** | Subscription connection (usage best-effort) | OAuth — connect in UI | 🔶 OAuth verified, usage best-effort |
| **OpenAI / Codex** | Subscription quota windows (% left + resets) | OAuth — connect in UI (or `token_file`/`bearer_token`) | 🔶 Internal usage endpoint, best-effort |
| **Grok** | Weekly subscription pool (same meter as Grok Build `/usage`) | OAuth — connect in UI (or `token_file`/`bearer_token`) | ✅ |
| **Antigravity** | Google Antigravity (`agy` CLI): 5-hour and weekly windows per model group (Gemini, Claude/GPT) | `usage_url` of a host relay that runs `agy usage --json` (the token is in the OS keyring) | ✅ |
| **gomodel** | Requests running now per seat (physical model, `provider/model`) and key label, across gateways; `unlabeled: <key>`, `master-key`, `unauthenticated` rows | `gateways:` url + token of a GET-only reader face (`/admin/live/logs`, `/admin/auth-keys`) | ✅ |

> **Anthropic** has no public *prepaid balance* API
> ([open request](https://github.com/anthropics/anthropic-sdk-python/issues/505)),
> so by default aimon reports **month-to-date cost** from the Admin cost report
> (needs an **Admin** key, not a regular API key). To mirror the Console's
> "credits left", set `credit_balance` + `credit_as_of` on the monitor — aimon
> then shows `balance − exact spend since then` (accurate until your next
> top-up, at which point you bump the baseline). Use a **full timestamp** for
> `credit_as_of` (e.g. `2026-06-12T16:00:00+02:00`): the cost report only has
> daily UTC buckets, and a bare date subtracts the whole day's spend — including
> spend from before you read the balance — pushing the value negative. With a
> timestamp, counting starts at the next UTC midnight.
>
> **Claude** uses the same OAuth client as Claude Code; the token exchange and
> refresh are solid, but the subscription *usage* endpoint is not a stable
> public contract — set `usage_url` if your plan exposes one.
> A long-lived `claude setup-token` has only the inference scope, so that
> endpoint answers 403. Set `bearer_token` instead: aimon sends one 1-token
> Messages call and reads the plan windows from the `anthropic-ratelimit-unified-*`
> headers. Give that monitor a slow `poll_interval` (the call spends a token).
>
> **OpenAI** reads the Codex subscription meter through ChatGPT's internal
> `backend-api/wham/usage` endpoint. It shows the returned session, weekly, and
> any additional quota windows, with the tightest window used for history.
> This is Codex subscription usage, not OpenAI API spend or every ChatGPT chat
> model's message cap. OpenAI documents the corresponding fields in the
> [Codex account rate-limit interface](https://learn.chatgpt.com/docs/app-server#6-rate-limits-chatgpt);
> the direct HTTP endpoint is not a stable public API and can change.
> Use **Connect**, a Codex `token_file`, or a ChatGPT OAuth `bearer_token`.
> An OpenAI API key does not provide this meter.
>
> **Grok** usage comes from the same `cli-chat-proxy.grok.com` billing endpoint
> that Grok Build's `/usage` command reads (shared weekly compute pool, shown as
> % used + reset time). Easiest: click **Connect** and authorize via x.ai's
> OAuth (PKCE) — the same public desktop client Grok Build uses; tokens are
> stored and auto-refreshed. Alternatively point `token_file` at
> `~/.grok/auth.json` (kept live by `grok login`), or supply a static
> `bearer_token`. An `XAI_API_KEY` only reports API-key status, not this meter.
>
> **gomodel** has no per-label in-flight counter. Each poll opens the admin live
> log stream with no cursor: gomodel first replays the requests still in flight
> (bodies stripped), then a heartbeat, where aimon hangs up. Key id -> labels
> comes from `/admin/auth-keys` (cached 5 min). Labels from tagging headers are
> not in the replay. Point `url` at a reader face that swaps its own token for
> the master key on GET `/admin/live/logs` and `/admin/auth-keys` only; never give
> aimon the master key. Hidden from `/api/waybar` unless `kind=load`.
> `extra.seats` groups the same requests by the physical model serving them
> (`[{seat, provider, running, labels: [{label, running, unlabeled}]}]`, busiest
> first): the model of the latest attempt that has not failed, else the resolved
> model; a request not routed yet counts under `routing`. Within a seat a key's
> labels are joined (`a+b`), so its rows add up to its `running`. `extra.labels`
> keeps the totals per label (a two-label key counts under both).
>
> **Antigravity** keeps its Google token in the OS keyring, out of reach of the
> container. A relay on the host runs `agy usage --json` and serves
> `{ok, at_utc, error, groups: [{name, buckets: [{id, window, remaining_fraction,
> reset_time}]}]}`; `usage_url` points at it (default
> `http://127.0.0.1:8791/api/v1/agy-usage`). A read older than 20 minutes is an error.

---

## Quick start

### Local

```bash
cp config.example.yaml config.yaml      # edit your monitors
export DEEPSEEK_API_KEY=...              # secrets referenced as ${VAR} in config
make run                                 # builds + runs on http://localhost:8080
```

### Docker Compose (bind-mounts the db folder)

```bash
cp config.example.yaml config.yaml
cp .env.example .env                     # put API keys + your UID/GID here
docker compose up -d --build
# → http://localhost:8080  ·  OpenAI OAuth callback on :1455  ·  sqlite db persists in ./data
```

The compose stack runs the container **rootless as your host UID/GID** so the
bind-mounted `./data` is writable, with a **read-only root filesystem** and a
binary self-`healthcheck` (the scratch image has no shell/curl).

---

## Configuration

`config.yaml` is a flat list of monitors. `${VAR}` / `$VAR` are expanded from the
environment at load time, so secrets never need to be committed.

```yaml
listen: ":8080"
database: "./data/aimon.db"      # AIMON_DATABASE env overrides this (compose uses /data)
poll_interval: 60s               # min 10s
# public_url: "http://localhost:8080"   # only needed for browser-redirect OAuth
# oauth_listen: ":1455"                 # Codex/OpenAI loopback; "off" to disable
# feed_listen: "10.0.0.5:8092"          # read-only feed for a monitoring agent; off by default

monitors:
  - provider: claude
    label: "Claude (Max)"
    oauth: true                            # connect once in the UI

  - provider: xai
    label: "Grok"
    oauth: true                            # or token_file: "~/.grok/auth.json"
    # bearer_token: "${XAI_SESSION_TOKEN}"
    # api_key: "${XAI_API_KEY}"            # fallback: API-key status only

  - provider: openai
    label: "OpenAI (Codex)"
    oauth: true                            # or token_file: "~/.codex/auth.json"
    # bearer_token: "${OPENAI_ACCESS_TOKEN}"
    # account_id: "${OPENAI_ACCOUNT_ID}"    # optional workspace override

  - provider: openrouter
    label: "OpenRouter"
    api_key: "${OPENROUTER_API_KEY}"

  - provider: deepseek
    label: "DeepSeek"
    api_key: "${DEEPSEEK_API_KEY}"

  - provider: anthropic
    label: "Anthropic API"
    admin_key: "${ANTHROPIC_ADMIN_KEY}"   # sk-ant-admin-...
    poll_interval: 30m                   # Admin API is rate-limited
```

Cards render in list order. Per-monitor fields: `provider`, `label`, `enabled`,
`poll_interval`, `api_key`, `admin_key`, `oauth`, `bearer_token`, `token_file`,
`account_id`, `usage_url`, `authorize_url`, `token_url`, `base_url`.

For OpenAI, credentials are selected in this order: `token_file`, `bearer_token`,
then stored in-app OAuth. The account/workspace is read from the credential file
or token claims; `account_id` overrides it. With `base_url`, use a ChatGPT backend
base (normally `https://chatgpt.com/backend-api`); `usage_url` overrides the full URL.

To reuse a Codex login, set `token_file: "~/.codex/auth.json"` (or the `auth.json`
under your custom `CODEX_HOME`). It must contain ChatGPT login tokens; API-key
login and credentials stored only in the OS keyring cannot be read this way.
aimon rereads the file on every poll, without writing it or rotating its tokens.
Keep Codex signed in so it refreshes the file; if authorization fails, sign in
again with Codex. A static `bearer_token` must be replaced when it expires.

For Docker, **Connect** needs no extra mounts. Compose publishes host port
**1455** so the OpenAI/Codex browser redirect can reach the container. To use a
token file instead, mount the host Codex directory read-only, for example
`/home/you/.codex:/codex:ro`, and configure `token_file: "/codex/auth.json"`.
Mounting the directory lets aimon see credentials replaced atomically by Codex.
The container user must have read access to the file.

### Connecting a subscription (OAuth, PKCE)

**OpenAI / Codex** uses a loopback redirect that aimon serves on port **1455**:

1. Click **Connect** on the card and open the authorization page.
2. Sign in with ChatGPT. The browser returns to
   `http://localhost:1455/auth/callback`, aimon stores the tokens, and the
   dashboard updates. You can close the success tab.
3. If port 1455 is blocked or something else is bound there, paste the full
   callback URL from the address bar into the Connect dialog instead.

**Claude** and **Grok** still use the paste-the-code flow:

1. Click **Connect** on the card.
2. Open the authorization page and approve.
   - **Claude** shows a `code#state` string — copy it.
     For a second Claude account (e.g. a Team seat), open the authorization
     page in a private window (or sign claude.ai out first) so you approve
     with that account, not your default login.
   - **x.ai** redirects to a loopback URL (`127.0.0.1:56121/…`) that won't load;
     copy the **full URL from your browser's address bar** instead.
3. Paste it back and **Connect**. Tokens are stored in SQLite and auto-refreshed.

---

## How it works

```
config.yaml ─▶ providers ─▶ poller (every 60s, concurrent)
                                │
                  ┌─────────────┼───────────────┐
                  ▼             ▼                ▼
              SQLite        in-memory        SSE hub ──▶ browser (live)
            (snapshots)   latest cache
```

- `internal/providers` — one fetcher per service → a normalized `model.Status`.
- `internal/poller` — concurrent refresh loop, persists every snapshot, fans
  results out to SSE subscribers, prunes data older than 30 days.
- `internal/store` — pure-Go SQLite (`modernc.org/sqlite`, no cgo).
- `internal/oauth` — OAuth2 authorization-code + PKCE with the paste-the-code
  flow and token refresh.
- `internal/server` + `web/` — embedded dashboard, JSON/SSE API, OAuth routes.

### HTTP endpoints

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/` | dashboard |
| `GET` | `/api/status` | latest status of every monitor (JSON) |
| `GET` | `/api/waybar` | Waybar custom-module JSON (`text`, `tooltip`, `class`, `percentage`) |
| `GET` | `/api/history?provider=&label=&hours=` | sparkline series |
| `GET` | `/api/stream` | Server-Sent Events (live updates) |
| `GET` | `/oauth/start?provider=&label=` | begin an OAuth flow |
| `POST` | `/oauth/complete` | exchange the pasted code |
| `POST` | `/oauth/disconnect` | forget a stored token |
| `GET` | `/healthz` | liveness |
| `GET` | `http://localhost:1455/auth/callback` | OpenAI/Codex OAuth loopback (separate listener) |

**Feed listener (optional).** `feed_listen` (or `AIMON_FEED_LISTEN`) opens a second
address that serves only `GET /api/waybar` and `GET /healthz`: no dashboard, no
history and no OAuth routes, so a monitoring agent on another host can read the
credit states without reaching the dashboard. It has no login of its own: bind it
to an interface only that agent can reach. If the address does not exist yet
(a VPN interface at boot), aimon retries the bind every 15 s. Alerting reads
`/api/waybar?kind=credit`: each entry's `class` is `critical` under `crit_below`
(the dashboard's red row), `warn` under `warn_below`, `error` when the poll
fails, else `ok`; `updated_at` is the last poll.

`/api/waybar` is the latest snapshot already formatted for a [Waybar](https://github.com/Alexays/Waybar) `custom` module (`return-type: json`). Optional query filters (`provider`, `label`, `kind`) take comma-separated, case-insensitive values — e.g. `?kind=subscription` or `?provider=claude,xai,openai`.

```json
{
  "text": "C 92%/80% · X 58% · AI 90%/75%",
  "tooltip": "Claude (Max)  Max\n  92%/5h  resets 2h  below · linear 40% left\n  80%/1w  resets 4d2h  below · linear 58% left\n…",
  "class": "over",
  "alt": "over",
  "percentage": 58,
  "monitors": [{ "provider": "claude", "text": "C 92%/80%", "class": "below", "pace": "below", "percentage": 80 }]
}
```

A subscription's compact token shows the quota left in **both windows**, short then long: `C2 82%/63%` is 82% of the 5h session and 63% of the weekly cap. Anything shorter than a week counts as short; weekly and longer (Grok's monthly cycle) as long. A monitor with only one window shows one value (`X 91%`), and windows of the same group (`1w`, `1w opus`) show the least left and the worst pace among them. The prefix and `/` are white. Each value is colored by its own pace: `below` green, `at` amber, `over` red, with 100% always green and 0% always red. With under 2% left in either window the token shows the time until that window resets instead: `C2 01:40` (hours:minutes) under 24 hours, `C2 78h` from there up (the later reset when both are that low; `percentage` and `windows` keep the numbers). A reading of 100% stays green right after a window resets, when linear expected is ~0 and untouched quota would otherwise score `at`.

Pace compares **used %** to a **linear burn** across each quota window (elapsed / duration). Within ±5 percentage points is `at`; slower than that is `below` (under budget); faster is `over`. A window whose reset time has already passed (a stale snapshot) counts as untouched. Unwindowed meters such as Claude extra credits never drive the bar.

`class` / `alt` is the worst state among the (filtered) monitors: `below`, `at`, `over`, `ok` (credits above their thresholds, or no window), `warn` / `critical` (a credit balance under its `warn_below` / `crit_below`, the same rule as the dashboard credit table; Pango amber / red), `auth` (needs Connect), `error`, or `empty`. `percentage` (top level) is the tightest remaining quota among healthy monitors; each entry in `monitors` carries its own `percentage` (the minimum across its windows) and the `spans` behind it. A subscription entry also has `windows`: the values its bar token shows, `[{"group": "short"|"long"|"balance", "left": 60, "class": "below"|"at"|"over"}]` (short < 1 week ≤ long; `balance` when it has no timed window; 100% left is always `below`, 0% always `over`), plus `window` (the tightest span's length, `5h` / `7d`), `reset_at` (unix s), `linear_left` (% a straight-line burn would leave now) and `delta` (points ahead of that line, worst span of the group; negative = burning faster), so gadgets such as apcmon and claude-agents-dash read them instead of redoing the quota math. Compact tokens use `C` / `X` / `AI` / `OR` / `DS` / `AN`; `text` is Pango-colored (set Waybar `markup` to `pango`). When a provider has several monitors (e.g. a personal Claude Max plus Team seats), the first one in config order keeps the plain token and later ones are numbered — `C`, `C2`, `C3`, `C4`, … — even when the gadget filters down to one label (`?label=Claude%20(Team)`).

### Waybar module

aimon must be reachable from the bar host (typically `http://127.0.0.1:8080`), and `curl` must be on `PATH`. Connect OAuth providers in the dashboard first or the bar will show `C ?` / `AI ?`. Poll no faster than `poll_interval` (default 60s).

In `~/.config/waybar/config` (or `config.jsonc`), add `"custom/aimon"` to a `modules-*` list and:

```jsonc
"custom/aimon": {
    "exec": "curl -fsS --max-time 2 http://127.0.0.1:8080/api/waybar?kind=subscription || echo '{\"text\":\"aimon !\",\"tooltip\":\"aimon unreachable\",\"class\":\"error\",\"alt\":\"error\"}'",
    "return-type": "json",
    "markup": "pango",
    "interval": 60,
    "tooltip": true,
    "on-click": "xdg-open http://127.0.0.1:8080"
}
```

One gadget per provider: `?provider=claude`, `?provider=xai`, `?provider=openai`. In `~/.config/waybar/style.css`:

```css
#custom-aimon.below { color: #7dffb3; }
#custom-aimon.at { color: #ffcc66; }
#custom-aimon.over { color: #ff5555; }
#custom-aimon.warn,
#custom-aimon.auth { color: #ffcc66; }
#custom-aimon.critical,
#custom-aimon.error { color: #ff5555; }
#custom-aimon.empty { color: #888; }
```

Then `killall -SIGUSR2 waybar` (or restart Waybar) so it reloads the config.

---

## Development

```bash
make help     # list targets
make dev      # run with debug logging
make test     # tests across (nproc-1) cores
make image    # build the scratch image locally
make docker   # buildx build + push with SBOM + provenance attestations
```

Secrets (`config.yaml`, `.env`, `./data/*.db`) are gitignored.

## License

MIT
