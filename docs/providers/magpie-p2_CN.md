# Magpie P2：账号与动态目录

P2 延用 [P1 的本地包、摘要和信任组](magpie-p1_CN.md)。默认仍是静态发现。**不能从远端仓库安装；仅有账号授权不允许推理**。账号目录供 SDK 和管理端检查，只有另行配置 [P3 执行授权](magpie-p3_CN.md) 的模型才进入 `/v1/models` 和调度池。Home、`cpa_no_bun` 和未获得账号授权的实例不可用。

## 部署者授权

只改 `CLIPROXY_BUN_POLICY` 指向的本机策略。在 P1 的 `instances.<id>` 下增加以下字段，再重载对应配置或重启：

```yaml
accounts: true
origins: []
```

`accounts` 授权包处理其映射下的账号，包括重新登录、导入、刷新和查询模型。`origins` 为空时仍可本地录入、校验和使用不联网的钩子。需要访问上游时按已审核版本逐个列出精确的 `https://域名[:端口]`，不带路径、通配符或结尾斜杠；HTTP 只接受显式的数字回环地址。同源重定向最多五次，跨源重定向不转发。网络请求由 Go 按宿主代理配置发送，响应体上限 700 KiB，单个控制帧上限 1 MiB。不要授权管理端、内网控制面或云元数据服务。

**Bun 不是沙箱。** 只运行受信包；按信任组隔离，另外限制进程网络、磁盘和资源权限。插件私有回环监听、任意子进程、系统浏览器启动不是受支持的登录通道。远程机器请选粘贴凭据、设备码或插件声明的其他可用方式，不要把管理回调地址替换为插件监听器。仅发现方法不代表某个外部服务已经端到端通过验证。

## 管理 API

所有路径相对 `/v8/management/plugins/:id`，沿用管理认证。`:id` 是逻辑插件 ID，例如单 Provider 的 `js-zen`，或多 Provider 的 `js-mm.minimax-code`，不是 `magpie-cn`。多个子 Provider 的会话和凭据互不通用。POST 使用 `Content-Type: application/json`，不要在路径、查询串或日志中传递密钥、令牌和验证码。

| 方法、后缀 | 语义 |
|---|---|
| `GET /login-methods` | `provider`、`methods`、`import` 和 `single`。方法下标从 0 开始，`keyless` 不需单独输入 Key，`keyAsked` 表示方法自己的密码提示。 |
| `POST /login-sessions` | `{"method":0}`；按方法附带 `key`、`inputs`。只有明确重新授权才传已有账号 `target`。 |
| `GET /login-sessions/:state` | 只读状态，不重复发短信或兑换。 |
| `POST /login-sessions/:state/continue` | 传上一步 `sequence` 和 `inputs`、`key` 或 `code`。例如 `{"sequence":1,"inputs":{"region":"cn"}}`。 |
| `DELETE /login-sessions/:state` | 取消未完成会话。 |
| `POST /import` | `{"texts":["…"]}`，最多 64 条输入。`results` 按插件返回顺序逐项给出 `auth_id` 或 `error`，不保证与输入行一一对应。 |
| `POST /models/refresh` | 复用已有插件目录刷新，不强制续期。`registered_models` 统计推理注册，不包含仅供查看的目录。 |
| `GET /accounts/:authID/models` | 读取该账号已确认的模型 ID。`200` 和空数组表示明确为空；无有效目录返回 `404`。 |

会话按管理密钥和客户端 IP、逻辑插件、进程、目标账号及凭据版本绑定，最长 10 分钟。`prompt` 按 `prompts` 作答；`code` 根据 `url` 和 `instructions` 完成操作并提交验证码；`wait` 只轮询，宿主执行一次自动回调。`complete` 的 `auth_id` 才表示已入库；`failed`、取消、过期、进程重启或请求失败后从头开始。不要跳过插件的风险、区域或人工确认提示。重复登录不会覆盖旧账号，冲突返回 `409`。不要自动重试登录和导入请求。

## SDK 与恢复

`service.MagpieAccounts()` 提供 `Methods(ctx, id)`、`Start(ctx, owner, id, cliproxy.MagpieLoginInput{...})`、`Continue(ctx, owner, id, state, cliproxy.MagpieLoginAnswer{...})`、`Poll(owner, id, state)`、`Cancel(owner, id, state)` 和 `Import(ctx, id, texts)`。`owner` 必须由 SDK 嵌入方根据已认证的主体提供，不能信任表单自报的身份。用 `cliproxy.MagpieAccountErrorCode(err)` 取公开错误分类。调用 `service.RefreshPluginModels(ctx, id)` 后通过 `service.MagpieAccountModels(authID)` 读取最近的权威结果；失败或明确标记为回退的目录不会覆盖同版本的有效结果。

凭据只写入 CPA 当前 Store，原始 JS 字段位于私有 `magpie.auth` 中。与其他凭据一样保护文件、备份和 Store 访问权限；这不是加密格式。禁用插件不会删档。恢复时须保持包名、逻辑 ID、JS 和 CPA Provider 映射一致。`auth.same` 只能比较同一逻辑 Provider 的候选，不能依靠更换后的不透明令牌推断原账号。

只有显式提供 `auth.refresh` 的 OAuth 授权进入续期流程。`keepAlive: false` 禁用后台续期。`rotating: true` 会在交换前持久化待确认版本；结果未知或保存失败时，即使重启也不重放可能用过的旧令牌。确认上游状态后通过 `target` 重新授权；无法验证同一身份时手工处理旧账号，勿清除待确认标记后强制重试。单个 Manager 内会合并并发续期，不承诺多进程分布式互斥，不能让多个实例同时消费同一轮换凭据。
