# Xiaohuanxiong sign-in

## 2026-12-26 protocol evidence

CLIProxyAPI baseline `b9c631c16`, bundled frontend checkout `143024a5`,
local OFM (`dsh-our-free-model`) `781ecae3`. The reference channel pack is
MIT licensed (see its LICENSE and NOTICE.md). This is an independent
implementation of the WeChat sign-in protocol.

- OFM's `vendor/channel-pack/src/raccoon-oauth.ts` defines the 16-byte
  random code, the WeChat URL and the poll request. `raccoon-product.ts`
  identifies the web API origin and authentication prefix.
- `raccoon.ts` and `raccoon-login-page.ts` specify the two-second interval,
  five-minute deadline, scanned state and QR replacement after cancellation.
  The packaged `packages/standalone/channels/business.mjs` uses the same flow.
- CLIProxyAPI already has a protected management panel and a session store.
  Use the v8 OAuth start, status and cancellation routes. Render the QR
  locally in the panel and keep upstream tokens on the server. Preserve
  credential storage, refresh, the legacy v0 entry point and other providers.
  No SMS, reward claims or inference changes are part of this update.

## Management contract

Start with `GET /v8/management/oauth/auth-url?provider=xiaohuanxiong`.
The response includes `flow: "qrcode"`, a session state, an expiring scan URL
and `expires_in` in seconds. Encode the URL directly as a QR code. Treat it
as sensitive and never submit it to an external QR service.

While `GET /v8/management/oauth/status?state=...` returns `wait`, use the
latest URL and `qr_status` (`pending`, `logging` or `refreshed`). A canceled
scan replaces the URL within the same session. Explicit management cancellation
ends the session. Only a successful upstream result with a usable access token
may enter the shared credential commit path. No callback submission is needed.

## Verification

A fresh unauthenticated poll against the upstream returned HTTP 200,
business code zero and pending status. No live account was authorized.
Local tests exercise replacement codes, timeouts, explicit cancellation,
callback rejection and saving a simulated grant. The production frontend
was exercised in Chrome against simulated v8 responses for scanning,
code rotation and completion. Deploy the v8 server and matching panel together.
