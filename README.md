# llm-proxy

`llm-proxy` is a self-hosted LLM gateway. Clients speak whichever API they
already know — the Anthropic Messages API, the OpenAI Chat Completions API, or
the OpenAI Responses API — and the proxy routes each request to one of the
configured backends, translating between API shapes when needed.

Access control is two-sided: end users authenticate to the proxy with their own
API keys (each user can hold any number of keys), while ordinary upstream
provider keys are configured once, per backend, server-side. Subscription-backed
Grok, WorkBuddy, Codex, ZCode, and MiniMax Code instead use account sessions signed in from the web dashboard,
not upstream API keys.

> [!IMPORTANT]
> Each backend is a separate service with its own terms of service. Check that
> routing your traffic through `llm-proxy` — including using subscription
> credentials from tools such as Claude Code or Codex — is permitted for your
> account and use case.

## Backends

| Backend   | Upstream                          | Native APIs                              | Notes                                                        |
| --------- | --------------------------------- | ---------------------------------------- | ------------------------------------------------------------ |
| `abliteration` | [abliteration.ai](https://abliteration.ai/docs) | Anthropic Messages, Chat Completions, Responses | All three APIs pass through natively. The live catalog contains `abliterated-model` and the large model variants. |
| `anyrouter` | [AnyRouter](https://docs.anyrouter.dev/api-reference/overview) | Anthropic Messages, Chat Completions, Responses | Native forwarding for all three APIs; live model catalog, including `stealth/fledge-alpha`. |
| `opendesign` | [Open Design Cloud](https://open-design.ai/help/cloud-api/) | Chat Completions, Responses | Native forwarding for both; Anthropic Messages clients are translated to Chat Completions (Open Design's own Messages endpoint is unreliable); live per-account model catalog. |
| `mistral-vibe` (`mistral` also supported) | [Mistral Vibe](https://docs.mistral.ai/vibe/code/cli/api-keys-profiles) | Chat Completions | Mistral API keys, live chat-model catalog; Messages and Responses clients use translation. `mistral-vibe` stamps `metadata.call_source="vibe_code"` so usage meters against the Vibe Code allowance. |
| `paperinstruments` | [Paper Instruments](https://docs.paperinstruments.com/docs/ultramarine) | Anthropic Messages, Chat Completions, Responses | Native forwarding for all three APIs (`https://api.paperinstruments.com/v1`, `pi_live_` keys); live catalog with `ultramarine-1-flash`. See [Paper Instruments](#paper-instruments). |
| `deepseek` | [DeepSeek](https://api-docs.deepseek.com/) | Anthropic Messages, Chat Completions | API key; live catalog (`deepseek-flash`, `deepseek-v4-pro`). Responses clients use the Chat translation path. See [DeepSeek](#deepseek). |
| `apodex`   | [Apodex](https://platform.apodex.ai/docs) | Anthropic Messages, Chat Completions | Responses clients use the Chat translation path because Apodex's `/responses` compatibility is insufficient for Codex history. See [Apodex](#apodex) for the model tiers and their limits. |
| `opencode-zen` (`opencode` also supported) | [OpenCode Zen](https://opencode.ai/docs/zen/) | Model-specific: Anthropic Messages, Chat Completions, or Responses | The proxy selects Zen's documented endpoint per model and translates other client APIs. |
| `opencode-go` | [OpenCode Go](https://opencode.ai/docs/go/) | Model-specific: Anthropic Messages, Chat Completions, or Responses | Model IDs use the `opencode-go/<id>` qualified form; the proxy selects Go's documented endpoint per model. |
| `grok`     | xAI Grok subscription             | Responses API                            | Anthropic and Chat Completions requests are translated server-side, so Claude Code and Codex work unchanged. |
| `workbuddy` | CodeBuddy International account  | Chat Completions                         | Browser sign-in against `www.codebuddy.ai`; Anthropic and Responses requests are translated server-side. |
| `codex`     | OpenAI Codex subscription         | Responses API                            | ChatGPT device-code sign-in; Anthropic and Chat Completions requests are translated server-side. |
| `zcode`     | ZCode Start Plan                 | Anthropic Messages                       | Browser sign-in stores a ZCode session; Chat Completions and Responses requests are translated server-side. |
| `zai`       | [Z.ai GLM Coding Plan](https://docs.z.ai/devpack/overview) | Anthropic Messages, Responses | API-key plan on `api.z.ai/api`; Chat Completions requests are translated server-side. See [Z.ai GLM Coding Plan](#zai-glm-coding-plan). |
| `minimax-code` | [MiniMax Code](https://agent.minimax.io/docs/cli/quick-start) | Anthropic Messages | Device-code sign-in stores a MiniMax account session; other request shapes are translated server-side. |
| `minimax-token-plan` | [MiniMax Token Plan / M Plan](https://platform.minimax.io/docs/m-plan/intro) | Anthropic Messages, Chat Completions, Responses | API-key plan on `api.minimax.io`; every client API is served natively. See [MiniMax Token Plan](#minimax-token-plan). |
| `mimo-token-plan` | [Xiaomi MiMo Token Plan](https://mimo.mi.com/docs/en-US/tokenplan/Token%20Plan/subscription) | Chat Completions, Responses | Uses only MiMo's OpenAI-compatible regional endpoint; Anthropic Messages requests are translated through Chat Completions. |
| `nous`      | [Nous Portal](https://portal.nousresearch.com/) | Chat Completions (OpenAI-compatible) | Anthropic requests are translated server-side. Models use `vendor/model` slugs (e.g. `nousresearch/hermes-4-70b`). |
| `cloudflare` | [Cloudflare inference](https://developers.cloudflare.com/workers-ai/configuration/open-ai-compatibility/) | Chat Completions, Responses native; Messages translated via Chat | Account-scoped endpoint; static `stealth/union-alpha` catalog. Native wire provider-specific fields pass through unchanged. |
| `openrouter` | [OpenRouter](https://openrouter.ai/docs) | Chat Completions (OpenAI-compatible) | Anthropic and Responses requests are translated server-side. Models use `vendor/model` slugs. |
| `venice`    | [Venice AI](https://venice.ai/)   | Chat Completions (OpenAI-compatible)     | Anthropic and Responses requests are translated server-side. |

When an inbound request targets an API shape the routed backend does not speak
natively, the proxy translates the request and — streaming included — the
response.

### abliteration.ai

[abliteration.ai](https://abliteration.ai/docs) provides native OpenAI Chat
Completions, OpenAI Responses, and Anthropic Messages endpoints at
`https://api.abliteration.ai/v1`. Configure it with an API key from the
abliteration.ai console:

```yaml
backends:
  - type: abliteration
    api_key_env: ABLITERATION_API_KEY
```

The proxy fetches the live `GET /v1/models` catalog. The available model IDs
include `abliterated-model`, `abliterated-model-large-v2`, and
`abliterated-model-large`; use a qualified route such as
`abliteration/abliterated-model` to pin this backend.

### DeepSeek

[DeepSeek](https://api-docs.deepseek.com/) serves Chat Completions at
`https://api.deepseek.com` and Anthropic Messages under `/anthropic`; both pass
through natively and Responses clients (Codex) are translated to Chat:

```yaml
backends:
  - type: deepseek
    api_key_env: DEEPSEEK_API_KEY
```

`base_url` is the API root (no `/v1`); the proxy appends `/chat/completions`,
`/anthropic/v1/messages`, and `/models`. DeepSeek thinks by default and, when a
request carries tools, rejects history whose assistant turns lack their
`reasoning_content`. Translated Codex history satisfies this because streamed
reasoning items carry their text as a summary, which Codex replays and the
proxy returns as `reasoning_content` (see
[Instruction and native-history fidelity](#instruction-and-native-history-fidelity)).

The dashboard shows the account balance from DeepSeek's `GET /user/balance`
(total, topped-up, and granted amounts per currency, flagged when it can no
longer pay for calls); `GET /api/deepseek/usage` serves it as JSON, cached for
a minute.

### Paper Instruments

[Paper Instruments](https://docs.paperinstruments.com/docs/ultramarine) serves
the Ultramarine models over native Chat Completions, Responses, and Anthropic
Messages APIs. Create a key in the Paper Instruments console (it needs funds
on the Billing page):

```yaml
backends:
  - type: paperinstruments
    api_key_env: PAPERINSTRUMENTS_API_KEY
```

The catalog comes from `GET /v1/models` (currently `ultramarine-1-flash`), so
`paperinstruments/ultramarine-1-flash` pins this backend. `max_completion_tokens`
covers reasoning and visible output together, so a `finish_reason` of `length`
usually means the budget was spent thinking.

### Apodex

[Apodex](https://platform.apodex.ai/docs) exposes all three APIs the proxy
speaks. The proxy uses native `/v1/messages` and `/v1/chat/completions`, but
routes Responses clients through Chat translation. Apodex's `/v1/responses`
implementation rejects valid Codex prompt-role history and returns opaque
reasoning state that Codex cannot reliably replay. Configure it like any other
backend:

```yaml
backends:
  - type: apodex
    api_key_env: APODEX_API_KEY
```

The catalog comes from Apodex's `GET /v1/models`, so `apodex/<id>` works for
any model the account can reach. Two families are on offer:

| Family | Models | Notes |
| ------ | ------ | ----- |
| Core   | `apodex-1.1`, `apodex-1.1-mini` | Single-pass inference, 262k context, text-only. Reasoning is on by default and spends the `max_tokens` budget. |
| Deep research | `apodex-1-1-deep-research`, `apodex-1-1-deep-solve`, `apodex-1-1-deep-discover` | Agentic: tools run server-side on Apodex and the results come back inside the response. |

Two Apodex behaviours are worth knowing before pointing a client at it:

- **Tools.** `apodex-1.1` accepts Chat Completions function tools, which lets
  Codex use client-side tools through the proxy's Responses translation. The
  deep-research models instead run provider-side tools and take `mcp_servers`;
  they are not substitutes for an interactive coding-agent tool loop.
- **Streaming default.** Apodex defaults `stream` to `true` on the deep-research
  models, the opposite of OpenAI. The backend pins the field to whatever the
  inbound request asked for, so a body that omits `stream` still gets one JSON
  object back rather than an unexpected SSE stream.

Non-streaming requests cap `max_tokens` at 32768 and time out around 600
seconds upstream; stream anything longer.

### WorkBuddy

This backend targets **CodeBuddy International** at `www.codebuddy.ai`, not
the China deployment at `copilot.tencent.com` / `codebuddy.cn`.

Enable the backend without an API key:

```yaml
backends:
  - type: workbuddy
```

Start the proxy, open `http://127.0.0.1:8090/login/workbuddy`, and choose
**Sign in with WorkBuddy**. Complete WorkBuddy's Google or GitHub browser
authorization. The proxy stores and refreshes its own account session, so the
WorkBuddy desktop application is not required. Override `workbuddy_auth_file`
at the top level to change where that session is stored. Use qualified model
names such as `workbuddy/hy3` or `workbuddy/glm-5.3`. The catalog is fetched
from CodeBuddy International's authenticated `/v3/config` endpoint and cached
for five minutes; the last successful response is retained during a temporary
catalog outage. Every model the endpoint serves is billed at the credit rate
`/v3/config` reports; only `x0.00` models such as `hy3` are free. The free
Hy4 offered in the WorkBuddy web app (`hy4-free`) is only routed for hosted
cloud-agent sessions and is not reachable through this backend; `hy4` and
`hy4-preview` consume credits.

WorkBuddy exposes a streaming-only Chat Completions service internally. The
proxy aggregates it for non-streaming clients and uses the existing translation
matrix for Claude Code (`/v1/messages`) and Codex (`/v1/responses`). This is an
undocumented private endpoint and may change with a WorkBuddy update. Confirm
that this use is permitted by WorkBuddy's terms for your account.

### MiniMax Code

The `minimax-code` backend uses the MiniMax Code account gateway found in the
published [`@minimax-ai/code` 0.5.5](https://www.npmjs.com/package/@minimax-ai/code/v/0.5.5)
client. Enable it with:

```yaml
backends:
  - type: minimax-code
```

Open `http://127.0.0.1:8090/login/minimax-code` or use the dashboard sign-in
button. Approve the one-time code in your MiniMax account. The proxy stores and
refreshes its OAuth session at `~/.config/llm-proxy/minimax-code-auth.json`
(override with `minimax_code_auth_file`). The global gateway defaults to
`https://agent.minimax.io/mavis/api/v1/llm/v1`; `base_url` can override it.
The backend forwards Anthropic Messages to `/messages`, and translates Chat
Completions and Responses requests through Messages. Its model list comes from
MiniMax's official snapshot at `<gateway origin>/mavis/api/v1/models` (the same
endpoint MiniMax Code refreshes before opening its picker), so newly released
models such as `MiniMax-M3.1-Flash-Preview` appear without a proxy upgrade. Pin
a model with an ID such as `minimax-code/MiniMax-M3.1-Flash-Preview`. If the
snapshot cannot be fetched, the catalog falls back to `MiniMax-M3`,
`MiniMax-M2.7-highspeed`, and `MiniMax-M2.7`.

The dashboard shows MiniMax credit balances, Token Plan remaining quota and reset
times, and the seven-day check-in schedule. Open **Overview → Subscription usage**
or inspect MiniMax on **Providers** to check in and claim the available daily
reward. The server also automatically checks in at startup and checks eligibility
every hour while the MiniMax backend is enabled and signed in. Dashboard reads
never claim rewards. Set `minimax_code_auto_checkin: false` (or
`LLM_PROXY_MINIMAX_CODE_AUTO_CHECKIN=false`) to disable the background schedule.
Reward amounts, promotional bonuses, eligibility, expiry, and
quota resets come from MiniMax. Displayed reward totals already include bonuses.
Unknown balances or unavailable quota are shown separately from zero.

`GET /api/minimax-code/usage` returns account and check-in status independently,
so one can remain visible when the other service is unavailable. Each half is
cached for one minute after a successful read; a dashboard check-in or a new
sign-in clears the cache, while a background check-in shows up within that
minute. When both fail
because the stored session is dead (refresh rejected), it answers `409` asking
for a new sign-in instead of a gateway `502`.
`POST /api/minimax-code/checkin` checks eligibility and submits one claim without
automatically retrying it. Both endpoints use the configured proxy authentication
and stored MiniMax session. Account services use MiniMax's global account and
platform hosts; `base_url` only overrides the inference gateway.

Automatic claims use an account-specific UTC daily attempt marker in
`<minimax_code_auth_file>.checkin/`, created before submitting the claim. Keep this
directory on the same shared persistent volume as the session so replicas and
restarts cannot repeat an automatic claim after an uncertain response. Failures
before submission can be checked again on the next hourly run; an uncertain
submission waits until the next UTC day. The manual button remains available.

These account integrations follow the MIT-licensed
[MiniMax Code source](https://github.com/MiniMax-AI/minimax-code/tree/0f6ad5229ff1f144c72dd15a4b2d520feb26cd3d),
with its license retained in `internal/backend/minimaxcode/MINIMAX-LICENSE`.
`MiniMax-M3.1-Flash-Preview` is served by the MiniMax Code gateway and, per
MiniMax's docs, is limited to Token Plan and MiniMax Code accounts. An account
without a Token Plan can see the model in the catalog and still have requests
refused by MiniMax.

### MiniMax Token Plan

The `minimax-token-plan` backend uses a MiniMax plan API key (`sk-cp-…`, from
[Plan Details](https://platform.minimax.io/console/plan)). MiniMax renamed
Token Plan to [M Plan](https://platform.minimax.io/docs/m-plan/intro); keys
from either work. This is separate from the `minimax-code` account session,
and pay-as-you-go API keys do not draw from plan quota.

```yaml
backends:
  - type: minimax-token-plan
    api_key_env: MINIMAX_API_KEY
    # base_url: https://api.minimaxi.com   # mainland China accounts
```

All three client APIs are native: Anthropic Messages go to
`/anthropic/v1/messages` (MiniMax recommends it for prompt caching), Chat
Completions to `/v1/chat/completions`, and Responses to `/v1/responses`. The
catalog comes from `GET /v1/models`, falling back to `MiniMax-M4` and
`MiniMax-M3.1-Flash` when it cannot be read; use
`minimax-token-plan/<model>` to pin the backend. `base_url` overrides the
`https://api.minimax.io` origin.

The dashboard shows the plan's 5-hour and weekly quota (plus video quota when
the plan includes it) using the same key. `GET /api/minimax-token-plan/usage`
serves it as JSON, cached for a minute, from MiniMax's documented
`GET /v1/token_plan/remains`.

### Codex subscription

Enable Codex without an upstream API key:

```yaml
backends:
  - type: codex
```

Start the proxy, open `http://127.0.0.1:8090/login/codex`, and choose
**Sign in with ChatGPT**. OpenAI displays a one-time device code; approve it
with the ChatGPT account and workspace whose Codex subscription you want to
use. Device-code login must be enabled in the account's ChatGPT security
settings or by its workspace administrator.

The session is stored at `~/.config/llm-proxy/codex-auth.json` with mode
`0600` and refreshed automatically. Override `codex_auth_file` at the top
level to change the path. The live authenticated catalog is cached for five
minutes, and models are available as `codex/<model>`. The backend calls
ChatGPT's Codex Responses service, so Chat Completions and Anthropic Messages
clients use the proxy's normal translation paths. That service rejects
plain-string `input` and typed system messages, so the backend wraps string
input as a user message and sends system prompts as `developer` messages.

**Output-limit caveat:** the Codex subscription service rejects
`max_output_tokens`, so this backend removes it before sending upstream. A
client-provided output limit is advisory here; it is not a provider-side
billing or usage cap. Callers that require a hard upstream bound can send the
`X-LLM-Proxy-Require-Output-Bound` header: the Codex backend rejects such
requests with HTTP 400 before contacting the provider. Header presence triggers
this rejection regardless of its value. This check does not certify any other
backend, and cancelling a stream or truncating a response does not bound provider
billing. Existing requests without the header keep their prior behavior.

### Z.ai GLM Coding Plan

The `zai` backend uses a [Z.ai GLM Coding Plan](https://docs.z.ai/devpack/overview)
API key (not the ZCode account session used by `zcode`):

```yaml
backends:
  - type: zai
    api_key_env: ZAI_API_KEY
```

Anthropic Messages requests go to `/api/anthropic/v1/messages` and Responses
requests to `/api/v1/responses`. Chat Completions clients are translated: the
plan's `/api/coding/paas/v4/chat/completions` endpoint silently serves a
different model for older IDs (`glm-4.7` and `glm-4.5-air` answer as
`glm-5.3-flash`), so the proxy does not use it. The catalog comes from the
plan's `GET /api/coding/paas/v4/models`; use `zai/<model>` to pin the backend.
`base_url` overrides the `https://api.z.ai/api` root.

The dashboard shows the plan's quota (5-hour and weekly prompt windows, the
monthly MCP tool-call allowance, reset times) using the same API key; `GET
/api/zai/usage` serves it as JSON, cached for a minute. It reads Z.ai's
undocumented `GET /api/monitor/usage/quota/limit` (the endpoint behind the
z.ai usage page), so it may change without notice; unknown limit types are
skipped.

### ZCode Start Plan

The `zcode` backend uses the ZCode Start Plan account session. It does not
use a Z.ai API key or require a JWT in the configuration. Enable it with:

```yaml
backends:
  - type: zcode

routes:
  glm-5.3-flash:
    backend: zcode
    model: glm-5.3-flash
```

```bash
./llm-proxy serve
```

Open `http://127.0.0.1:8090/login/zcode` (or use the **Sign in with ZCode**
link on the dashboard), complete the browser authorization, and leave the
page open until it confirms success. The resulting ZCode session is stored at
`~/.config/llm-proxy/zcode-auth.json` with mode `0600`; override
`zcode_auth_file` at the top level to change the path. Revisit the same page
when the session expires.

Model requests follow the current open-source ZCode client: the saved ZCode JWT
is sent as a bearer token and normally no browser CAPTCHA is required. If the
gateway sporadically challenges a model request, a configured automatic solver
can mint a fresh one-use proof and the proxy retries the request with a bounded
fresh-proof retry. The proxy emits
the current client version, platform, locale, timezone, and attribution headers
while keeping credentials and client identity fields under proxy control;
inbound clients cannot override them. Request-body attribution is replaced the
same way: `metadata.user_id` (where API clients such as Claude Code embed
their own account and session identifiers) is rewritten to the ZCode device
identity, so client identifiers never reach the plan gateway.
The browser verification UI remains available only for the optional legacy plan
claim endpoint; it is not part of model authentication.
`GET /api/zcode/offers` lists available offers, merging the billing preview with
the marketing feed where the official app finds campaign offers. `POST /api/zcode/claim`
accepts a JSON body with `plan_id` and sends one upstream claim attempt.
Cached browser proofs are consumed before that attempt, including attempts
that fail: a second claim requires a fresh verification. The shared Valkey
store prevents concurrent replicas from submitting the same cached proof.
The claim response reports `ok: true` only for a successful HTTP response
with an explicit zero result code. Code 3012 is reported as
`failure_kind: "risk_blocked"` with HTTP 409; it is not a CAPTCHA failure
and the claim is not retried automatically. Confirm the resulting entitlement
with `GET /api/zcode/usage` before treating an offer as activated.
Successful or already-claimed responses invalidate the handling replica's
usage and quota caches. Other replicas can retain their previous billing
snapshot for up to one minute.
Client-supplied session correlation values are one-way derived into opaque
proxy UUIDs before they are used in the ZCode headers or metadata, preserving
affinity without forwarding the client's identifier. The inbound client system
prompt is also replaced with the ZCode client's own, and its environment, model
and date notes are added as a system message after the first user turn, so Claude
Code's harness fingerprint is not included in the upstream request. The actual tool definitions and conversation
messages remain intact; unavailable ZCode-only names are prompt context rather
than callable tools.

ZCode's risk control can also block the whole session with code 3012
("request has been blocked due to unusual activity"). That block targets the
account rather than the proof — re-verifying does not lift it — so the proxy
relays the first rejection verbatim and then pauses `zcode` requests instead
of hammering the gateway and burning browser proofs. The pause starts at
15 minutes and doubles with each consecutive 3012 (up to 6 hours, reset by
the next successful request). This is the proxy's local model-request backoff
policy, not a documented upstream cooldown or a guarantee that the block
will clear after that time; manual plan claims do not use this backoff. During the pause
requests fail fast with an explanatory error and fall back to other backends
when `fallbacks` are configured.

The backend forwards requests to
`https://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages`. Chat
Completions and Responses requests are translated to Anthropic Messages
before forwarding because ZCode's legacy `/chat/completions` plan route is no
longer accepted. The current Start Plan catalog entries are `glm-5.4`, `glm-5.3-flash`,
`glm-5.2`, and `glm-5-turbo`. Use a qualified model such as
`zcode/glm-5.2`, or add an explicit route for a shorter client-facing name.

The proxy exposes read-only account quota data after sign-in:
`GET /api/zcode/usage` reports current plan entitlements, while
`GET /api/zcode/quota` (also available as `/api/zcode/balance`) reports the
live balance buckets, including total, used, remaining, reserved, and expiry
counters. Results are cached for one minute to avoid repeatedly polling the
provider billing service; credentials and raw upstream responses are never
returned.

ZCode daily free-token auto-claim is enabled by default when the `zcode`
backend is enabled. It checks at startup and hourly using a fresh billing
preview, then the existing authenticated claim flow and a fresh CAPTCHA proof.
Set `zcode_auto_claim: false` or `LLM_PROXY_ZCODE_AUTO_CLAIM=false` to opt out.
Signed-out accounts and checks before 11:00 UTC do not send claim requests.
Without a CAPTCHA solver, saving a browser verification at `/login/zcode`
triggers a check right away and repeats it while the proof is fresh.

Two kinds of offer are eligible: the daily offer below, and otherwise the
highest-priority campaign with a claim button in the marketing feed. Campaigns
carry no structured grant, so none is checked.

The [announced daily offer](https://x.com/zcode_ai/status/2114762939421139426)
grants 300M GLM-5.3-Flash tokens, with claims opening at 11:00 UTC and usage
from 15:00 to 01:00 UTC. Automatic matching deliberately fails closed: the
preview must explicitly name a **free** offer, report the GLM-5.3-Flash
identity (entitlement ID or model display name) and exactly 300M units with a
daily period on the **same entitlement**. Model-name spaces, hyphens, and
underscores are normalized; unit spellings `token`, `tokens`, and the client
fixture's `units` are accepted only for that exact model/amount/daily grant.
Usage timestamps are not required: the official client's normalized preview
does not expose them. The 11:00 UTC claim start is independent of usage hours.
Missing or ambiguous eligibility metadata, other offers, or an unrecognized
JWT account subject are skipped; use the dashboard's manual claim for those.

Compatibility is not yet confirmed against a populated daily-offer preview.
The existing reference account returned an empty offer list during verification.
The gateway may also answer with a success code and no `data`; the proxy treats
that as no listed offers.
The extracted ZCode client's `getManualClaimPlanPreviews` confirms per-entitlement
`entitlement_id`, `show_name`, `grant_units`, `unit_type`, and `period` fields,
but does not establish this promotion's actual field values or expose preview
usage timestamps in its normalized result. The supported unit/daily spellings,
English free label, and nonempty string JWT `sub` remain conservative matching
requirements, not verified properties of the live promotion. Other subject
representations are skipped rather than using a raw token or device identity.
An authentic populated preview and session-subject schema are still needed
before automatic claim compatibility can be relied on. No live claim was
submitted to establish this.
Plan IDs are discovered, not hardcoded. The proxy does not purchase plans,
bypass CAPTCHA, retry risk-control failures, or guarantee offer eligibility
or remaining quota.

An owner-only sidecar directory (`<zcode_auth_file>.autoclaim`) records one
automatic submission per account and UTC day immediately before the POST.
Markers survive restart and uncertain responses; a rejected or uncertain POST
is not automatically retried that day. Preview/authentication/CAPTCHA preparation
failures do not consume that day's attempt. Replicas must share the credentials
and marker directory for cross-replica duplicate suppression. Account usage
endpoints retain their existing one-minute cache after automatic claims.

This uses an undocumented provider gateway discovered from the ZCode client
and may change with a ZCode release. Confirm that routing your own entitlement
through a proxy is allowed by the service terms.

### Cloudflare

Configure the account-scoped OpenAI-compatible endpoint with a Cloudflare API
token. `base_url` is required because the endpoint includes your account ID;
use an absolute HTTP(S) URL without embedded credentials, query or fragment:

```yaml
backends:
  - type: cloudflare
    base_url: https://api.cloudflare.com/client/v4/accounts/<ACCOUNT_ID>/ai/v1
    api_key_env: CLOUDFLARE_API_TOKEN
    default_model: stealth/union-alpha
```

Chat Completions and Responses use Cloudflare's native
`<base_url>/chat/completions` and `<base_url>/responses` endpoints. Their
request JSON (apart from the model rewrite) and response/SSE bodies, including
provider-specific fields, pass through unchanged.

Anthropic Messages clients use the proxy's existing Chat Completions translation:
requests, tool definitions, tool calls/results, responses, and SSE events are
converted between the two formats. The current `stealth/union-alpha` route emits
Chat wire data even on Cloudflare's `/messages` endpoint, so the backend does not
use that endpoint. Anthropic-specific and provider-specific fields are subject to
the translation layer's supported mappings, not arbitrary passthrough. Select
`cloudflare/stealth/union-alpha` in clients. The catalog is a static list containing
`stealth/union-alpha`, not a live discovery endpoint or a guarantee of account access. To use another model
your account can reach, configure an explicit route with a non-qualified alias
and the upstream model ID, or send a qualified ID directly. Catalogs are
discovery hints, not an allowlist.

### AnyRouter

[AnyRouter](https://docs.anyrouter.dev/api-reference/overview) provides Chat
Completions, Anthropic Messages, and OpenAI Responses at
`https://anyrouter.dev/api/v1`. Configure an **LLM API key** (`sk-ar-v1-...`)
from the [AnyRouter dashboard](https://dash.anyrouter.dev/keys); management
keys (`ak_...`) cannot be used for inference:

```yaml
backends:
  - type: anyrouter
    api_key_env: ANYROUTER_API_KEY

# Optional shorter model name for clients:
routes:
  fledge-alpha:
    backend: anyrouter
    model: stealth/fledge-alpha
```

Select `anyrouter/stealth/fledge-alpha` in clients, or use the `fledge-alpha`
alias above. The backend fetches the live authenticated `GET /models` catalog;
model availability depends on the key and account's routes. `base_url` can
replace the default API root, including its `/api/v1` suffix.

All three request formats use their matching AnyRouter endpoints, including
Messages for non-Anthropic models. Request JSON (apart from the proxy's model
rewrite), response bodies, and SSE events pass through unchanged, preserving
provider routing, reasoning, tools, and AnyRouter metadata. The proxy supplies
upstream credentials and forwards Anthropic version/beta headers for Messages.

### Open Design

[Open Design Cloud](https://open-design.ai/help/cloud-api/) (AMR) provides Chat
Completions, Anthropic Messages, and OpenAI Responses at
`https://amr-link.open-design.ai/v1`. Create an API key on the web console's
**API keys** page (Go, Plus, Pro, or Max plan; Free is not supported). API
calls share the plan's credits and usage windows with the desktop app:

```yaml
backends:
  - type: opendesign
    api_key_env: OPENDESIGN_API_KEY

# Optional shorter model name for clients:
routes:
  flash:
    backend: opendesign
    model: deepseek-v4.1-flash
```

Select `opendesign/<model>` in clients, or use a route alias. The backend
fetches the live authenticated `GET /models` catalog, so the listed models are
those your plan allows. `base_url` can replace the default API root.

Chat Completions and Responses requests use their matching Open Design
endpoints: request JSON (apart from the proxy's model rewrite and the output-cap
clamp described under model metadata), response bodies, and SSE events pass
through unchanged. Anthropic Messages requests are
translated to Chat Completions rather than sent to Open Design's own
`/messages`, whose origin fails any request carrying a `tool_reference` block
(Claude Code sends one after every tool search) with a Cloudflare HTML 502 and
whose streams end without `message_delta`/`message_stop` when `max_tokens`
runs out. Each model's `metadata.context_limit` and
`output_budget` feed the Codex catalog as its context window and output
ceiling (`context_budget` only bounds the prompt and is not used), and the
output budget also caps each request's output-token limit. The proxy
sends the key as a bearer token. Upstream
`402` responses mean the plan allowance or wallet is exhausted. When a reply
spends its whole budget on reasoning, Open Design returns `"choices": []`;
translated clients receive it as an empty reply stopped by the token limit.

Two Open Design reply quirks are repaired. Non-streaming Chat replies that both
talk and call a tool arrive split across two choices (text in `choices[0]`,
tool calls in `choices[1]`); unless the request asked for `n > 1`, the backend
folds them into one choice, so clients reading `choices[0]` see the tool calls.
GLM answers carry a `reasoning.encrypted` entry in `reasoning_details`; it is
opaque provider state, dropped on translated routes instead of failing the
reply. Some models (GLM, `deepseek-v4.1-flash-eco`) also reject histories over
1000 messages and every model rejects prompts past its window; both rejections
reach Claude Code with a parseable compaction hint (see [Fallbacks](#fallbacks)).

**Plan usage (5-hour / weekly windows).** Open Design exposes Coding Plan
windows only through its account API (`amr-api.open-design.ai`), which takes
the account **control key** — the desktop app's sign-in credential in
`~/.amr/config.json` → `profiles.prod.controlKey` — not an `sk-amr` API key.
The control key can manage the account, so it is optional and read only for
usage; inference never uses it:

```yaml
backends:
  - type: opendesign
    api_key_env: OPENDESIGN_API_KEY
    usage_key_env: OPENDESIGN_CONTROL_KEY
    # workspace_id: ws_...   # optional; defaults to the account's default workspace
```

The dashboard then shows an Open Design card (Overview → Subscription usage,
and on the Providers page) with each window's remaining share, dollars used
of the limit when the account states a credits-per-USD rate, the reset time,
and the wallet balance. `GET /api/opendesign/usage` serves the same data,
cached for one minute. Overuse stays visible as "over limit" rather than
being clamped. With several workspaces and no default, set `workspace_id`.

Claude Code (`ANTHROPIC_BASE_URL`, translated to Chat Completions) and Codex
(`wire_api = "responses"`, native) both work against `opendesign/<model>`.

### Mistral Vibe / Mistral

[Mistral Vibe Code](https://docs.mistral.ai/vibe/code/cli/api-keys-profiles)
uses the [Mistral API](https://docs.mistral.ai/api) at
`https://api.mistral.ai/v1`. Create a key from
[Code › Vibe CLI](https://chat.mistral.ai/code/extensions), then export it as
`MISTRAL_API_KEY` in the proxy process's environment:

```yaml
backends:
  - type: mistral-vibe
    api_key_env: MISTRAL_API_KEY

# Optional shorter model name:
routes:
  vibe:
    backend: mistral-vibe
    model: mistral-medium-3-5
```

Select `mistral-vibe/mistral-medium-3-5` in a client, or use `vibe` with the
route above. `type: mistral` uses the same API and accepts `mistral/<model-id>`
qualified IDs instead. `base_url` overrides the API root, including `/v1`.
The authenticated `GET /models` catalog includes model aliases and excludes
archived models and those explicitly marked as unable to serve chat, such as
embedding-only models. Availability depends on the configured key.

Chat Completions requests use `/chat/completions`; Anthropic Messages and
OpenAI Responses requests use the proxy's existing translation paths,
including streaming and function tools. The backend adapts
`max_completion_tokens` to `max_tokens`, `seed` to `random_seed`, developer
messages to system messages, and incompatible tool-call IDs to matching,
deterministic nine-character alphanumeric IDs. It omits OpenAI's
`stream_options`, since Mistral's chat schema has no such field. Mistral
text/thinking content chunks are decoded for translated clients; native chat
responses and SSE events retain their original content and metadata.

This integration uses an explicitly configured API key. Vibe's browser login
and automatic loading of `~/.vibe/.env` are not proxy login methods. Mistral's
included usage and pay-as-you-go settings still apply; a proxy configuration
does not change the account's billing settings.

`type: mistral-vibe` marks every chat completion it proxies as Vibe Code
usage, mirroring the calls the Vibe CLI itself makes: the request body's
`metadata.call_source` is set to `"vibe_code"` (a client-provided `call_source`
is preserved), a `User-Agent: mistral-client-python/Mistral-Vibe/...` header is
sent, and an inbound `X-Affinity` session header is forwarded upstream. Mistral
therefore meters these calls against the account's included Vibe Code
allowance. `type: mistral` sends no Vibe attribution and meters against the
general API/Studio allowance instead.

### OpenRouter

[OpenRouter](https://openrouter.ai/docs) serves an OpenAI-compatible Chat
Completions API at `https://openrouter.ai/api/v1` and publishes its catalog at
`/models`. Configure it with the key from your OpenRouter account:

```yaml
backends:
  - type: openrouter
    api_key_env: OPENROUTER_API_KEY
```

The catalog includes every model visible to the key, so use a qualified route
such as `openrouter/vendor/model` when a bare ID would be ambiguous across
backends.

### Xiaomi MiMo Token Plan

[Xiaomi MiMo Token Plan](https://mimo.mi.com/docs/en-US/tokenplan/Token%20Plan/subscription)
provides OpenAI-compatible Chat Completions and Responses APIs for coding tools.
Configure the `tp-...` key from the Token Plan page and use the regional base
URL assigned there:

```yaml
backends:
  - type: mimo-token-plan
    base_url: https://token-plan-sgp.xiaomimimo.com/v1
    api_key_env: MIMO_TOKEN_PLAN_API_KEY
```

The Singapore endpoint above is the default. Replace it with the China
(`https://token-plan-cn.xiaomimimo.com/v1`) or Europe
(`https://token-plan-ams.xiaomimimo.com/v1`) endpoint shown for your plan.
The backend publishes `mimo-v2.5-pro` and `mimo-v2.5`; use qualified IDs such
as `mimo-token-plan/mimo-v2.5-pro` to pin routing.

This backend never calls MiMo's Anthropic compatibility API. OpenAI Responses
clients pass through to `/responses`, Chat Completions clients pass through to
`/chat/completions`, and Anthropic Messages clients use llm-proxy's
Chat Completions translation path. All requests authenticate upstream with the
Token Plan `api-key` header.

### OpenCode Zen

[OpenCode Zen](https://opencode.ai/docs/zen/) provides a paid API as well as
free model offerings. For API access through llm-proxy, configure a Zen key
with available credit and select a paid model your account can use:

```yaml
backends:
  - type: opencode-zen
    api_key_env: OPENCODE_API_KEY
```

Export `OPENCODE_API_KEY` in the proxy server's environment and restart the
server after changing it. For example, select `opencode-zen/kimi-k3` in your client
to route explicitly to Zen's Chat Completions API. The client authenticates
to llm-proxy with its `llx_` key; the proxy supplies the separate Zen key
upstream. Requests to paid models incur provider charges. Existing
`type: opencode` configurations and `opencode/<model-id>` routes keep working;
use the prefix matching your configured backend type.

Zen uses different native APIs per model:

- GPT, Grok, and Muse Spark models use `/responses`.
- Claude and `qwen3.8-flash`, `qwen3.7-max`, `qwen3.7-plus`,
  `qwen3.6-plus`, and `qwen3.5-plus` use `/messages`.
- Other models use `/chat/completions`, including Kimi, GLM, MiniMax,
  DeepSeek, and `qwen3.8-max`.

All three client APIs work through the proxy's translation matrix, including
streaming. Native paid requests preserve provider fields; Responses history
is normalized for strict upstreams using the same compatibility handling as
OpenCode Go. The live `/models` catalog excludes Gemini and Jev because their
Google and System One protocols are not supported by llm-proxy.

**Free tier (no Zen key):** when `api_key` / `api_key_env` is omitted, the
proxy uses OpenCode's free relay. To satisfy Zen's free-tier gates without
requiring the OpenCode CLI, llm-proxy:

- sends `Authorization: Bearer public` plus the OpenCode identity headers
  (`User-Agent: opencode/…`, `x-opencode-client`, `x-opencode-project`);
- mints `x-opencode-session` / `x-opencode-request` values in OpenCode's
  native descending ID shape (`ses_`/`msg_` + 26 chars: 12 hex timestamp +
  14 base62) — Zen's free-tier gate returns 403 for any other format;
- forces `"stream": true` on the upstream body (a hard non-stream gate);
- appends OpenCode's `<env>` block to the system prompt unless one is already
  present: the top-level `system` field for Messages requests (string or text
  blocks; created when absent), the first system message for Chat Completions;
- renames caller tools whose lowercase name is an OpenCode tool (`Read` →
  `read`, including a forced `tool_choice`) and maps tool calls back to the
  caller's names (Chat `tool_calls` and Messages `tool_use` blocks, buffered
  or streamed);
- injects any missing OpenCode tool definitions (`edit`, `execute`, `glob`,
  `grep`, `question`, `read`, `shell`, `skill`, `subagent`, `webfetch`,
  `websearch`, `write`; OpenAI or Anthropic shape, matching the wire) so the
  tool-signature check passes; if the caller sent no tools, `tool_choice` is
  set to `none` so the model does not call the injected copies;
- aggregates the upstream SSE stream back into a JSON completion when the
  client asked for a non-streaming response.

Free models such as `opencode-zen/mimo-v2.6-flash-free` can therefore be used
through the proxy from any client (including `claude` or plain HTTP) without
seeing **403: OpenCode's free tier can only be used from within OpenCode**.
If Zen still returns that 403 (for example after a gate change), the proxy
relays the provider's status and message rather than masking it.

The anonymous adapter above applies to Chat Completions and Messages models.
Responses models are forwarded with the caller's stream mode and require
whatever access Zen permits for the supplied key or public token.

The public `/models` catalog is discovery information, not proof that your
account or client can call every listed model. OpenCode Go subscribers should
use the separate `opencode-go` backend below.

An HTTP 429 with `error.type: FreeUsageLimitError` means Zen's daily free
quota for the proxy's public IP has been exhausted. This can affect
`opencode/fledge-alpha-free` even when other free models remain available;
traffic sharing the same egress IP also shares the applicable quota. Zen
resets this quota at midnight UTC. The proxy preserves `Retry-After` on
upstream errors across all three client APIs and remembers this specific
quota rejection per model until the reset, returning the same error with
the remaining wait instead of repeatedly calling Zen. The cooldown is
process-local; each replica discovers the limit independently and restarts
clear the remembered state. Unknown 429 errors are relayed immediately.
Qualified model IDs remain pinned to the selected provider and model.

### OpenCode Go

[OpenCode Go](https://opencode.ai/docs/go/) is a low-cost subscription with
model-specific endpoints. Configure it with the API key from OpenCode Zen:

```yaml
backends:
  - type: opencode-go
    api_key_env: OPENCODE_API_KEY
```

The proxy fetches Go's live model catalog from
`https://opencode.ai/zen/go/v1/models`. Go models use the qualified
`opencode-go/<model-id>` form. The proxy sends each model to its documented
native endpoint and translates client requests when the client API differs.
OpenCode Go requests identify the proxy with a specific user agent and always
include `x-opencode-session`. A client-supplied OpenCode or `Session-Id` value
is preserved for affinity; when neither is present, the proxy creates an
opaque value for the request and its retries. Supply a stable
`x-opencode-session` value across turns to retain prompt-cache affinity.

## Install

Requires Go (see `go.mod` for the minimum version).

```bash
go build -o llm-proxy .
```

A container image is published to `ghcr.io/denysvitali/llm-proxy` on every
push to `main` and for `v*` tags.

## Quickstart

1. Create `~/.config/llm-proxy/config.yaml`:

   ```yaml
   server:
     listen: 127.0.0.1:8090

   auth:
     file: ~/.config/llm-proxy/keys.json

   backends:
     - type: venice
       api_key_env: VENICE_API_KEY

   routes:
     claude-sonnet-4-6:
       backend: venice
       model: qwen3-235b

   default_route:
     backend: venice
   ```

2. Export the upstream key and start the server:

   ```bash
   export VENICE_API_KEY="sk-..."
   ./llm-proxy serve
   ```

   If the configuration includes the `grok` backend, open
   `http://127.0.0.1:8090/login` and choose **Sign in with xAI**. Approve the
   device authorization with the xAI account that owns the coding subscription;
   the session is stored in `~/.config/grok-proxy/auth.json` and refreshed by
   the proxy. Grok account sign-in is available from this web page only.
   For a `codex` backend, open `http://127.0.0.1:8090/login/codex` and complete
   the ChatGPT device-code flow instead.
   For a `zcode` backend, open `http://127.0.0.1:8090/login/zcode` and complete
   the browser authorization instead.

3. Create a user and mint an API key. The plaintext key starts with `llx_`,
   grants access to everything the proxy can reach, and is shown exactly once:

   ```bash
   ./llm-proxy keys create-user alice
   ./llm-proxy keys create alice --name laptop
   # llx_9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c
   ```

   `llm-proxy keys list alice` shows existing keys (never their secrets);
   `llm-proxy keys set-state alice <key-id> --disable` revokes one.

   The proxy watches the key-store file and reloads it within a few seconds,
   so keys minted or revoked while `serve` is running take effect without a
   restart.

### Claude Code

Point Claude Code at the proxy with the user key from the previous step:

```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:8090 \
ANTHROPIC_AUTH_TOKEN=llx_9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c \
claude
```

Requests hit `/v1/messages`; models are routed as described under
[Model routing](#model-routing). To pin one backend regardless of routes,
prefix the model with the backend name, e.g.
`claude --model grok/grok-4-0709` or `claude --model venice/qwen3-235b` —
the proxy translates Anthropic Messages to that backend's wire format
automatically (see [API translation](#api-translation)).

### Codex

Add a provider to `~/.codex/config.toml` that talks the Responses API against
the proxy:

```toml
model_provider = "llm-proxy"

[model_providers.llm-proxy]
name = "llm-proxy"
base_url = "http://127.0.0.1:8090/v1"
wire_api = "responses"
env_key = "LLM_PROXY_API_KEY"
requires_openai_auth = false
```

Then run Codex with `LLM_PROXY_API_KEY` set to a `llx_...` key and pick any
served model — e.g. `codex -m "venice/qwen3-235b-a32b-fp8"`. Chat-only and
Anthropic-only backends work too: the proxy translates the Responses API onto
whatever the backend speaks (see [API translation](#api-translation)).

## API translation

Every endpoint accepts every backend: the proxy carries a full translation
matrix between the three supported client APIs and the three upstream wire
formats, so a single proxy hostname serves any client against any backend.

| Client speaks ↓ / Backend speaks → | Anthropic Messages | Chat Completions | Responses |
| --- | --- | --- | --- |
| **Anthropic Messages** (`/v1/messages`) | passthrough | translated | translated |
| **Chat Completions** (`/v1/chat/completions`) | translated | passthrough | translated |
| **Responses** (`/v1/responses`) | translated | translated | passthrough |

Translation covers requests, non-streaming responses, and streaming (SSE)
events in both directions — including tool definitions, tool calls/results,
thinking/reasoning content, images, token usage (with cache-hit details), and
stop/finish reasons. When a backend supports several wire formats, the most
natural one for the inbound API is used (native first, then OpenAI shapes
before Anthropic).

### Validation and tool-input boundaries

Native forwarding preserves request bytes except documented model/selector
rewrites. The proxy requires one unambiguous top-level `model` key and an
optional boolean `stream`; duplicate or differently cased routing keys are
rejected. Messages and Chat require a non-empty array of message objects;
this does not prohibit an individual empty text string. Native Responses
input/continuation validation remains upstream-owned.

Standard numeric controls are checked for the inbound API: token limits must
be positive integers, `top_k` a non-negative integer (Messages only), `top_p`
between 0 and 1, and temperature between 0 and 1 for Messages or 0 and 2 for
OpenAI. Explicit zero sampling values are preserved. OpenAI null controls mean
provider defaults; Messages null controls are rejected. Other provider-specific
fields on native routes remain untouched.

Translated function tools require object-valued JSON schemas and complete
object-valued arguments. Supplied schemas retain their constraints and numeric
lexemes; absent schemas receive an empty-object schema. Argument fragments and
strings are not numerically rewritten. Translated histories require non-empty,
unique call IDs and at most one result per preceding matching call; native
history validation remains upstream-owned. Buffered response calls with missing
IDs receive unique IDs; duplicate call IDs are rejected.

For buffered Chat ↔ Responses conversion, generation stopped by a token limit
retains the exact incomplete argument string and incomplete terminal state.
Buffered Messages `tool_use.input` cannot represent a truncated JSON string:
conversion fails explicitly rather than inventing `{}` or silently discarding
the call. A complete object on an incomplete generation is retained together
with `max_tokens`. These boundaries do not imply support for every provider
extension or custom-tool grammar.

### Instruction and native-history fidelity

Chat ↔ Responses translation preserves system/developer roles and their position
in the input history instead of hoisting them into a merged prompt. Typeless
Responses input messages with an explicit role are accepted. Empty text,
whitespace, and ordered supported text/image parts are retained on those paths.

Responses `instructions` preserves presence: missing or null adds no instruction;
an explicit empty string remains an empty leading Chat system message or an
explicit empty Messages system string. When followed by leading system input,
that empty instruction remains the first ordered block rather than disappearing
or acquiring an invented separator.

When translating Chat or Responses **to Messages**, leading system and developer
messages map to Anthropic's top-level system area (Messages has a single
instruction tier; Codex sends its permissions and environment as developer
messages). Multiple leading prompt messages retain separate, ordered text
blocks; no separators are invented. Prompt messages after conversation input
keep their position as `role: "system"` messages inside `messages`, the shape
Claude Code itself sends. System content must be a string or
a non-empty array of supported text parts with a string `text` field; unsupported
part fields are rejected rather than discarded. Native routes do not impose
these cross-wire instruction restrictions.

Replayed Responses reasoning items become `reasoning_content` on the next
assistant Chat message (reasoning text wins over its summary; encrypted content
is dropped), and an assistant message with the calls that directly follow it
forms one Chat turn, as thinking models such as DeepSeek require in tool loops.
Translated Responses streams therefore emit a finished reasoning item's text as
both `reasoning_text` content and a `summary_text` summary, because Codex
replays only the summary. Messages routes do not carry this unsigned reasoning,
and Mistral strips `reasoning_content`, which its API rejects.

Shared native Responses normalization preserves instruction order,
`additional_tools`, and missing/null tool outputs. Its only history rewrite is
removing an explicitly null `content` field from reasoning items for upstream
compatibility; opaque reasoning data is retained. Requests needing no such
rewrite retain their original bytes at this normalization step. Provider-specific
transformations, such as model selection, still apply separately.

### Messages content boundaries

Chat/Responses → Messages translation retains empty text, whitespace, and ordered
text/image parts, including arrays in tool results. A missing/null Chat assistant
content field is accepted only when tool calls supply the message content. Empty
message-content arrays are rejected rather than dropping a turn; empty tool-result
arrays remain explicit. Outbound text, image, tool-call, and tool-result blocks
contain only fields belonging to their type.

These paths reject unknown roles, unsupported content parts or part fields,
missing/null text fields, assistant images, and explicit image `detail` values
other than `auto`. File references and audio are not converted to prose or silently
removed. Strings and supported text/image arrays are accepted as tool outputs;
other output shapes fail explicitly instead of being stringified.

### Messages → OpenAI boundaries

Messages → Chat/Responses preserves string whitespace, empty text, and ordered
text/image parts. System content becomes a leading system message, not a joined
string. Tool-result text arrays remain arrays; missing result content means an
empty string, while explicit null is rejected. Responses also accepts image
results; Chat's text-only tool results do not. `is_error: true` is mapped to an
explicit `[Tool execution failed]\n` text prefix (or initial text part), since
OpenAI has no equivalent flag. This is a visible, non-reversible error annotation,
not a claim of native tool-error support.

Plain-text `document` blocks become text (title and context as a header) and
base64 PDF documents become OpenAI file parts (`file` on Chat, deferred after
the tool messages like images when inside a tool result; `input_file` on
Responses). URL, file-ID, and content-block document sources, enabled
citations, populated citations, unknown block fields, and assistant images
require a native route. Annotations Claude Code sends on every turn degrade
instead: `cache_control` hints and empty `citations` are stripped, replayed
thinking/redacted-thinking blocks are dropped (their signed state is useless to
an OpenAI backend), Anthropic server tools such as `web_search_*` are skipped,
and mid-conversation `role: "system"` messages become system messages on the
target wire. Claude Code's deferred-tool flow is translated too: the `caller`
annotation on `tool_use` is dropped, tool-search `tool_reference` results become
a short "Tool X is now available." text (deferred tools are always declared on
the OpenAI side), and `tool_addition`/`tool_removal` blocks in system messages
are folded into the request's tool list, which OpenAI declares once up front.
Replayed MCP connector calls (`mcp_tool_use`/`mcp_tool_result`) become text
on every route, native Anthropic passthrough included: no backend runs the
connector and Anthropic-compatible providers such as MiniMax reject the types.
An empty assistant text block — what a reasoning-only answer becomes on the
way back to Claude Code — is not replayed to Chat, whose upstreams reject
empty assistant content. While a Chat upstream streams reasoning that
Messages clients do not receive, the translated stream sends a `ping` event
every 10 seconds so client idle watchdogs do not abort long thinking.
Chat cannot preserve text
following a tool call inside one assistant message and rejects that ordering;
Responses retains it as ordered input items. Images require a URL source or
base64 data with an explicit media type.

Tool choices map `auto`/`any`/`none`/named `tool`, with explicit
`disable_parallel_tool_use` inverted into `parallel_tool_calls`. Chat retains
stop sequences; Responses rejects nonempty stop sequences. `top_k` and
unsupported tool or request fields are rejected rather than dropped. The
controls Claude Code sends on every turn degrade gracefully instead:
`output_config.effort` maps to the OpenAI reasoning effort (`max` becomes
`high`), while `thinking`, `metadata`, `context_management`, and `safeguards`
are accepted and dropped. `safeguards` (sent in auto permission mode) feeds
Anthropic's server-side tool-use classifier, which no OpenAI backend runs;
Claude Code itself resends the turn without it after three rejections, so
rejecting it only added failed round trips. `output_config.format` (structured output, which Claude Code uses to name sessions) maps a `json_schema` format to a strict OpenAI `json_schema` response format (`response_format` on Chat, `text.format` on Responses); other format types require a native Messages route.
Thinking budgets are never guessed as reasoning effort. These boundaries do not
modify native Messages requests.

### OpenAI tool-result boundaries

Chat ↔ Responses retains tool-result strings verbatim and preserves text arrays,
including empty arrays and empty text parts, without adding separators. Responses
image/file tool outputs cannot fit Chat's text-only tool-message schema and are
rejected. Missing/null outputs and unsupported part fields are rejected rather
than replaced with an empty result. Adjacent Responses calls share one Chat
assistant tool-call message; a message, result, or other input item ends the group.

### Translated tool identity and native-only history

Responses function tools, including namespace children, receive deterministic
flat names for Chat/Messages. Unique valid names remain unchanged; collisions,
invalid characters, and names exceeding 64 bytes receive collision-free aliases.
Declarations, historical calls, forced choices, buffered replies, and streaming
replies share the same identity map. Replies restore only exact wire names; a
bare child name never causes the proxy to guess a namespace. Duplicate identities
are rejected. Historical namespace calls require their declaration; undeclared
top-level history is accepted only when it does not impersonate an assigned alias.

Custom tools (including free-form string payloads and grammar-constrained tools),
server-executed tools, namespace descriptions/unknown definition fields, Responses
`additional_tools` history, and reasoning history require native Responses routes.
Translated routes reject them before dispatch rather than converting strings to
JSON arguments, dropping definitions/history, or fabricating portable reasoning
signatures. A reversible custom-tool adapter is not currently provided. Native
routes retain these fields and leave validation to the upstream.

### Translated token usage

OpenAI input totals include cache reads and cache creation; Messages `input_tokens`
counts only uncached input. Translation adds or subtracts the separate cache
categories exactly once in both buffered and streamed replies. Messages stream
usage deltas are cumulative: omitted counters retain their previous value and
explicit zero counters replace it.

OpenAI `cached_tokens` and `reasoning_tokens` details are retained. Two proxy
response extensions carry categories without standard equivalents:
`cache_creation_tokens` inside OpenAI input/prompt token details, and
`output_tokens_details.reasoning_tokens` in Messages usage. These extensions are
accounting metadata, not provider capability claims or reasoning budgets. Native
responses are not rewritten. Generated Responses usage always includes separate
input/output detail objects (including zero counters). Negative or overflowing
counts, cache categories exceeding the inclusive input count, and reasoning counts
exceeding output are rejected as invalid upstream usage rather than clamped or
converted into negative client counters.

### Buffered terminal and refusal handling

Translated buffered replies retain token-limit, context-limit, and refusal
outcomes rather than treating every terminal state as a successful turn. Responses
`incomplete` requires a recognized reason (`max_output_tokens`,
`model_context_window_exceeded`, or `content_filter`); missing/unknown reasons,
failed/cancelled/nonterminal statuses, and upstream error envelopes fail conversion.
An omitted Responses status remains accepted for compatible upstreams.

Chat replies must contain exactly one choice. Legacy `function_call` and unknown
finish reasons, and Messages `pause_turn`/unknown stop reasons, require native
routes rather than being guessed as normal completion. Messages context limits
map to Chat `length`; Responses retains the specific context-limit reason as a
proxy extension. Chat `content_filter` maps to Messages `refusal` or Responses
`incomplete` with `content_filter`.

Refusal strings (including empty strings) retain the `refusal` field on OpenAI
replies and map to text plus `stop_reason: refusal` on Messages. For completed
Responses containing both refusal and tool items, refusal determines the Messages
stop reason regardless of item order; neither item is discarded. Text/reasoning
concatenation does not insert separators. Generated Responses text parts include
`text` even when empty and `annotations: []`; refusal parts contain `refusal`
rather than an unrelated `text` field. These buffered guarantees do not yet qualify
all streaming terminal/lifecycle behavior.

Generated buffered Responses envelopes follow the required fields of
[openai-python v1.109.1's Response type](https://github.com/openai/openai-python/blob/v1.109.1/src/openai/types/responses/response.py)
(`response.py` blob `a1133a41f5f661b2bb743a9d11dff1114134bf58`). They include
`object: response`, a timestamp, output/usage, and nullable error/incomplete
fields. Request-aware conversions echo supplied instructions, metadata, sampling,
token limits, tool settings, and supported identity/cache/storage settings,
including explicit zero/false. Absent nullable settings become null; default tool
settings are `parallel_tool_calls: true`, `tool_choice: auto`, and `tools: []`.
These are envelope defaults, not a claim about provider tool execution. Requested
`service_tier` is not reported as a delivered tier. A nonempty upstream model label
wins; otherwise the configured response model is used. Upstream IDs/timestamps
are retained when available; missing response IDs are unique, and output item IDs
are independent of tool call IDs. Message/tool item status reflects incomplete
generation. This pinned contract does not qualify all SDK versions or output types.

Buffered translation rejects server/custom-tool outputs, audio/images, unknown
content types/fields, nonempty citations/annotations/logprobs, and nonterminal
output items rather than silently deleting them. Encrypted reasoning (returned
by the ChatGPT Codex endpoint on every reasoning item) is opaque provider state
and is dropped, as is the Codex `phase` label on message items.
Required text/refusal/argument values must be strings, including empty strings
where the destination supports them. Empty annotation/citation arrays are accepted.
Namespaced upstream Responses calls require native routing because Chat/Messages
cannot carry their namespace identity. Plain Messages thinking is display text on
OpenAI output, not portable signed state; provider signatures are not replayed.
A Messages stream's `signature_delta` is dropped for translated clients
(buffered and streaming alike) rather than failing the turn: providers such as
MiniMax Code sign every thinking block, and rejecting it would cut an ordinary
answer short. Unsigned OpenAI reasoning is suppressed on translated Messages
output, whether
or not thinking was requested; no synthetic thinking block or signature is
emitted, buffered or streaming.
Native responses retain their bytes and provider-specific output.

### Translated OpenAI request controls

Chat ↔ Responses preserves explicit `store`, `parallel_tool_calls`, tool `strict`
(including `false`), and shared metadata/identity/service/cache fields. An absent
`store` remains absent; the upstream API owns its default. Structured output maps
between `response_format` and `text.format` (text, JSON object, or named JSON
schema). Schema constraints and numeric lexemes are retained. Reasoning maps only
an explicit effort string between `reasoning_effort` and `reasoning.effort`; this
is not a guarantee that a selected model supports a particular effort value.
Reasoning summaries and budgets cannot be mapped by these routes.

For Chat/Responses → Messages, `parallel_tool_calls` maps to the inverse
`tool_choice.disable_parallel_tool_use`, including explicit `false`. A `none`
choice already disables tools and receives no parallel flag. Chat `stop` maps to
`stop_sequences`; it is rejected on Chat → Responses. Temperatures above 1,
`store: true`, and structured output are rejected on these Messages translations
rather than silently lost. Hints Codex sends on every turn are dropped instead:
metadata, `user`, `safety_identifier`, `service_tier`, `prompt_cache_key`,
`prompt_cache_retention`, `store: false`, and `reasoning` (Messages has no
portable effort control). Replayed `reasoning` input items are dropped on Chat
and Messages translations.

Translated OpenAI requests accept only `n=1` and supported named-function or
`auto`/`none`/`required` tool choices. Unresolved continuation (`previous_response_id`,
`conversation`), prompt references/context management, legacy function controls,
audio/modalities, prediction, logit bias/logprobs, seed/penalties, and Responses
background/truncation/include/max-tool-call controls are explicitly rejected when
nonnull. Unknown nonnull top-level controls also reject. Chat message names,
refusal/reasoning history fields, unsupported nested tool fields, and Responses
item references, IDs/status fields or cross-variant fields require a native route;
they are not silently discarded. These restrictions apply to translation, not
native forwarding: native requests retain their upstream-specific controls and
validation remains upstream-owned.

### Generic OpenAI SDKs

Any OpenAI-compatible client works against `/v1`:

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:8090/v1",
    api_key="llx_9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822c",
)

resp = client.chat.completions.create(
    model="qwen3-235b",
    messages=[{"role": "user", "content": "Hello"}],
)
print(resp.choices[0].message.content)
```

The Responses API is available the same way via `client.responses.create(...)`.
Anthropic SDK clients can set `base_url="http://127.0.0.1:8090"` and use the
key as `api_key`.

## Model routing

Every inbound request carries a model name, which resolves in this order:

0. **Qualified IDs** — `<backend>/<model>` addresses one backend directly and
   beats every other rule. The prefix must name a registered, enabled backend;
   the remainder (split at the *first* slash) is sent upstream verbatim, so
   nested upstream names work: `nous/nousresearch/hermes-4-70b` routes to the
   `nous` backend with model `nousresearch/hermes-4-70b`. This lets a client
   be configured once with the proxy hostname and select per-request which
   backend serves it. The model is forwarded even when the pinned backend's
   live catalog does not list it: catalogs are discovery hints, not an
   allowlist, so providers may accept models before publishing them. The
   backend's own fallback chain is skipped for a pinned ID, so a failure does
   not silently reroute the request to another provider. A catalog that
   cannot be fetched, or answers an empty list, does not affect forwarding.
1. **Explicit routes** — an exact match in `routes`.
2. **Backend catalogs** — the enabled backends' live model lists, consulted in
   configuration order; first catalog containing the model wins. Catalogs are
   cached for about a minute; after that the cached list keeps being served
   instantly while one background refresh revalidates it (up to ten minutes
   old, after which lookups wait for a fresh fetch). Concurrent requests share
   one refresh per backend; canceling a waiting request does not cancel
   another request's refresh. Dated snapshot suffixes (`-YYYYMMDD`) match their undated entries.
3. **Default route** — `default_route.backend`, with the model rewritten by
   `default_route.model` when set.

Unroutable models answer `404`; a qualified ID naming a disabled backend
answers `404` too rather than falling through to another backend.

`GET /v1/models` lists every enabled backend's catalog in the qualified
`<backend>/<id>` form, so clients can copy an ID straight into their
configuration.
`?backend=<name>` restricts the answer to one backend's catalog.

Codex clients receive a Codex catalog envelope. Unknown context/output limits
are `null`; reasoning efforts, verbosity, parallel calls and reasoning summaries
are not advertised without operator-verified metadata. Configure hints per
backend with exact, case-sensitive upstream IDs (no family or dated-suffix
matching):

```yaml
backends:
  - type: opencode
    model_metadata:
      - model: vendor/exact-model
        context_window: 64000
        max_output_tokens: 8192
        reasoning_efforts: [low, high]
        default_reasoning_effort: high
        supports_parallel_tools: true
        supports_verbosity: false
        supports_reasoning_summary: false
        input_modalities: [text, image]
```

These example limits are illustrative, not provider defaults. Omit unknown
limits; supplied limits must be positive, and output cannot exceed context.
The default effort, when supplied, must be one of the listed efforts. Apart
from `max_output_tokens` (see below), hints do not change requests, create
catalog entries, or enable unsupported translation:
verbosity and reasoning-summary controls require native Responses; effort
controls can also map to Chat, but never to a guessed Messages thinking budget.
Freeform patch tools are not advertised. The 10,000-byte Codex tool-output
truncation policy is a client policy, **not** a model context or compaction limit.
Codex may apply its own defaults when limits are unknown. The ordinary OpenAI
catalog envelope is unchanged.

Backends whose live catalog declares limits (currently `opendesign`) fill in
`context_window`, `max_output_tokens`, and image input for Codex
automatically. Operator `model_metadata` still wins field by field, and an
output limit larger than the window is dropped as an impossible claim.

A known `max_output_tokens` also bounds requests: a larger `max_tokens`,
`max_completion_tokens`, or `max_output_tokens` is lowered to it before
sending, on every wire (native bodies keep every other byte). The cap is only
an upper bound, while gateways reject a larger one — Open Design answers an
opaque `400 [code=upstream_error] The request could not be completed.`, e.g.
for `glm-5.3-flash` above 131072 — and Claude Code sizes it from its own guess
about an unknown model. Catalog budgets can be conservative (Open Design
declares 32000 for `glm-5.3-flash`); raise one with an operator entry. An
Anthropic request whose thinking budget would no longer fit is left unchanged.
Claude Code cannot consume this: its gateway model discovery reads only IDs
and display names, and it assumes a 1M window for model IDs it does not
recognize, so set `CLAUDE_CODE_MAX_CONTEXT_TOKENS` for gateway models whose
window is smaller (e.g. `262000` for `opendesign/kimi-k2.7-code`).

### Fallbacks

The proxy buffers up to 16 MiB for a non-streaming inference response.
Larger replies trigger fallback or HTTP 502 if no backend remains.
Streaming replies bypass this buffer. Native status and Codex turn headers
come from the attempt that actually delivers the response.

A route (or backend) can name fallback backends that take over when the
primary fails **before anything has reached the client** — transport errors,
a spent retry budget, or a server-side 5xx. A transient upstream failure
(500/502/503/504, or a transport error) is retried in place first, so a
provider's short-lived internal fault — for example Open Design's
`failed to evaluate membership entitlement` — never reaches the client as a
500; only an outcome that stays broken for the whole budget moves the request
to the next backend. 4xx and 501 are relayed instead: they are the
upstream's answer for this request, not an outage. The status and
`Retry-After` are kept; the body passes through verbatim on a native wire and
is re-enveloped in the client's error shape (keeping the provider's code and
message) when the backend speaks another API. Context-overflow rejections
that Claude Code cannot parse get one appended hint in its own vocabulary
(`prompt is too long: N tokens > M tokens`), so its compaction drops enough
history in one pass instead of exhausting its retry budget on 20%-per-attempt
drops: item caps (Open Design rejects beyond 1000 input items) get the
overshoot fraction of the request's estimated tokens, OpenAI's numbered
"maximum context length" errors get the provider's counts, and a count-free
`context_length_exceeded` gets an eighth of the estimate. Every relayed rejection is
logged at warning level with a content-free `request_fingerprint` (sizes,
counts, generation controls, and the role/part sequence of the conversation
tail) to debug opaque provider 400s, and shown in the dashboard's request inspector. Once streaming content has
flowed, a break is surfaced in-band instead of retried; replaying on another
backend would duplicate output. Responses failures with `code: "cyber_policy"`
are definitive rejections, not transient gateway failures: they return HTTP
400 without retries or fallback, preserving the provider's message. If
streaming output has already started, the rejection is surfaced in-band
instead of changing the HTTP status.

```yaml
backends:
  - type: opencode
    api_key_env: OPENCODE_API_KEY
    retry_attempts: 4          # give up on this backend sooner...
    retry_max_backoff: 10s
    fallbacks:                  # ...and let grok serve the request
      - backend: grok
        model: grok-4.5
```

Fallback entries carry an optional model rewrite (`model`); without one the
primary's upstream model name is kept. The route entry's `fallbacks` run
first, then the primary backend's own, capped at four backends per request
including the primary. Qualified IDs like `opencode/model` bypass routes
entirely and stay pinned to the named backend; its configured fallback chain is
not used.

Each hand-off increments `llm_proxy_fallbacks_total{from_backend,to_backend}`;
retry metrics carry `backend` and `model` labels, so exhaustion per backend
is directly observable (see the alerting rules shipped in the deployment
repository).

## Configuration

Configuration loads in this order: environment variables (`LLM_PROXY_`
prefix, dots become underscores), the config file (`LLM_PROXY_CONFIG`, or
`~/.config/llm-proxy/config.yaml` when present), then defaults. Command-line
flags are applied afterwards. Documented scalar environment settings work even
when their fields are absent from YAML. Empty environment values fall back to
YAML/defaults; use an explicit empty YAML value to disable optional settings.
Explicit `stats.retention_days: 0` (or environment value `0`) keeps history
indefinitely. Startup warns when client authentication is disabled on a
non-loopback listener; intentional loopback-only operation remains supported.

| Field                        | Environment variable                 | Default                  | Description                                                                 |
| ---------------------------- | ------------------------------------ | ------------------------ | --------------------------------------------------------------------------- |
| `base_url`                   | `LLM_PROXY_BASE_URL`                 | —                        | Public base URL of this proxy; used by the dashboard for client snippets.   |
| `server.listen`              | `LLM_PROXY_SERVER_LISTEN`            | `127.0.0.1:8090`         | Listen address. Plain HTTP unless both TLS files below are set.             |
| `server.tls_cert_file`       | `LLM_PROXY_SERVER_TLS_CERT_FILE`     | *(empty)*                | PEM certificate for the listener. Set together with `server.tls_key_file`; setting only one is rejected. Clients must trust this certificate or its issuer. |
| `server.tls_key_file`        | `LLM_PROXY_SERVER_TLS_KEY_FILE`      | *(empty)*                | PEM private key matching `server.tls_cert_file`.                            |
| `server.max_body_bytes`      | `LLM_PROXY_SERVER_MAX_BODY_BYTES`    | `16777216`               | Maximum request body size (16 MiB).                                         |
| `auth.file`                  | `LLM_PROXY_AUTH_FILE`                | *(empty)*                | Path to the JSON key store. Empty disables client authentication — keep the listener on loopback if you do. |
| `stats.persist_file`         | `LLM_PROXY_STATS_PERSIST_FILE`       | `~/.local/state/llm-proxy/stats.json` | JSON snapshot backing dashboard history. Empty disables persistence and time-range charts. |
| `stats.persist_interval`     | `LLM_PROXY_STATS_PERSIST_INTERVAL`   | `1m` when persistence is enabled | How often stats are flushed to `stats.persist_file`. |
| `stats.retention_days`       | `LLM_PROXY_STATS_RETENTION_DAYS`     | `7` when persistence is enabled | Bucket retention period; `0` keeps history indefinitely. |
| `stats.redis_url`            | `LLM_PROXY_STATS_REDIS_URL`          | *(empty)*              | Redis/Valkey URL for shared stats and cross-instance dashboard notifications. When set, this replaces local JSON stats persistence. |
| `stats.redis_key_prefix`     | `LLM_PROXY_STATS_REDIS_KEY_PREFIX`   | `llm-proxy:stats:`     | Prefix used to isolate this proxy's stats keys and Pub/Sub channel in a shared Redis/Valkey instance. |
| `grok_auth_file`             | `LLM_PROXY_GROK_AUTH_FILE`         | `~/.config/grok-proxy/auth.json` | xAI account session file used by the Grok subscription backend. This is not an API key. |
| `workbuddy_auth_file`        | `LLM_PROXY_WORKBUDDY_AUTH_FILE`    | `~/.config/llm-proxy/workbuddy-auth.json` | Account session created by the WorkBuddy browser sign-in flow. |
| `codex_auth_file`            | `LLM_PROXY_CODEX_AUTH_FILE`        | `~/.config/llm-proxy/codex-auth.json` | ChatGPT session created by the Codex device-code sign-in flow. |
| `zcode_auth_file`            | `LLM_PROXY_ZCODE_AUTH_FILE`        | `~/.config/llm-proxy/zcode-auth.json` | ZCode session created by the browser sign-in flow. |
| `minimax_code_auth_file`     | `LLM_PROXY_MINIMAX_CODE_AUTH_FILE` | `~/.config/llm-proxy/minimax-code-auth.json` | MiniMax Code session created by device-code sign-in. |
| `minimax_code_auto_checkin` | `LLM_PROXY_MINIMAX_CODE_AUTO_CHECKIN` | `true` | Automatically claim eligible MiniMax daily rewards at startup and on hourly checks. |
| —                            | `LLM_PROXY_ZCODE_CAPTCHA_SOLVER_URL` | empty | Optional internal endpoint that returns a fresh one-use ZCode CAPTCHA proof for optional plan claims and rare model-request security challenges. Solver failures are surfaced instead of silently reusing a browser proof. |
| `backends[].type`            | —                                    | required                 | Registered backend type (`abliteration`, `anyrouter`, `apodex`, `deepseek`, `opendesign`, `venice`, `opencode`, `opencode-zen`, `opencode-go`, `grok`, `workbuddy`, `codex`, `zcode`, `minimax-code`, `minimax-token-plan`, `mimo-token-plan`, `mistral`, `mistral-vibe`, `nous`, `openrouter`, `cloudflare`, `paperinstruments`, `zai`); at most one backend per type. |
| `backends[].base_url`        | —                                    | per-provider default     | Override the upstream endpoint; required for `cloudflare` (account-scoped URL). |
| `backends[].api_key_env`     | —                                    | —                        | Name of an environment variable holding an ordinary upstream key. Account-backed backends (`grok`, `workbuddy`, `codex`, `zcode`, `minimax-code`) use their web sign-in sessions instead. |
| `backends[].api_key`         | —                                    | —                        | Literal ordinary upstream key. Account-backed backends use their web sign-in sessions instead. |
| `backends[].enabled`         | —                                    | `true`                   | Set `false` to take the backend out of routing without deleting it.         |
| `backends[].trace_propagation` | —                                 | `false`                  | Opt a trusted backend into W3C trace context on inference requests to its resolved origin. Baggage is never sent. |
| `backends[].default_model`   | —                                    | —                        | Model used when a client model cannot be matched against this backend's catalog. |
| `backends[].usage_key_env`   | —                                    | —                        | `opendesign` only: env var holding the account control key used solely to read plan usage. |
| `backends[].workspace_id`    | —                                    | —                        | `opendesign` only: workspace whose plan usage is shown; empty selects the account default. |
| `backends[].fallbacks`       | —                                    | —                        | Alternate backends (with optional model rewrites) tried when this backend fails before anything reaches the client. |
| `backends[].retry_attempts`  | —                                    | `3` when omitted         | Extra connection-phase attempts after a transient upstream failure. An explicit `0` makes one request one upstream call. |
| `backends[].retry_max_backoff` | —                                  | `30s`                    | Cap on a single retry pause (exponential backoff and provider `Retry-After`). |
| `routes.<model>.backend`     | —                                    | —                        | Backend serving this inbound model name.                                    |
| `routes.<model>.model`       | —                                    | inbound model name       | Upstream model name sent to the backend.                                    |
| `routes.<model>.fallbacks`   | —                                    | —                        | Fallbacks for this route, tried before the backend's own.                   |
| `default_route.backend`      | —                                    | —                        | Backend for models that match nothing else.                                 |
| `default_route.model`        | —                                    | inbound model name       | Upstream model rewrite applied on the default route.                        |
| `default_route.fallbacks`    | —                                    | —                        | Fallbacks applied when the default route backend fails.                     |
| `log_level`                  | `LLM_PROXY_LOG_LEVEL`                | `info`                   | Log verbosity.                                                              |
| `log_format`                 | `LLM_PROXY_LOG_FORMAT`               | `text`                   | `text` or JSON logging.                                                     |

Tracing is configured through the standard `OTEL_*` environment variables
(`OTEL_TRACES_EXPORTER=otlp`, `OTEL_EXPORTER_OTLP_ENDPOINT`,
`OTEL_EXPORTER_OTLP_PROTOCOL`). When none is set, tracing stays a no-op.
With a collector configured, request spans accept incoming W3C trace context
and backend attempts get child spans carrying `llm_proxy.backend`,
`llm_proxy.model` and the attempt's outcome; the access log gains the matching
`trace_id`. Successful health, readiness, and metrics requests are omitted
from access logs and traces, but remain in request metrics. Their failures are
logged and traced. Outbound propagation defaults to disabled. Set
`trace_propagation: true` on an individual trusted backend to send the active attempt's W3C
`traceparent` and `tracestate` to that backend's resolved origin (scheme,
host, and port), including its provider default when `base_url` is omitted.
This applies to all inference backends and each fallback's own setting.
Redirects to a different origin receive no trace context; catalog, account,
and authentication requests do not opt in. Baggage is never propagated.
Per-backend propagation is independent of incoming trace-context acceptance.

For an HA deployment, configure every proxy instance with the same
`stats.redis_url` and `stats.redis_key_prefix`. Redis/Valkey becomes the
shared source for dashboard counters, latency histograms, time series, recent
failure and request feeds, request inspection details, and
cross-instance live-update notifications. Prometheus metrics remain
per-instance and should continue to be scraped from every replica. If Redis is
not configured, dashboard reads use process-local stats. If Redis becomes
unavailable, the proxy continues serving requests; aggregate statistics fall
back to process-local metrics, while the shared failure feed, request feed, and
inspection endpoints return HTTP 503 rather than an incomplete local history
or a misleading missing-request response.

Per-backend fields have no flat environment-variable form; configure them in
the YAML file.

## Authentication

Users and keys live in the JSON file named by `auth.file`:

```json
[
  {
    "name": "alice",
    "keys": [
      {
        "id": "0d7f...",
        "name": "laptop",
        "hash": "salt-hex:digest-hex",
        "created_at": "2026-08-22T12:00:00Z",
        "last_used": "2026-08-22T13:37:00Z"
      }
    ]
  }
]
```

Keys are generated as `llx_` followed by 48 hex characters. Only a salted
SHA-256 hash is stored — `hex(16-byte-salt):hex(sha256(salt || key))` — and
verification is constant-time, so the plaintext is unrecoverable and is shown
only once at creation. The store is written atomically with `0600`
permissions. Keys can be disabled without deleting them (`disabled: true`),
and `last_used` records recent activity.

Clients present the key either as `Authorization: Bearer llx_...` or as
`x-api-key: llx_...`.

## Endpoints

| Method | Path                          | Purpose                                        |
| ------ | ----------------------------- | ---------------------------------------------- |
| POST   | `/v1/messages`                | Anthropic Messages API (any backend, via [translation](#api-translation)) |
| POST   | `/v1/messages/count_tokens`   | Anthropic token counting                       |
| POST   | `/v1/chat/completions`        | OpenAI Chat Completions API (any backend)      |
| POST   | `/v1/responses`               | OpenAI Responses API (any backend)             |
| GET    | `/v1/models`                  | Merged model catalog using `<backend>/<id>` IDs |
| GET    | `/`                           | Dashboard: status, routing, per-model stats, client setup |
| GET    | `/api/overview`               | JSON data used by the dashboard SPA |
| GET    | `/api/zcode/usage`            | Current ZCode plan entitlement metadata |
| GET    | `/api/zcode/quota`            | ZCode quota buckets and remaining balances |
| GET    | `/api/zcode/balance`          | Alias of `/api/zcode/quota` |
| GET    | `/api/zai/usage`              | Z.ai GLM Coding Plan quota windows |
| GET    | `/api/minimax-token-plan/usage` | MiniMax Token Plan 5-hour, weekly, and video quota |
| GET    | `/api/deepseek/usage`         | DeepSeek account balance |
| GET    | `/api/updates/ws`             | WebSocket stream of stats-change events for the dashboard |
| GET    | `/api/updates/sse`             | Server-Sent-Events twin of the WebSocket, for transports that cannot upgrade |
| GET/POST | `/login`                    | Web-only xAI account sign-in for Grok |
| GET/POST | `/login/workbuddy`          | Web-only WorkBuddy account sign-in |
| GET/POST | `/login/codex`              | ChatGPT device-code sign-in for Codex |
| GET/POST | `/login/zcode`              | Web-only ZCode account sign-in and optional plan-claim verification |
| GET/POST | `/login/minimax-code`       | Web-only MiniMax Code device-code sign-in |
| POST     | `/login/zcode/captcha`      | Stores a browser verification parameter for the optional plan-claim flow |
| GET    | `/stats`                      | Per-model/backend JSON stats (uptime, latency percentiles, throughput, cache and tool-call rates) |
| GET    | `/api/shapes`                 | Retained attempts' conversion fingerprints: how many keys each hop added, removed, or retyped |
| GET    | `/api/shapes/{id}`            | One attempt's full key/type trees for the client and upstream request and response, plus per-hop diffs |
| GET    | `/healthz`                    | Liveness probe                                 |
| GET    | `/readyz`                     | Readiness probe (lists enabled backends)       |
| GET    | `/metrics`                    | Prometheus metrics                             |

### Model stats

Every upstream request is recorded per backend + model. `/stats` (and the
dashboard's *Model stats* table) summarizes it OpenRouter-style: uptime
(successful / total requests), TTFT and end-to-end latency p50/p90/p99,
output-token throughput p50/p90/p99, cache-hit rate, and tool-call error rate
(errored `tool_result`s seen in later requests over tool calls observed in
responses). Raw series for Prometheus/Grafana live under `/metrics`:
`llm_proxy_model_requests_total`, `llm_proxy_model_ttft_seconds`,
`llm_proxy_model_e2e_seconds`, `llm_proxy_model_tokens_total`,
`llm_proxy_model_output_tokens_per_second`, `llm_proxy_model_tool_calls_total`,
`llm_proxy_model_tool_errors_total`.

`/metrics` also exposes standard Go runtime (`go_*`) and process (`process_*`)
collectors for goroutines, heap, GC, CPU, and resident memory. These describe
only the scraped proxy process, even when request stats are shared via Redis.
Request metrics use registered route templates rather than raw paths. Account
scheduler metrics `llm_proxy_account_scheduler_checks_total` and
`llm_proxy_account_scheduler_last_timestamp_seconds` expose sanitized reason
categories and the last check, mutation attempt, or successful acknowledgment.
These are process-local, reset on restart, and an absent timestamp means no
such event has been observed by that process.

The dashboard's recent-request history retains only request metadata and
bounded upstream error summaries. Requests the proxy refuses before dispatch
(the backend cannot serve the client API, or the request cannot be encoded for
it) appear there too, with status `rejected`, the reason, and the client
request's shape; they are not counted as backend traffic or uptime. Request bodies are never retained or exposed
through the dashboard, so prompts, tool inputs, and client credentials do not
become proxy-owned history.

Every retained attempt additionally records a *shape trace*: the JSON
key/type structure of the client request, the request actually forwarded
upstream, the upstream response, and the response relayed back to the client,
plus a structural diff at each hop (`added`, `removed`, `retyped`, ordered by
JSON Pointer path). This is what makes the translation matrix auditable —
`GET /api/shapes` lists fingerprints with per-hop change counts, and
`GET /api/shapes/{id}` returns the full trees. Inference records types only
(`object`, `array`, `string`, `number`, `boolean`, `null`) and never a value,
so a shape cannot leak a prompt, tool argument, or credential. Trees are
bounded (depth, keys per object, array samples, total nodes, and SSE event
kinds); a region dropped by a bound is marked `cut`. SSE responses are decoded
as they relay, so streaming traffic is recorded without buffering the body.
With Redis configured, every replica serves the same latest 50 requests and
latest 50 failures, ordered by completion timestamp with a stable ID tie-break.
Inspection details for retained failures remain available even after successful
traffic evicts them from the recent-request feed. Once an inspection has left
both bounded feeds, its detail endpoint returns HTTP 404. Without Redis, these
feeds retain their existing process-local behavior.

## Development

```bash
go test ./...
go test -race ./...
go vet ./...
test -z "$(gofmt -l .)"
golangci-lint run
```

CI runs all of the above (see `.github/workflows/`); the lint job builds
golangci-lint from source so it tracks the module's Go version.

### Agent compatibility checks

Run `scripts/e2e/agent_clients_e2e.sh --mock` with Go, Python 3, curl, jq,
GNU timeout, Claude Code and Codex on PATH. The test starts a loopback proxy
and Chat Completions backend in a temporary project. Claude Code reads a
fixture. Codex requests a missing image to exercise tool error handling.
Each CLI must replay the matching tool result and print the final streamed
reply. Omitting `--mock` uses the live OpenCode free tier.

The [agent compatibility workflow](.github/workflows/clients.yml) pins CLI
versions for pull requests and pushes. Weekly and manual runs use the latest
npm releases to detect changes. The Go suite also replays anonymized client
transcripts across the translation matrix. These checks cover specific
versions, tools and paths. Provider behavior and future CLI releases can vary.

### Performance checks

```bash
go test -p 1 ./internal/server ./internal/stats -run '^$' -bench . -benchmem -benchtime=400ms -count=3
```

Compare medians on the same machine. The handler benchmarks use an in-process
backend and include validation, dispatch, inspection and accounting. They
cover a short chat, 512-message native requests and two recorded CLI requests
translated to Chat Completions. Catalog routing looks up the last of 2,000
models. Dashboard benchmarks use 32 models with one day of five-minute
buckets, including a summary after a write. Network and model inference
latency are outside these measurements.
