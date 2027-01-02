# TRAE SOLO CN

The `trae` provider supports personal mainland China accounts. Use `go run ./cmd/server --trae-login --no-browser` and paste the complete loopback callback into the same session, or sign in through management v8. Keep the callback and credential file private. A PKCE login stores its signing key with the credential; move the file as a unit. Existing credentials keep their binding and refresh flow.

## Protocol reference

Generation follows the local Magpie `@magpie-community/opencode-trae-auth` 0.2.124 reference (`v5bridge.mjs`, `v5template.json`, `agentv3.mjs`). Catalogue and account handling retain the `dsh-our-free-model` 3.2.8 reference (MIT, Copyright (c) 2026 Ebony-Vinyl). Neither runtime is required.

- **Default:** Agent V5 `POST /api/agent/v5/generate` (3.4.44 / 20261222). The account's catalogue supplies the function and model configuration, not a RAW detail name. Each client turn carries the supplied transcript. Native ToolSearch rounds reuse the returned context and history within that turn. Cancellation requests `/api/agent/v5/stop` when a context is known.
- **Alternative:** set `DSH_TRAE_AGENT_V3=1` before startup to select `POST /api/agent/v3/create_agent_task` (3.4.38 / 20261124). This is a flat task with a separate session per turn, not `llm_utils_chat`. Only the duplicate UI record is shortened at the 256 KiB limit; the model receives the fitted prompt.
- Both use `api5-normal.mchost.guru`. A custom `base-url` must support the native encrypted requests and image upload API. The old standard `trae-api-cn.mchost.guru` setting uses the new generation host automatically. Catalogue discovery still uses `/api/ide/v1/batch_get_detail_param` with its network/5xx fallback.
- Payload rules now target the Agent document, for example `run_context.agent.config_name` and `options.reasoning_effort_level` on V5. Update any rules written for the retired RAW or utility chat fields. Rules are evaluated before sealing each request.
- Inline PNG, JPEG, WebP and GIF images on image-capable models are uploaded to Trae and referenced by resource ID. The signed storage request does not carry account credentials. Remote image URLs are not fetched.
- Only real client tool declarations are sent. Some accounts reject short tool lists or a specific channel with `4011 access_rejected [U002]`. The proxy does not generate filler tools or replay a refused turn on another channel. `4008` indicates quota pressure; `4011` alone is not proof of exhaustion.

The normal context window is at most 200,000 tokens. To opt in to Max for eligible catalogue entries, set `DSH_TRAE_MAX_MODE=1` before startup. `DSH_TRAE_MAX_MODELS` optionally limits this to a comma-separated list of upstream model IDs. Max requires an explicit larger window, capped at 1,000,000. Output limits and `DSH_TRAE_MAX_COMPLETION_TOKENS` affect the local input budget, not a guaranteed upstream generation cap. Oversized transcripts may omit earlier messages. These settings do not grant additional account permissions.

The registered list is account-specific. An unavailable catalogue can leave cached or static models visible; a model being listed is not proof of successful inference. Token usage is not a remaining-credit estimate. Standalone token counting, enterprise and international accounts are not supported.

## Daily check-in

The growth API follows the status, claim and status read-back of `@magpie-community/opencode-trae-auth` 0.2.124 (MIT). Both POST requests use `{"req_source":1}`. A claim is confirmed only by `checked_in: true`. The status API reports a single `credit` amount when available, never the sum of overlapping awards.

Device priority: configured `X-Device-Id`, credential JSON `checkin_device_id`, a readable local Trae CN or TRAE SOLO CN profile matching the account UID, then numeric `device_id`. Use the account's own registered ID as an 8–20 digit string. An unreadable, protected or ambiguous profile is skipped. No desktop token is used. On a server, supply `checkin_device_id` separately from the OAuth device. A missing valid ID blocks check-in with `trae_device_id_required`.

A refused claim (`trae_checkin_code_9074`), a device already checked in (`trae_checkin_code_9095`), or a claim not confirmed on read-back is unavailable, not a confirmed award. CLIProxyAPI does not generate substitute device IDs or change identity to repeat a rejected claim.

## Verification

Run `go test ./internal/auth/trae ./internal/checkin ./internal/api/handlers/management ./internal/runtime/executor ./internal/runtime/executor/helps ./sdk/cliproxy ./test -run 'Trae|DesktopIdentity|Catalogue|DetailParam'` for offline fixtures. Use an authorized account for live checks. Pick a model returned by `/v1/models`, including its configured prefix, and use the proxy's downstream key:

```sh
curl -N http://localhost:8317/v1/chat/completions \
  -H "Authorization: Bearer $PROXY_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"trae/deepseek-v4.1-flash-1214","messages":[{"role":"user","content":"Reply with OK"}],"stream":true}'
```

Check for assistant content and a terminal event, not just HTTP 200. Test non-streaming with `stream: false`. For tool use, send a function schema, then include the assistant call and its matching tool result in the next request. `/v1/responses` and `/v1/messages` use the same upstream routing with their respective client formats.

## Third-party notices

Agent protocols and image upload adapted from Magpie and Trae2API-Hub.

MIT License

Copyright (c) 2026 magpie-community contributors  
Copyright (c) 2026 Trae2API-Hub contributors

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
