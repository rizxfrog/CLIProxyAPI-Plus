# Loomy (讯飞 Loomy) Provider — 协议契约与集成证据

Provider key: `loomy`
状态: 协议已恢复（source-confirmed，来源为本地提供的参考实现与客户端常量）；实现见
`internal/auth/loomy`、`sdk/auth/loomy.go`、`internal/runtime/executor/loomy_executor.go`。
Live coverage is recorded per update below. Login was not exercised in the inference checks.

## 2027-01-01 Loomy protocol update

- Baselines: CPA `ce81017ba`, panel `8b3f6473`, local Magpie `packages/loomy` 0.1.27 at `6d00135f5be57d7df778be40f5f15b434650baae` (MIT, notice below). Source-confirmed in `index.mjs`: `parseLoomyEntry`, `catalogModel`, `bodyCapRefusal`, `deniedStatus`, `loomyVideoBody`, image forwarding and the usage/check-in handlers. The WeChat flow comes from CPA's existing client, not Magpie. No new live upstream verification. Earlier observations below are historical.
- Only use authorized accounts. Unofficial use can lead to restrictions; generation may spend points. No synthetic desktop device or activity headers. Use the protected [v8 management endpoints](../management-api-v8.md) over a trusted connection. Treat auth files, including exported files, as secrets.
- Import a session or account JSON from the login page. Check each result: one invalid entry need not invalidate the batch. A session fingerprint identifies an import, not an unverified user ID. A new session can create another record.
- `POST /v1/images/generations` accepts a discovered image model and a prompt. Image edits and streaming image generation are unsupported. Video uses `POST /openai/v1/videos`, then `GET /openai/v1/videos/{id}` and `GET /openai/v1/videos/{id}/content` with the returned ID. The unprefixed `/v1/videos` route is not this API. Use a discovered video model, one optional first frame and 4–15 seconds. Fast/Mini/Flash are limited to 720p.
- A gateway 401/403 without a recognized session failure is not proof of expiry. Preserve explicit account restrictions, insufficient points and rate limits. For oversized chat bodies, classify the gateway's ambiguous upgrade message as 413 only near the measured 3 MiB boundary. Reduce history and tool schemas instead of switching credentials.

## 2026-12-25 OFM inference worksheet

- Baseline CLIProxyAPI `025d48523`, local `dsh-our-free-model` `781ecae3`
  (MIT, see `vendor/channel-pack/NOTICE.md`, `LICENSE` and
  `src/loomy-magpie-license.txt`). Independent Go implementation of the wire contract.
- Source evidence under `vendor/channel-pack/src/` includes `loomy-adapter.ts`
  (stream, body, legacy image parts, error codes), `loomy.ts` (chat headers),
  `openai-compat.ts` (messages) and `loomy-auth.ts` (session probe).
- OFM accepted a session past the locally estimated date on a live
  `GLM-5.3-Flash` call. CLIProxyAPI derives that date in `sdk/auth/loomy.go`,
  and `sdk/cliproxy/auth/scheduler.go` blocks expired tokens before dispatch.
  Regression tests cover scheduling, both downstream modes and payload precedence.
- Retain existing login, model catalogue, points accounting, retry policy and
  canonical thinking pipeline. Never replay explicit restrictions or rate limits.

Live verification used the SDK manager with one isolated credential and retries
disabled. For each downstream mode, one read-only probe and one chat call returned
HTTP 200. Both produced the requested text, a stop reason and usage via upstream
SSE. No login, account rotation, persistent credential changes or service restart
were involved. Tool and legacy image behavior was verified offline.

## 2026-12-24 inference update

Source-confirmed against the local Loomy2api reference at `a07287f` (MIT,
2026 loomy2api contributors) with CLIProxyAPI `306d530cb`. Existing untracked
frontend and OpenIDEA files are unrelated. The implementation is independent.

- `loomy2api/upstream.py:build_model_headers` and `server.py:Handler._chat`
  document W3C tracing, optional chat attribution and native JSON responses.
  The gateway's live requirements and risk decisions remain unverified.
- Keep existing CLIProxyAPI session acquisition, account identity, point reads
  and scheduler. Do not invent a desktop version, device ID or user activity.
- The executor recognizes both HTTP and in-band failures. A forbidden response,
  explicit account restriction or rate limit stops replay of the current request.
  A points rejection remains a separate credential-scoped error.

## 0. 快照 (Snapshot)

