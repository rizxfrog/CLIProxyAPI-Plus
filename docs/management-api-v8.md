# v8 Management API

The built-in management API uses `/v8/management`. Configuration endpoints follow
[config.example.yaml](../config.example.yaml). Operational endpoints are grouped
by function. Only [plugin routes](#plugin-compatibility) remain under `/v0`.

## Access

Send `Authorization: Bearer <management-key>` or `X-Management-Key: <management-key>`.
OAuth callbacks validate a pending login state and do not require a management-key
header. Home mode disables local management endpoints, including plugin routes.

Authenticated management responses include `X-CPA-SERVER-ID` when an identity
is available, including on authenticated plugin routes. Cross-origin
clients can read the header. Authentication failures, CORS preflights, OAuth
callbacks without key authentication, and non-management routes do not expose it.

`GET /v8/management/server/server-id` returns the active server identity:

```json
{"server-id":"20fb88e4-73ab-44db-b5b5-4e7120ba3368"}
```

The endpoint and its header use the same authenticated request snapshot. The
identity is distinct from the Home node identifier: Home config updates do not
replace the local runtime identity.

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. Pass `?raw=true` on GET to read the exact stored file bytes untouched. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Pass `raw=true` (or `raw=1`) to
`GET /config.yaml` to return the exact stored configuration file bytes without
v8 projection, migration, comment rewriting, or YAML re-encoding. Successful v8
configuration writes save the latest layout; reads and rejected writes leave the
file unchanged. Historical v8 paths and request bodies remain accepted as
aliases.

`server.server-id` is a nonzero, hyphenated UUID. Successful v8 writes trim and
lowercase an explicit UUID. If the resulting identity is missing, null, blank,
or invalid, the write saves a fresh UUIDv4. For example, deleting
`/config/server/server-id` rotates the identity, while an unrelated PATCH keeps
an existing valid ID. Include the current ID when using a full replacement if
clients should continue to see the same deployment. Successful writes return
`status`, `config-version`, and the saved `server-id`; the response header matches
the saved value. A read-only configuration without an explicit ID can show its
process-local ID in the read view without persisting it. Set an explicit UUID
if a read-only deployment needs the same ID across restarts.

Only the first YAML document supplies runtime settings. JSON and path writes
preserve the remaining documents byte-for-byte; YAML PUT replaces the complete
stream and preserves the trailing documents supplied in that request. Invalid
YAML in any document rejects the write without modifying the file.

Configuration GET responses and successful writes return a strong `ETag` for
the exact stored bytes. Use it as `If-Match` to guard against lost updates. A
stale conditional write returns `412 Precondition Failed`; an unconditional
write whose file snapshot changes during processing returns `409 Conflict`.
Re-read the configuration before retrying either response.

JSON writes accept the value directly, without a `{ "value": ... }` envelope.
PUT replaces its target. PATCH merges objects and replaces lists and scalars.
Scalar field updates retain existing comments; complete replacements use the submitted document.
DELETE removes a field. Paths identify mapping keys, not array indexes; replace
an entire list to change its entries. Optional per-key `null` overrides inherit
the corresponding group value. Legacy field names are rejected by v8 writes.

| Example path | Value or purpose |
| --- | --- |
| `/config/access/api-keys` | Client authentication keys, for example `["client-key"]`. |
| `/config/api-keys` | All upstream provider groups. |
| `/config/api-keys/codex` | Codex upstream groups. |
| `/config/client/codex/optimize-multi-agent-v2` | Boolean, default `false`; applies to Codex clients across OAuth and API-key routes. |
| `/config/observability/logs/debug` | A boolean, for example `true`. |
| `/config/routing/retry/request-retry` | A number, for example `0`. |
| `/config/plugins/configs/<id>` | A plugin configuration object. |

For example, `PATCH /v8/management/config` with this body disables additional
request retries while preserving other settings:

```json
{
  "routing": {
    "retry": {
      "request-retry": 0
    }
  }
}
```

JSON reads omit TURN usernames and credentials under
`oauth.providers.codex.live-media-relay.ice-servers`; YAML reads include them.
The Home-owned revision fields
`credentials.concurrency.lifecycle-config-revision`,
`credentials.concurrency.observation-barrier-revision`, and `plugins.auth-revision`
cannot be changed through these endpoints.

### Weighted routing with session affinity

Set `routing.strategy` to `weighted-round-robin` to use per-credential integer
`weight` values (default `1`, maximum `1000000`; non-positive values are excluded).
With `routing.session-affinity` enabled, sticky requests, parent inheritance,
Guardian selections, and LCP matches also consume weighted credits without moving
existing bindings. New or reselected sessions favor under-served credentials
within the same eligible credential set. For example, with weights `3:1`, four
sticky requests to the second credential can be compensated by twelve new
requests to the first when both remain eligible.

Different priority tiers, transport preferences, and retry/cooldown candidate
sets keep separate credits; returning to a set resumes its retained credits.
Pinned requests account against the eligible pool before pinning, within the
pinned credential's priority tier and transport class, even when session affinity
is disabled. Pinned and ordinary requests share the same weighted credits. A
lower-priority binding never shifts the request ratio among higher-priority credentials.

Settled credits are capped at ±32 times the eligible pool total, so request
ratios are approximate rather than guaranteed. While reservations are in flight,
committed balances can temporarily exceed the cap; their pending offsets remain
intact until the pool settles, including when the last reservation rolls back. Sticky requests still use their binding at
the cap, but stop adding compensation when their full credit delta cannot fit.
New sessions continue repaying debt and earning credit, so excessive sticky
traffic does not starve smaller-weight peers.

Credits are local to the CPA process and reset on restart, selector replacement,
or bounded pool-cache eviction. Concurrent selections see pending credit; local
selection/binding success confirms it, while failure releases it. In Home mode,
scheduling and credit accounting remain owned by Home. With matching CPA and Home
versions, retained WebSocket responses (including Codex duplex successors) report
`home_selection.reused` through usage so Home can charge later turns without
redispatching or acquiring another concurrency slot. The scheduling model is
carried separately from the upstream model. First-turn primary usage does not
charge again. Split additional-model billing records (such as image usage) carry
`home_selection.additional` and never add scheduling charges, even when they have
independent execution IDs. Each reused execution is charged once through primary
usage; redelivery of that execution ID is deduplicated.
Compensation arrives after completion and uses Home's current eligible
pool and API-key permissions, so it remains approximate. Old peers ignore the
optional metadata; missing usage cannot compensate a reused turn.

### Codex multi-agent configuration migration

`client.codex.optimize-multi-agent-v2` is the sole runtime setting. Loading older
YAML accepts `providers.codex.optimize-multi-agent-v2`,
`oauth.providers.codex.optimize-multi-agent-v2`, and the flat
`codex.optimize-multi-agent-v2` path. The client path always wins conflicts,
including explicit `false` or `null`. If it is absent, the historical OAuth path
wins over `providers`, which wins over the flat path.

These aliases now have client-wide semantics, not OAuth-only scope. Loading does
not rewrite legacy-only settings; normalization removes aliases conflicting with
the client path. A successful v8 write migrates the aliases while preserving their
comments. Historical API paths remain usable. Home configuration publishers
need matching client schema support before emitting the new path; older YAML
payloads remain readable.

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/server/server-id` | GET | Get the active deployment UUID. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. |
| `/routing/session-affinity` | DELETE | Release session-affinity bindings for one `session_id` or one credential (`auth_index` / `name`). |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/automation/checkin/providers` | GET | List supported check-in protocols, defaults, and protected request headers. |
| `/automation/checkin/status?provider=<id>` | GET | Read in-memory daily plans and results, optionally filtered by provider. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/codearts-quota?auth_index=<index>` | GET | Read total credits, `packages` (basic, bonus, ondemand or tokens), and the separate free daily token pool. `period_start`, `period_end`, `credit_reset_at`, `daily_reset_at` and package `expires_at` are Unix milliseconds. A missing daily pool does not mean the subscription is exhausted. |
| `/credentials/verify` | POST | Run an operator-triggered, account-pinned inference verification using an isolated session and minimal 1-token prompt. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET, POST | Start built-in or plugin OAuth (supports `name`/`auth_index` for targeted credential recovery and optional `verify` opt-in). |
| `/oauth/siwc/bind` | POST | Start SIWC binding to an existing file-backed Codex OAuth credential. |
| `/oauth/siwc/status` | GET | Read local SIWC credential status (`off`, `valid`, or `invalid`). |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/trae-auth-callback` | POST | Submit a pasted TRAE callback URL. |
| `/cline-auth-callback` | POST | Submit a pasted Cline callback URL or code. |
| `/xiaohuanxiong-auth-callback` | POST | Submit a pasted Xiaohuanxiong callback URL or code. |
| `/codearts-auth-callback` | POST | Submit a pasted CodeArts callback URL or code. |
| `/loomy-sms-code`, `/loomy-login` | POST | Start and complete phone verification. Login does not claim points. |
| `/loomy-import` | POST | Send `input` as session text or serialized account JSON. Inspect `imported`, `failed` and per-entry `results` even on HTTP 200. |
| `/loomy-wechat` | POST | `action: start` returns a QR image and short-lived `state`. Include state with `poll`, `send` (phone), `verify` (code) or `cancel`. |
| `/loomy-quota?auth_index=<index>` | GET | Read available points and optional daily window, reset time and `web_session_configured`. No automatic claim. |
| `/loomy-web-session` | POST | Set `web_session` for `auth_index`; an explicit empty string removes the web credential. |
| `/loomy-checkin` | POST | Request today's [Loomy](providers/loomy-integration.md) check-in using `auth_index`. `done` confirms today's state, not a newly issued credit. |
| `/deveco-login` | POST | Validate a previously authorized DevEco JWT (`{"jwt":"<token>"}`) and save the account. |
| `/deveco-quota?auth_index=<index>` | GET | Query [DevEco](providers/deveco-integration.md) credits or the account's enabled token windows without sending an inference request. |
| `/floatboat-auth-callback` | POST | Submit a pasted FloatBoat callback URL. |
| `/web-login/qwen-web` | POST | Acquire and store a Qwen Web browser session. |
| `/plugin-runtimes` | GET | Report native ABI and Bun support, readiness and approved logical instances. No discovery or plugin invocation. |
| `/plugins` | GET | List installed plugins (registered entries include runtime `priority`, `fused`, `artifact_sha256`, `runtime_generation`, and active `management_routes`; disabled or fused plugins advertise empty `management_routes`). |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugin-routes/<id>/<subpath>` | GET, POST, PUT, PATCH, DELETE, HEAD | Atomically invoke a plugin-owned management route (`/v0/management/<subpath>`) using a dedicated prefix isolated from core `/v8/management/*`, `/v0/management/*`, and `<provider>-auth-url`; requires `X-CPA-Plugin-Generation` (per-process monotonic positive integer with random startup offset) and accepts optional `X-CPA-Plugin-SHA256` (64-char hex digest, recommended to verify binary identity across restarts). (`OPTIONS` is handled by global CORS preflight.) |
| `/plugins/store` | GET | List the plugin store (supports optional `?refresh=true` to bypass cached release checks). |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

## Automatic check-in

Daily rewards are opt-in under `automation.checkin.providers`. Supported IDs are
`codearts`, `codebuddy-cn` (WorkBuddy), and `trae`; missing providers are disabled.
The **Control → Automatic checkin** page edits this section. Home execution nodes
do not run this scheduler; their management endpoints remain disabled.

Read the stored section with `GET /config/automation/checkin`; an omitted section
returns 404. Replace one provider with
`PUT /config/automation/checkin/providers/codebuddy-cn`, using the direct JSON body:

```json
{
  "enabled": false,
  "timezone": "Asia/Shanghai",
  "window": { "start": "00:10", "end": "03:10" },
  "headers": { "UID": "${meta.uid}" }
}
```

The UID header is a template example, not a required header for every provider.
`${meta.uid}` reads the nested `meta.uid` from each current credential snapshot;
it is never expanded in the browser or persisted as a rendered value. Scalar
values and text composition are supported; `$${` escapes a literal `${`.
Missing/null/non-scalar fields block only the affected account. Authentication,
signature and transport headers are system-owned and cannot be overridden.
Custom headers are confined to check-in/verification requests and redirects are
not followed. Use a provider-level PUT to remove omitted headers; PATCH merges maps.

Windows are same-day, half-open `[start, end)` intervals. H:MM and HH:MM are accepted;
24:00 is valid only as the end. Timezones use IANA names. Each account independently
draws a daily time. Startup inside a window draws from the remaining interval;
startup outside it queues immediate recovery, including times before the start.
Normal midnight rollover keeps the configured random window instead of signing
in early. Completion is in memory only; an upstream-confirmed already-done state
also completes the day. Failed attempts are not retried on every scheduler tick.

A successful provider-level replacement adds `config_fingerprint` to the normal
save response. Compare it with the provider's `config_fingerprint` in the status
response to distinguish persisted configuration from asynchronous runtime application.

`GET /automation/checkin/providers` returns `{ "providers": [...] }`, with `id`,
`name`, `defaults`, and `protected_headers` per entry. Status returns
`config_fingerprint`, optional `disabled_reason`, `providers`, and `accounts`.
Each provider has `id`, `enabled`, `timezone`, `date`, and `config_fingerprint`.
Account entries contain `auth_id`, a safe `account` display name, `provider`,
`date`, `phase`, `trigger`, `outcome`, `completed`, optional `scheduled_at`,
`started_at`, `finished_at`, and safe `error`/`warning` codes. Timestamp values
are RFC3339. No raw credential metadata or rendered request headers are returned.

Phases are `scheduled`, `queued`, `running`, `done`, `failed`, or `blocked`.
Outcomes distinguish `success`, `already_done`, `unavailable`, `failed`, and
`blocked`; only the first two set `completed=true`. A business-unavailable result
uses the failed phase without claiming success. Cross-midnight results do not
complete another business date without matching upstream date evidence.
## Credential model aliases

`POST /credentials` and `PATCH /credentials/fields` accept `model_aliases` as an
array of objects or `null`. The canonical field takes precedence over the legacy
`model-aliases` spelling. For example, `[{"name":"upstream","alias":"public","force-mapping":true}]`
routes `public` to `upstream`. Use JSON booleans for `fork`, `force-mapping` and
`openapi`. Invalid types and nested alias patches are rejected before saving
the credential. Patching the field with `[]` or `null` clears the override.
Aliases in `models`, plugin defaults and global rules can still apply.

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`,
`codebuddy-cn`, `codebuddy-ai`, `minimax`, `minimax-cn`, `qoder-cn`,
`qoder-ai`, `xai`, `trae`, `cline`, `xiaohuanxiong`, `codearts`, `deveco`, `devin`,
`google-ultra`, `copilot`, `meta`, `floatboat`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. To target recovery
at a specific existing credential, pass `name` (or `auth_index`) via query parameter
or POST JSON body; authenticating a different account will be rejected rather than
overwriting or clearing the target credential's recovery state. By default, post-login
inference verification is not executed automatically to avoid unexpected token
consumption; operators may explicitly opt in by passing `verify: true` (and optional
`verify_model`) when starting the targeted login, or trigger verification explicitly
after adoption via `POST /v8/management/credentials/verify` (`{"name":"<file>","model":"<optional-model>"}`).
The login response includes the authorization URL and a session `state` (plus `target_auth_id`
when targeted). Use that state for status queries and cancellation.

Callbacks accept `provider`, `state`, `code`, and `error` as GET query parameters
or POST JSON fields. POST also accepts `redirect_url` containing the complete
callback URL. If `provider` is omitted, it is inferred from the pending state;
an explicit provider must match that state. Poll until the status is `ok` or
`error`; `wait` means the login is still pending. Callback acceptance alone does
not mean credential exchange and persistence have completed. For `codex`, `claude`,
`antigravity`, and `devin` logins (as well as targeted re-logins), a completed
`/oauth/status` response also reports the persisted credential `auth_id` along
with `saved`, `adopted`, and recovery status fields.

Providers whose callback lands on a loopback URL or a desktop-app deep link that
the proxy cannot receive use a dedicated `POST /<provider>-auth-callback` with a
`state` field plus either `redirect_url` or `code`:
`trae`, `cline`, `xiaohuanxiong`, `codearts`, and `floatboat`. These endpoints
parse the provider's own callback shape and bind the pasted value to the pending
session server-side, so callers that hold a bare code or a provider-specific URL
do not need the shared `/oauth/callback` fields.

Qwen Web has no OAuth flow. `POST /web-login/qwen-web` acquires and stores a
browser session from a pasted cookie, account password, or session token.

Go hosts can use [`sdk/auth.PrepareOAuthReauthorization`](../sdk/auth/oauth_reauthorization.go)
to capture a target when starting a session. Keep the target on the server and
call `target.Apply` with the completed login before saving it. The default
`OAuthRequireSameAccount` policy requires a verifiable account and a complete
grant. Standalone CPA explicitly selects `OAuthFileCompatibility` to preserve
legacy filenames, plugin portals and same-domain Kimi recovery when no stable
account ID is available. The host owns session authorization, storage and
runtime adoption. See the [Go example](../sdk/auth/oauth_reauthorization_test.go).

Import uses `POST /v8/management/oauth/import?provider=vertex`. The `provider`
query parameter is required; Vertex is currently the supported import provider.

### Sign in with ChatGPT (SIWC) binding

SIWC is a second credential partition of an existing Codex credential, not a new
provider. This flow is available only in standalone CPA with local file-backed
Codex OAuth credentials. Home mode and non-file storage backends are not supported.

Start a binding with management authentication:

```http
POST /v8/management/oauth/siwc/bind
Authorization: Bearer <management-key>
Content-Type: application/json

{"name":"codex-example.json"}
```

`name` identifies an existing managed credential by its ID or file name; it is not
an arbitrary filesystem path. The credential must contain nonempty outer Codex
access and refresh tokens. A successful start returns:

```json
{
  "status": "ok",
  "url": "https://auth.openai.com/api/accounts/authorize?...",
  "state": "<random-state>",
  "flow": "siwc_bind",
  "expires_in": 300
}
```

Opening the returned URL starts authorization. Its redirect URI is fixed to
`http://127.0.0.1:1455/auth/callback`. This endpoint does not start a listener on
port 1455: for remote deployments, paste the complete URL from the browser address
bar, even if the loopback page cannot be reached, and submit it to the server:

```http
POST /v8/management/oauth/callback
Content-Type: application/json

{"provider":"codex","redirect_url":"http://127.0.0.1:1455/auth/callback?state=<state>&code=<code>&client_id=<issued-client-id>"}
```

The v8 callback also accepts `state`, `code`, and `client_id` directly as POST JSON
fields or GET query parameters. Initial SIWC binding requires the **issued**
`client_id` from the callback; the authorization URL's `dynamic_agent_client` is
not a substitute. When rebinding a credential that already stores an issued
`siwc.client_id`, the server reuses that registration on the authorization URL
(without `agent_name_hint`), accepts callbacks that omit `client_id` or return the
same `client_id`, and rejects callbacks with a different `client_id` without
exchanging tokens. Error callbacks can supply `error` instead of `code` and
`client_id`. Conflicting parameters are rejected. The target, PKCE verifier, device
ID, saved client ID, and redirect URI are retained on the server and cannot be
changed by a callback. Callback values are handed directly to the SIWC session
rather than written to legacy callback files. Neither callbacks nor status responses
return tokens.

Poll `GET /oauth/status?state=<state>` until `ok` or `error`. `wait` means binding
has not completed, including while tokens are being exchanged. Success means the
new `siwc` partition and `use_siwc=true` have been saved and published to the auth
manager. Other credential fields are retained. Rebinding explicitly replaces the
SIWC partition while reusing a valid existing device ID and issued client ID.

`DELETE /oauth/session?state=<state>` cancels a pending binding. Cancellation that
wins the commit gate prevents saving a late token response; cancellation after
commit returns `cancelled:false`. Duplicate callbacks and a second pending binding
for the same credential return `409`. Missing targets return `404`; ineligible
targets and incomplete callbacks return `400`. Deleting or replacing the target
through the v8 credential API invalidates its pending binding. An old server
returns `404` for the start endpoint; clients must not fall back to ordinary Codex
login. Sessions are process-local, expire after five minutes, and do not survive
restart; deployments with multiple independent instances require session affinity.

Query local SIWC status for a Codex credential with `GET /v8/management/oauth/siwc/status?name=<name>` (or `?auth_index=<auth_index>`). The endpoint reads local credentials and runtime rejection state without triggering refresh or upstream verification requests, and returns `{"status": "off" | "valid" | "invalid"}`.

For Codex entries, `GET /credentials` includes these non-secret summary fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `siwc_bind_supported` | boolean | This credential is eligible for the binding flow. Missing means unsupported. |
| `use_siwc` | boolean | Requests are configured to use the nested SIWC credential. |
| `siwc_status` | string | Local SIWC status: `off`, `valid`, or `invalid`. |
| `siwc_bound` | boolean | SIWC access token, refresh token, and issued client ID are present; not a live validity check. |
| `siwc_expires_at` | optional RFC3339 string | Stored SIWC expiration, when available. |
| `access_token_expires_at` | optional RFC3339 string | Active access token expiration deadline, when available. |
| `next_refresh_after` | optional RFC3339 string | Next scheduled automatic refresh check, when in the future. |
| `requires_sign_in` | boolean | Automatic renewal failed with a terminal grant rejection and independent sign-in is required. |
| `renewal_state` | string | Renewal lifecycle state: `sign_in_required`, `expired_sign_in_required`, `retry_scheduled`, `awaiting_first_renewal`, or `renewal_verified`. |
| `recovery_stage` | string | Post-login runtime adoption and verification stage: `sign_in_required`, `quota_blocked`, `loaded`, `inference_verified`, or `renewal_verified`. |
| `adopted` | boolean | Whether the current credential version is loaded in the running auth manager. |
| `inference_verified` | boolean | Whether the current credential version has completed an inference response. |
| `renewal_verified` | boolean | Whether the current credential version has completed an automatic refresh cycle. |
| `refresh_error` | optional object | Sanitized last refresh failure (`code`, `message`, `http_status`) with no tokens, codes, or URLs. |
| `next_action` | optional string | Required operator recovery action (`sign_in` when `requires_sign_in` is true). |
| `recovery_hint` | optional string | Operator guidance explaining instance-scoped OAuth recovery when `requires_sign_in` is true. |
| `renewal_event` | optional object | Deduplicated structured event (`renewal_sign_in_required`) for terminal renewal failures. |

SIWC activation, unbinding, and standalone SIWC credential creation are not
separate management operations in this release.

## Session affinity release

Release session-affinity bindings without restarting the server or interrupting
in-flight requests:

- Release one session:
  ```http
  DELETE /v8/management/routing/session-affinity?session_id=<session_id>
  Authorization: Bearer <management-key>
  ```
- Release every binding held by one credential (by `auth_index` or `name`):
  ```http
  DELETE /v8/management/routing/session-affinity?auth_index=<auth_index>
  Authorization: Bearer <management-key>
  ```
  ```http
  DELETE /v8/management/routing/session-affinity?name=<credential_name>
  Authorization: Bearer <management-key>
  ```

Parameter rules and response semantics:

- `session_id` and credential selectors (`auth_index` / `name`) are mutually
  exclusive. Passing neither or both returns `400 Bad Request`.
- In credential mode, an unknown credential returns `404 Not Found`.
- Releasing a session (or credential) with no active bindings is idempotent and
  returns `200 OK` with `"removed": 0`.
- When `routing.session-affinity` is disabled, the endpoint returns `200 OK`
  with `"active": false` and `"removed": 0` (credential lookup still validates
  that the target exists).
- Requests already in flight are unaffected and cannot restore a released
  binding; subsequent requests for released sessions re-select under current
  priorities.

## Migrating built-in operations

Retired built-in `/v0/management` endpoints return `404`. Update the path and
request body together. A field update takes the JSON value directly. For
example, send `true` to `PUT /v8/management/config/observability/logs/debug`.

| Operation | Path under `/v8/management` |
| --- | --- |
| Manage client API keys | `/config/access/api-keys` |
| Manage provider keys | `/config/api-keys/<provider>` |
| Set the retry count | `/config/routing/retry/request-retry` |
| List or upload credentials | `/credentials` |
| Start a Codex login | `/oauth/auth-url?provider=codex` |
| Submit a callback, check status, or cancel a login | `/oauth/callback`, `/oauth/status`, `/oauth/session` |
| Read logs or pop usage records | `/observability/logs`, `/observability/usage/queue` |

The generic v0 quota routes `/quota/providers`, `/quota/fetch`, and
`/quota/reset` have been removed. For plugin quota operations, use
`/v8/management/plugins/<id>/quota` or the existing plugin paths below.

Existing legacy configuration files are still readable. A successful v8
configuration write migrates the stored document to the current layout.

## Plugin compatibility

`GET /plugin-runtimes` returns `runtimes` and `instances`. Each runtime reports
`runtime`, `supported`, `enabled`, `ready`, `version`, `generation`, `reason`.
Support is a build capability, not executable discovery. Ready means at least one
active registration. The native version is the ABI version; Bun reports its live
version. `X-CPA-SUPPORT-PLUGIN` only describes native support.

Each local Bun row identifies `parent`, logical `id`, `package`, `version`,
`js_provider`, `provider`, `digest`, `generation`, `enabled`, `ready`, `reason`,
`capabilities` and `limitations`. Unregistered configuration has no capabilities
or trusted digest. Optional `process_metrics` are shared by instances in a trust
group and reset on process restart. Do not sum these counters across instances.
`GET /plugins` adds `runtime` and, for registered Bun children, `runtime_parent`,
`runtime_ready`, `capabilities` and `limitations`. Toggle the parent only; do not
use native OAuth, dynamic-library deletion or native store actions on Bun rows.
`GET /credentials` identifies account ownership by `magpie_instance`; only use
`quota_plugin_id` when it matches that owner. Do not infer it from a provider alias.

Locally approved Magpie providers use **v8 only**, under
`/v8/management/plugins/:id`. Use the logical child ID for a multi-provider
package. With `accounts: true` in the deployment policy, `GET /login-methods`
lists zero-based methods. `POST /login-sessions` accepts JSON
`{ "method": 0 }` plus optional `inputs`, `key` or reauthorization `target`.
Poll `GET /login-sessions/:state` without side effects. For `prompt` or `code`,
send the current `sequence` and answers to `POST /login-sessions/:state/continue`.
For `wait`, follow the displayed instructions and poll. `complete` returns the
stored `auth_id`. `DELETE /login-sessions/:state` cancels a pending session.
Use the same authenticated management key and client address throughout the
ten-minute session. Never send credentials or codes in query parameters.

`POST /import` accepts up to 64 `texts` and reports individual successes and
errors. `POST /models/refresh` refreshes discovery. `GET /accounts/:authID/models`
returns an authoritative `models` array, possibly empty, or 404 when unavailable.
Catalog visibility does not grant inference. Only live account models explicitly
approved in the local policy's `execution` section receive provider-prefixed
routes. A provider with `auth.usage` can report read-only quota; querying it
does not clear cooldowns or reset the upstream allowance. See the
[account guide](providers/magpie-p2_CN.md) and [execution policy](providers/magpie-p3_CN.md).

### Magpie package store

Use `/v8/management/magpie-store` with the same management authentication as
above. This is independent of the native binary store. The deployment policy
selects repositories, private credential selectors, offline paths, provider
mappings, capabilities and accepted tree hashes. The API never accepts any of
those as authorizations. See the [deployment guide](providers/magpie-store_CN.md).

| Method and suffix | Request and result |
|---|---|
| `GET /catalog` | `?refresh=true` revalidates discovery. Returns `supported`, `mode` (`disabled`, `strict`, `managed`), optional `reason`, `capabilities`, `switches`, `profiles`, `check`, local `grants` and `sources` with `enabled`, `checked_at`, `stale`, optional `error` and `entries`. A failed refresh is not a delisting. |
| `PUT /runtime` | Managed only. Both booleans are required: `{"plugins":true,"bun":true}`. Returns the saved pair. This changes the global plugin and Bun switches, not deployment mode or individual instances. |
| `PUT /updates` | Managed only. `{"check":true}` enables hourly metadata checks. No automatic installations. |
| `PUT /sources/:id` | JSON `{"enabled":false}` changes discovery only. It does not revoke a running instance. |
| `GET /installations` | Returns `installations` with instance, revision, enabled and ready flags, `current` and optional `previous` releases, independently of the online catalog. |
| `POST /plans` | JSON `{"action":"install","instance":"js-demo","source":"local","package":"@demo/proof","version":"1.0.0"}`. `update` and `pin` also require an exact version. `rollback` needs only the instance and action. |
| `POST /plans/:id/apply` | JSON `{"approval":"…"}` confirms the plan and returns the installation. The first install is disabled. Repeating a current successful plan does not start another worker. |
| `DELETE /installations/:id` | `?revision=<current revision>` is required. Removes the instance and its unreferenced snapshots, not its credentials or external source. |

Only the process environment can opt into `CLIPROXY_MAGPIE_MODE=managed`.
Match a profile by source and exact package, not the display name. It supplies
`instance`, `providers`, `operations` and `versions` (recommended first).
For example, `{"action":"install","source":"magpie-community","package":"@magpie-community/opencode-loomy-auth","version":"0.1.27"}` omits the instance.
An installed package keeps its instance on update or pin. An `unverified_release`
preview can have no instance or mapping and never has an approval. A reviewed
release has `compatibility: "reviewed"` and `authorization` containing `profile`,
`profile_digest` and `operations`; commit adds `approved_at` and a pseudonymous
`actor`. Approval does not enable a worker or authorize an unlisted model.
`account_in_use` means a different instance or package already owns credentials
for the requested provider. Resolve the conflict before previewing again.

Review `next` against `current`, including source, commit, SHA-512 integrity,
tree `digest`, dependencies, providers and permission `changes`. A preview
with `conflicts` returns 200 for inspection but **no usable approval**. For
`local_approval_required`, independently review the tree and update the local
policy before requesting a new plan. Use the same authenticated key and client
address within ten minutes. Never put an approval in a URL or persist it.
Re-preview after expiry (410), a changed selection or generation (409), or an
authorization change (403). Invalid artifacts return 422, unavailable storage
returns 503. Activation uses the existing v8 plugin enablement operation.

The following plugin paths retain their original contracts.

- `/v0/management/plugins` and its plugin-specific configuration, enablement,
  deletion, and quota operations
- `/v0/management/plugin-store` and `/v0/management/plugin-store/:id/install`
- Plugin-defined management routes under `/v0/management/` and browser resources
  under `/v0/resource/plugins/<pluginID>/`

Plugin login can still start at `/v0/management/<provider>-auth-url` for a
plugin-provided identifier. The server supplies `/v8/management/oauth/callback`
as the callback path. Poll `/v8/management/oauth/status` for completion or send
`DELETE /v8/management/oauth/session` to cancel. Retired built-in method and
path combinations remain reserved during plugin registration.
