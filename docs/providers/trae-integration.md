# TRAE SOLO CN

The `trae` provider supports personal mainland China accounts. Use `go run ./cmd/server --trae-login --no-browser` and paste the complete loopback callback into the same session, or sign in through management v8. Keep the callback and credential file private. A PKCE login stores its signing key with the credential; move the file as a unit. Existing credentials keep their binding and refresh flow.

## Protocol reference

Source: the local `dsh-our-free-model` 3.2.8 checkout at `f129b04a09442b6ca5b4aecf0f263fdd97993ebc` (MIT, Copyright (c) 2026 Ebony-Vinyl). This is an independent Go implementation of the default channel-pack protocol, not a dependency on the OFM runtime. The following contracts are source-confirmed, not evidence that a particular account is accepted by the gateway.

| Area | Contract | Reference under `vendor/channel-pack/src/` |
| --- | --- | --- |
| Identity | TRAE CN 3.4.38 / 20261124, Cloud-IDE-JWT, per-account desktop identity. Keep CLIProxyAPI's existing PKCE and legacy refresh support. | `trae-product.ts`, `trae.ts` |
| Catalogue | POST `/api/ide/v1/batch_get_detail_param` to `api5-normal.mchost.guru`, with the legacy host as a network/5xx fallback. A nonstandard `base-url` keeps traffic on that server. | `trae-auth.ts`, `trae.ts` |
| Routing | The account's catalogue selects the function and model detail together. IDE chat functions with a matching detail use `/api/ide/v2/llm_raw_chat`; others use `/api/agent/v3/llm_utils_chat`. No Agent V3 tasks or Remote Session. | `trae-adapter.ts` |
| Messages | Stateless history, inline user images on supported models, serialized function schemas and paired tool calls/results. The gateway streams even for non-streaming callers. | `trae.ts`, `trae-adapter.ts` |
| Errors | Inspect HTTP and in-stream errors. 4008 indicates a quota problem. 4011 alone does not prove exhaustion, invalid credentials or the cause of a refusal. Explicit access denials are not retried as throttling. | `trae-errors.ts`, `trae-adapter.ts` |

The normal context window is at most 200,000 tokens. To opt in to Max for eligible catalogue entries, set `DSH_TRAE_MAX_MODE=1` before startup. `DSH_TRAE_MAX_MODELS` optionally limits this to a comma-separated list of upstream model IDs. Max requires an explicit larger window, capped at 1,000,000. Normal output is capped at 32,000; a RAW Max detail can allow up to 64,000. `DSH_TRAE_MAX_COMPLETION_TOKENS` can lower the cap. These settings do not grant additional account permissions.

The registered list is account-specific. An unavailable catalogue can leave cached or static models visible; a model being listed is not proof of successful inference. Token usage is not a remaining-credit estimate. Standalone token counting, enterprise and international accounts are not supported.

Check-in uses `req_source: 1` and still requires a registered numeric device ID. A rejected claim is not treated as successful just because an entitlement exists. Ordinary correlation headers are generated per request; the proxy does not fabricate opaque client security attestations.

## Verification

Run `go test ./internal/auth/trae ./internal/checkin ./internal/api/handlers/management ./internal/runtime/executor ./sdk/cliproxy ./test -run 'Trae|DesktopIdentity|Catalogue|DetailParam'` for offline fixtures. Use an authorized account for live checks. Pick a model returned by `/v1/models`, including its configured prefix, and use the proxy's downstream key:

```sh
curl -N http://localhost:8317/v1/chat/completions \
  -H "Authorization: Bearer $PROXY_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"trae/deepseek-v4.1-flash-1214","messages":[{"role":"user","content":"Reply with OK"}],"stream":true}'
```

Check for assistant content and a terminal event, not just HTTP 200. Test non-streaming with `stream: false`. For tool use, send a function schema, then include the assistant call and its matching tool result in the next request. `/v1/responses` and `/v1/messages` use the same upstream routing with their respective client formats.