| 项 | 值 |
| --- | --- |
| CLIProxyAPI commit | `db5587a6`（基线；工作区另有未跟踪的 `frontend/`，与本改动无关） |
| 参考实现 | `/home/van/github/deepseek-ai/dsh-our-free-model/vendor/channel-pack/src/loomy*.ts` |
| 上游出处 | `dsh-codearts-auth`（gitee `iJetLi/deepseek-harness-codearts`），提交 `345f0a07`，MIT |
| 检查日期 | 2026-10-20 |
| 参考文件摘要 (sha256) | `loomy.ts` `4b27d3f9…3269`；`loomy-auth.ts` `4397dc7e…fd44`；`loomy-oauth.ts` `f8acff0f…36d2`；`loomy-sign.ts` `b72480b0…389e`；`loomy-adapter.ts` `92a5c025…fdb`；`loomy-product.ts` `6e89ad62…bddf`；`loomy-credits.ts` `fd820350…9756`；`loomy-wechat.ts` `4087e60c…1f1f`；`loomy-wechat-login.ts` `f05f9324…6f4f` |
| 客户端逆向样本 | `Loomy-0.9.39-win`（Electron，`resources/app.asar` 解包），检查日期 2026-11-06 |

来源标注约定：**source-confirmed** = 参考实现或客户端常量中明确的代码；**runtime-confirmed** =
参考实现记录的实机抓包结论；**inferred** = 由相邻证据推断；**unknown** = 未取得。

## 1. 来源与许可 (Provenance)

- 参考实现为 MIT（`vendor/channel-pack/LICENSE`，与上游一致）。本次**未复制**其代码：
  仅按协议契约在 Go 中重新实现，保留错误语义与常量来源注释。
- 本仓库同类先例：`xiaohuanxiong`（HTTPS 常量 + 管理端登录 + 只读额度）、
  `lobsterai-server`（托管网关 + 单 wire format + 额度/冷却分离）。

## 2. Provider 身份

- 稳定 key: `loomy`（与 wire format 分离；不伪装成 `openai`/`codex`）。
- 业务/推理：`https://loomyad.xunfei.cn/api/v1`（**source-confirmed**，`loomy.ts` `LOOMY_API_BASE`）。
- 账号：`https://account.xfinfr.com`（**source-confirmed**，`LOOMY_ACCOUNT_BASE`）。
- 推理 wire format：OpenAI Chat Completions + 标准 SSE（**source-confirmed**，
  `loomy.ts` 模块头明确「标准 OpenAI 兼容 + 标准 SSE，无加密、无信封」）。

## 3. 授权 (Authorization) — 手机短信验证码（主）/ 微信扫码

### 3.1 短信验证码（本实现的主路径）

```
POST {accountBase}/login/phone/sendMsgCode  {base, param:{ccode:"86", phone, expire:300}}   → data.msgid
POST {accountBase}/login/phone/checkCode    {base, param:{ccode:"86", phone, mcode, msgid, expire:1209600}}
                                                                                            → data.{session, userid}
```

- `expire: 1209600` = 14 天，是向服务端**声明**的有效期；响应**不含**到期时间戳，
  故 `expired` 由本地按登录时刻 + 14 天推算（**source-confirmed**，`loomy-oauth.ts`）。
- `base` 信封固定字段：`appid: GM3LOOMY`、`modelid: Web`、`version: 1.0.0`、`devid: web`、
  `ua: Loomy|Desktop|Electron|macOS`（Windows 上也是这个值，照抄）、`traceid`（32 位 hex）
  （**source-confirmed**，`buildLoomyAccountBody`）。
- 认证是 **HMAC-SHA1 签名**，头为 `Authorization: account {ak}:{sig}`，不是 Bearer。
  AccessKey ID/Secret 随客户端分发（`loomy-product.ts`），泄露不涉及用户数据
  （**source-confirmed**，`loomy-product.ts` 模块头）。

### 3.2 微信扫码（管理面板）

```
GET open.weixin.qq.com/connect/qrconnect?appid=…&redirect_uri=<官方地址>&…   → HTML 内嵌二维码 uuid
GET open.weixin.qq.com/connect/qrcode/<uuid>                                → 二维码图片（实测 JPEG）
GET long.open.weixin.qq.com/connect/l/qrconnect?uuid=<uuid>&last=<prev>     → 长轮询状态机
POST {accountBase}/login/thirdAccount/bind/auth      {tcode:{code}, type:"wx"} → {bind, rcode, nickname, headpic}
POST {accountBase}/login/thirdAccount/bind/skip      {rcode, expire}          → {session, userid}   (bind=1)
POST {accountBase}/login/thirdAccount/bind/sendMsg   {rcode, phone, ccode, expire} → {msgid}        (bind=0)
POST {accountBase}/login/thirdAccount/bind/checkCode {rcode, mcode, msgid, expire} → {session,userid,phone}
```

