# DevEco Code (`deveco`)

Unofficial Huawei DevEco Studio CodeGenie integration, **not** Huawei Cloud CodeArts. The reference adapter reports temporary account suspensions lasting about two weeks after abnormal use. Check your service terms and limits before signing in. Do not use a critical account. Inference may consume credits or tokens.

## Sign in

Use a real-name verified mainland China HUAWEI ID and accept the product agreement in the official client first. Browser login checks the local agreement or Studio state. The service's European time-zone restrictions apply. Choose **one** method:

```sh
./cli-proxy-api --deveco-login
# Headless: use an existing authorized grant from your own account.
./cli-proxy-api --deveco-login --deveco-jwt-file /private/path/JWT.json
```

The browser must reach the proxy host's loopback callback (`127.0.0.1`, normally port 10101, with 34567–34570 alternatives). `--no-browser` prints the URL; it does not move the callback to another host. A JWT file may contain a raw JWT or an object with `jwtToken`, `jwt`, or `refresh`. Never put the token in a command line, URL, config example, issue or log. Protect the input and the configured credential store like passwords. The durable JWT is stored as `refresh_token`; `access_token` is short-lived (30 minutes, renewal lead 5 minutes). A rejected grant requires a new login.

The management panel uses the authenticated v8 OAuth URL and status endpoints with `provider=deveco`, or `POST /v8/management/deveco-login` with a `jwt` field. Use HTTPS or a trusted local connection only. The latter does not accept the product agreement on your behalf.

## Requests

Start the proxy normally after login. Set `CPA_KEY` to a proxy client key, **not** the Huawei JWT. Choose `MODEL` from the account's actual published models; there is no shared fallback model list. Where other providers expose the same IDs, configure an OAuth alias or credential prefix to select this provider explicitly.

```sh
API=http://127.0.0.1:8317/v1
curl -sS -H "Authorization: Bearer $CPA_KEY" "$API/models"
# Set MODEL to a DevEco route from the result before running the following calls.
curl -N -H "Authorization: Bearer $CPA_KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"$MODEL\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"Hello\"}]}" "$API/chat/completions"
curl -sS -H "Authorization: Bearer $CPA_KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"$MODEL\",\"input\":\"Hello\"}" "$API/responses"
curl -sS -H "x-api-key: $CPA_KEY" -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \
  -d "{\"model\":\"$MODEL\",\"max_tokens\":32,\"messages\":[{\"role\":\"user\",\"content\":\"Hello\"}]}" "$API/messages"
```

| Capability | Contract |
| --- | --- |
| Models | `/codeGenie/modelConfig` at sign-in and renewal. Blacklisted and duplicate entries are removed. Failed renewal discovery retains the previous catalog; a successful empty list removes routes. |
| Generation | Chat Completions, Responses and Messages translate to CodeGenie JSON or SSE chat. Tool calls, input modalities and thinking levels depend on the selected model. Send conversation history for subsequent turns. |
| Usage | Generation usage comes from the response. It is not a balance estimate. |
| Quota | `GET /v8/management/deveco-quota?auth_index=<index>` with the management key. Reads credits or, only if the wallet is disabled/unimplemented, enabled hourly, weekly and monthly token windows. Missing readings are errors, not zero or unlimited. No chat is sent. |
| Scheduling | Session limits become account-level 429s. Explicit temporary suspension is a 403 with a Beijing-time recovery deadline (up to 60 days; 24 hours if unspecified, 10 minutes if already past). Keep cooldown enabled. Do not repeatedly retry a suspended account. |

## Protocol provenance and verification scope

Ported from the user-supplied `packages/deveco` in `magpie/plugins` at `6d00135f5be57d7df778be40f5f15b434650baae`, `@magpie-community/opencode-deveco-auth` 0.1.11. `index.mjs` and `index.test.mjs` document the `0.3.1-stable` client, `appid=1008`, `cn.devecostudio.huawei.com` authentication, catalog, queue, chat and quota contracts. No original client process or plugin is required. Local fixtures exercise the protocol; actual Huawei login, plan availability, billing, long-running renewal, live rate limits and suspension recovery require separate account-authorized validation. No account-specific model IDs or prices are assumed.

## Reference license

```text
MIT License

Copyright (c) 2026 magpie-community contributors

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
```