状态机（依据授权页内嵌 JS 的 `switch(window.wx_errcode)`，**source-confirmed**）：

| errcode | 含义 | 动作 |
| --- | --- | --- |
| 408 | 待扫码 | 继续轮询 |
| 404 | 已扫码待确认 | 继续轮询 |
| 405 | **已确认**，`wx_code` 在该帧 | 用 code 换 rcode |
| 403 | 用户取消 | 终止 |
| 402 | 二维码失效 | 重新取 uuid |

`redirect_uri` 必须是官方地址 `https://loomy.xunfei.cn/oauth/wechat/callback`（微信校验域名白名单）；
该页实测 404 且**不需要可达**，code 来自长轮询（**runtime-confirmed**，参考实现）。

管理面板通过受保护的 `POST /v8/management/loomy-wechat` 发起扫码、轮询、绑定手机号或取消。CLI 继续使用短信登录。

## 4. 刷新 (Refresh) — 不存在

- **没有 refresh 端点**（**source-confirmed**，`loomy.ts` 模块头明确「没有 refresh 端点」）。
- 实现口径：`LoomyExecutor.Refresh` 只用一次最廉价的只读请求探测存活
  （只读积分查询，不签到、不消耗推理积分）。
- 收到业务码 `100002` 或 `020002` → 返回 `401 unauthorized`，让管理器停止选号（而非每次冷却后重试）；
  传输失败**不**判死，原样上抛（网络抖动不该让用户重新登录）。
- `RefreshLead()` 返回 `nil`：探活无法推进固定窗口，注册 lead 会让自动刷新循环每轮立即到期
  反复探活。仅当 Loomy 的 `expired` 等于 `timestamp` 加 14 天（精确到秒）时，按本地估算处理。
  估算时间到达后，每次聊天前只读探活一次。探活失败会返回错误，不会改写凭据或继续聊天。
  独立指定的过期时间、JWT 的 `exp` 和已被拒绝的令牌仍由 SDK 校验。

## 5. 推理 (Inference)

### 5.1 端点与凭据头（**source-confirmed**，两套头必须记住）

| 端点 | 必需头 |
| --- | --- |
| `POST /chat/completions` | `Authorization: Bearer <session>`；官方客户端**同时**发 `token: <session>` |
| `GET /models`、`/points/*`、`/onboarding/*` | **仅**小写 `token: <session>`（带 Bearer 会回 `100002 缺少 token`） |

本实现：chat 同时发两个头（与客户端一致，且对上游将来改判据更稳）；业务读只发 `token`。

### 5.2 流式

- 默认上游使用 `stream: true`、`Accept: text/event-stream` 和 `Content-Type: application/json;charset=utf-8`。
  非流式调用由执行器聚合。保留 JSON 响应兼容，用户 payload 规则最后应用。
- 默认发送模型、消息和流式开关，按需发送 `max_tokens`、`temperature`、`stop`、
  模型支持的 `reasoning_effort` 和函数工具。显式传入的追踪与会话归因仍可通过请求头传递。
- 仅旧款 `deepseek-v4-flash` 和 `deepseek-v4-flash-0731` 将内嵌图片转为文本标签。
- 错误可能出现在 HTTP 200 内：裸信封 `{code, desc}` 或 `data:` 帧含 `error`。
  两者都按失败处理，避免「静默空回答」。

### 5.3 思考档位

- 远端 `reasoning_efforts`（实测 8 个 chat 模型一致：`none/low/medium/high/xhigh`），
  请求字段 `reasoning_effort`（**source-confirmed**，`loomy-adapter.ts`）。
- 上游对未知字段**静默忽略**（三种字段名都返回 200），故字段名依据是远端自己的命名。
- 默认档：参考实现有意选 `high`（远端声明 `low`）；本仓库**不**在协议层覆盖默认档，
  由 canonical thinking 管线决定，模型目录声明完整档位集合，`none` 标记为可关闭。

## 6. 模型 (Models)

- 目录来源：`GET {apiBase}/models`。区分 `chat`、`image`、`video`。图片输入能力不等于生图能力。兼容顶层 `input_modalities`、`max_output_tokens` 和嵌套能力。
- 字段映射：`name` → 展示名；`context_length` → 上下文；`reasoning_efforts` → 档位；
  `capabilities.reasoning` → 是否声明推理；`capabilities.input_modalities` 含 `image` → 视觉。
- 兜底目录：`internal/registry/models/models.json` 的 `loomy` 分节（2026-09-26 实测 chat 切片的重新生成版，当前 6 条）。
  临时拉取失败不能当作上游成功返回空目录。
- 已知分歧：`spark-x` 远端声明 1048576，Loomy 客户端本地表强制 262144；兜底表**采信远端**，
  并在描述中记录该分歧。

### 6.1 客户端逆向证据（Loomy-0.9.39-win，2026-11-06）

解包 `resources/app.asar` 还原了客户端取模型列表的调用链（**source-confirmed**，客户端代码）：

- 端点与鉴权印证 §5.1：`GET {baseURL}/models`，头**仅**小写 `token: <session>`
  （`authMode:'token'`，不发 Bearer），另带 `Accept/Content-Type: application/json`，
  10s 超时（`electron/model-service.js` `fetchModelsFromProvider`）。
- `baseURL` 不是模板常量：运行时由 `pointsConfig.baseUrl` 强制覆写 provider `imodel`
  （`electron/bundled-resources.js`），非 `/api/v1` 结尾则追加——即模型列表与积分接口
  共用同一 baseUrl 解析链；生产值 `https://loomyad.xunfei.cn/api/v1`（见 §7.1），
  `opencode-home-template/opencode.json` 里的 `ossptest…/api/v1` 只是被覆盖的测试默认值。
- 刷新链：renderer `window.electronAPI.refreshSessionModels()` → IPC
  `opencode:config:refreshSessionModels` → `syncSessionAuthProviderModels`，只对
  `useSessionAuth:true` 的主 provider 拉取，anthropic companion 由主 provider 派生。
- 响应为 OpenAI 兼容 `{data:[…]}`；客户端消费字段：`id`/`name`、`protocol`
  （按 openai/anthropic 分桶路由）、`is_default_model`/`is_default_small_model`
  （服务端指定默认主/小模型，本仓库未消费）、`context_length`、`input_token_limit`、
  `capabilities.input_modalities`/`output_modalities`/`function_calling`、`reasoning`、
  `tool_call`、`attachment`。
- **与 §6 的差异**：客户端**不按 `type === "chat"` 过滤**，而是按 `protocol` 分桶；
  `type` 过滤是参考实现（dsh channel pack）的口径。两者对 5 个带图片输入的 chat 模型
  结论一致（都不按输入模态过滤）。
- 失败兜底：HTTP 404/500 时按 host 匹配内置 fallback 表（星火等不支持 `/models` 的
  供应商），不视为致命——与本仓库「远端拉取失败保留兜底目录」的策略同构。
- 可执行验证脚本：`docs/scripts/loomy_models.py`（模型列表 + §7.1 额度读取）。

## 7. 额度 (Quota) — 三个独立职责

| 职责 | 本实现的来源 | 说明 |
| --- | --- | --- |
| 用量统计 | 共享 `ExecutorUsageReporter` + SSE usage | 与其它 provider 一致 |
| 额度观测 | `GET /points/records?…`（只读） | 两个池分别返回：`permanent`、`daily`；读接口不返回的每日窗口字段（`daily_quota`/`daily_consumed`/`daily_cycle_date`）**缺省**，未知与 0 严格区分 |
| 调度/冷却 | 上游 402/`积分不足` → `402 + credentialScoped` | 冷却凭据而非单个模型；本地 `POST /quota/reset` 只清路由状态，不清上游积分 |

- 默认查询 `/api/v2/points/records?pageNo=1&pageSize=1&direction=debit&granularity=chat`，使用 `dailyLimitPoints` 和 `dailyRemainingPoints` 计算消耗。余额缺省不当作零，无上限不绘制进度。每日窗口于北京时间次日零点重置。
- 登录和查询均不再调用 `first-login`。如需签到，在对应账号上单独设置同一账号的 `loomy_web_session` Cookie 值，再手动签到。网页会话和推理凭据不能互换。签到结果仅确认当天已领取，不代表本次新增积分。网页会话过期后单独更新，不必重登客户端。

### 7.1 客户端逆向证据（Loomy-0.9.39-win，2026-11-06）

解包 `resources/app.asar`（Electron 壳，业务逻辑全在 JS）逐层还原了积分详情页取额度的调用链，
与 §4/§7 的口径相互印证（**source-confirmed**，客户端代码）：

- 取额度接口即本实现探活/额度观测所用的同一端点：
  `GET {pointsBase}/api/v1/points/records?pageNo=1&pageSize=1&recordType=all`，
  头**仅**小写 `token: <session>`（`electron/points-service.js` `queryRecords` →
  `request()`；渲染层 `o9()` 用 `pageSize=1` 的流水查询同时取余额）。
- 原始响应字段（非本仓库归一化后的名字）：`data.balance` = 永久/长期积分（客户端强制
  `Number.isFinite`，缺失即报错），`data.dailyBalance` = 每日赠送积分；另有
  `dailyLimitPoints`/`dailyConsumedPoints`/`dailyRemainingPoints`（个人）与 `teamDaily*`
  （团队）被客户端以「可空」方式解析（非有限值即丢弃）。故静态证据只能证明读接口
  **可能**返回每日窗口字段，不能证明必然出现——§7「缺省即未知」的口径保持不变。
  客户端把首条响应缓存到 localStorage `loomy-points-summary`。
- 业务码语义印证 §4：`code !== '000000'` 为失败，`100002` = 未登录/登录失效
  （客户端触发 re-login 后重试）。
- 生产 base URL 证据：`resources/.env.prod` 为 `LOOMYENC1:` 前缀的 AES-256-GCM 密文
  （口令硬编码于 `electron/utils/env-file-crypto.js`，客户端自述仅为混淆），解密得
  `LOOMY_POINTS_BASE_URL=https://loomyad.xunfei.cn`，与 §2 `LOOMY_API_BASE` 一致；
  安装包内默认值 `points-config.js` 指向测试环境 `ossptest.voicecloud.cn/loomy/integration`。
- 其余积分端点（同 base、同 `token` 头）：`/api/v2/points/records`（`direction=debit|credit`、
  `granularity=msg`，消耗/获得标签页）、`/api/v1/team-points/balance`（`currentBalance`）、
  `/api/v2/team-points/records`、`/api/v1/points/by-chat?chatId=`、`/api/v1/points/by-turn`、
  `/api/v1/points/first-login`、`/api/v1/points/redemption-codes/redeem`、
  `/api/v1/points/activation`、`/api/v1/pet-work(/rewards)`、`/api/v1/invitation-codes`、
  `/api/v1/user/identity`。客户端调用链：renderer `window.electronAPI.points.*` →
  IPC `points:query-records` 等（`electron/ipc/account-business-ipc.js`）→ `PointsService`。

## 8. 注册清单 (Registration checklist)

| 项 | 位置 | 状态 |
| --- | --- | --- |
| Provider key | `internal/constant/constant.go`（`Loomy`） | 已实现 |
| 协议客户端 | `internal/auth/loomy/{loomy,sign,login,token}.go` | 已实现 |
| SDK 认证器 | `sdk/auth/loomy.go` + `service_auth.go` + `internal/cmd/auth_manager.go` | 已实现 |
| CLI 入口 | `--loomy-login`（`cmd/server/main.go`、`internal/cmd/loomy_login.go`） | 已实现 |
| 管理端登录 | `POST /v8/management/loomy-sms-code`、`POST /v8/management/loomy-login`（v0 同路径） | 已实现 |
| 管理端额度 | `GET /v8/management/loomy-quota`（v0 同路径） | 已实现 |
| 管理端 auth-url 提示 | `StartOAuthV8` 对 `provider=loomy` 返回 SMS 指引 | 已实现 |
| 凭据合成 | `internal/watcher/synthesizer/file.go`（`base_url`、`access_token`、OAuth kind） | 已实现 |
| 执行器 | `internal/runtime/executor/loomy_executor.go`（完整 `ProviderExecutor`） | 已实现 |
| 执行器绑定 | `sdk/cliproxy/service_executors.go` | 已实现 |
| 模型注册 | `sdk/cliproxy/service_models.go` + `internal/registry/model_definitions.go`（共享目录 `loomy` 分节） | 已实现 |
| 目录探活/刷新 | `sdk/cliproxy/loomy_models.go` + `service_lifecycle.go` | 已实现 |
| 管理端模型目录 | `internal/api/handlers/management/provider_models.go` | 已实现 |
| 翻译器 | 复用既有 OpenAI 翻译器（无新增） | 不适用 |
| 思考管线 | 复用 canonical 管线 + 模型 `thinking.levels` | 不适用（无新 applier） |
| 外部前端 UI | `frontend/`（独立仓库 Cli-Proxy-API-Management-Center 的检出） | 已实现（登录卡片 + 额度卡），见 §9 |
| CLIProxyAPIHome | 未提供源码 | **未验证** |

## 9. 未实现 / 未验证

1. **管理面板 UI**：`frontend/` 为独立仓库，需单独发布。使用 OAuth 页登录或导入，额度卡片管理网页会话及签到。
2. **微信扫码入口**：仅管理面板，未验证真实扫码和绑定。
3. **TUI**：TUI 的登录页只支持 URL / 设备码流程（`qwen-web` 的表单登录同样不在其中），
   Loomy 沿用同一先例，未加入 TUI。
4. **live 验证**：已验证已有会话的探活和推理。未验证真实登录、额度统计和冷却恢复。
5. **Home 协调**：本地 CLIProxyAPIHome 依赖 CLIProxyAPI v7.2.83，当前 SDK 为 v8。
   尚未验证 Home 迁移到 v8 后的行为。

### Magpie notice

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

## 10. 验证命令与结果

已运行（2026-10-20）：

```bash
gofmt -w ./internal ./sdk ./cmd
go build -o /tmp/cpa-build-check ./cmd/server   # 通过
go test ./internal/auth/loomy/ ./sdk/auth/ ./internal/registry/ \
        ./internal/runtime/executor/ ./internal/api/handlers/management/ \
        ./internal/watcher/... ./sdk/cliproxy/...   # 全部通过
```

本地端到端（mock 上游 `127.0.0.1:18318`，真实 `cli-proxy-api` 进程）：

| 检查 | 结果 |
| --- | --- |
| `/v1/models` 经目录探活后只剩上游声明的模型 | 通过（`spark-x`） |
| OpenAI Chat 非流式 | 通过（`hello loomy`，usage 正确） |
| OpenAI Chat 流式 | 通过（增量帧 + `[DONE]`） |
| Anthropic `/v1/messages` 非流式 + 流式 | 通过（`content_block_*` / `message_delta` / `message_stop`，usage 正确） |
| chat 头上游实收 | `Authorization: Bearer <session>` + `token: <session>` |
| 业务读头上游实收 | 仅 `token: <session>` |
| HTTP 200 内嵌 `error` 帧 | 502 上报，非空回答 |
| HTTP 200 内嵌 `100002` | 401 `invalid_api_key`，凭据进入 `unauthorized` 冷却 |
| HTTP 200 内嵌 `积分不足` | 402，凭据级冷却，另一账号继续服务（failover 200） |
| 管理端 `loomy-quota` | 200，两池分列；读接口不返回的每日窗口字段**缺省**（`{permanent,daily,total}`） |
| 管理端 `loomy-sms-code` 无密钥 | 401（受管理鉴权保护） |

管理面板（`frontend/`，同一后端进程 + mock 上游）：

| 检查 | 结果 |
| --- | --- |
| `bun run build` | 通过（单文件 `dist/index.html`） |
| `bun test tests/loomyOAuthUi.test.ts tests/loomyQuota.test.ts` | 通过 |
| 登录页 Loomy 卡片 | 渲染标题/提示/手机号输入，无裸 i18n key |
| 发送验证码 | `POST /v8/management/loomy-sms-code` 发出，卡片转为验证码输入 + Resend |
| 提交验证码 | `POST /v8/management/loomy-login` 发出，状态变 `Authentication succeeded!` |
| 额度页 Loomy tab | 计数为 2；查询一张卡后渲染 `Total 19,992 / Permanent 15,000 / Daily 4,992`，不显示未返回的每日上限 |
| 读接口缺省每日窗口 | `daily_quota`/`daily_consumed` 不出现（mock 返回 `{permanent,daily,total}`） |

未运行全量 `go test ./...` 的结论：仓库存在**与本改动无关**的既有失败（基线 worktree 复现）：
`internal/client/codex/models` 的 `TestCodexClientModelsResponseAppliesMaxContextLengthOverride`、
`internal/util` 的 `TestInPlaceByteWritesAreReviewed`。
