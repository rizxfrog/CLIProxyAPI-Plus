# Magpie P3：为本地插件开放推理

先完成 [P1 的本地包固定与信任组](magpie-p1_CN.md) 和 [P2 的账号授权](magpie-p2_CN.md)。**本机 `CLIPROXY_BUN_POLICY` 之外的配置不能开启推理**。只配置 `accounts: true` 不会发布推理模型。插件是受信本地代码，网络授权约束的是宿主管理的请求，不是 Bun 沙箱。不要运行未经审查的包；不要把账号、代理密码或管理密钥放进 `options` 或 URL。

## 部署与调用

在本机策略 `instances.<实例 ID>` 下保留原有包、版本、SHA-256、映射、信任组和选项，增加如下字段。例中假设已审查包导出 `multi`，映射为 `magpie-multi`，其上游为 `https://api.example.org`。**按实际模型 ID、操作和完整 URL 替换示例**。不要复制到 `config.yaml`。

```yaml
accounts: true
origins: [https://api.example.org]
execution:
  multi:
    models:
      chat-model: openai
      responses-model: openai-response
      messages-model: claude
    targets:
      - https://api.example.org/v1/chat/completions
      - https://api.example.org/v1/responses
      - https://api.example.org/v1/messages
    controls: [https://api.example.org/v1/models]
    writeback: false
```

- `models` 的键是原生模型 ID，不加公开前缀和推理后缀。只开放本机清单与该账号有效 `provider.models` 目录的交集。目录声明 `@ai-sdk/openai-compatible`、`@ai-sdk/openai`、`@ai-sdk/anthropic` 时必须分别匹配上面的三种协议。未知 SDK 或协议冲突不注册。静态目录本身不是调用权限。
- `targets` 是允许承载业务 JSON 的精确 POST 地址。每个目标必须属于 `origins`，使用 HTTPS；仅数字回环地址可用 HTTP。`controls` 是加载器所需的只读 GET/HEAD 地址，不能与业务路径重叠。查询串也是匹配的一部分。禁止通配、跨源跟随、用户名密码和跳转到未批准的端点。审批前核对加载器实际使用的路径，不能只看 `baseURL`。
- 对 DevEco，流式与非流式路径不同，需分别批准。若允许释放排队任务，还应在 `controls` 列出同源 `/sse/codeGenie/exitSessionQueue` 的完整地址（不带查询串）。只有宿主能使用原任务信息合成清理 POST；该项不授予插件通用写入权限。
- `writeback` 默认关闭。开启后，仅允许同一非轮换 OAuth 账号在有效请求期间更新一次 `access` 与 `expires`，由宿主检查版本并持久化。不能更换身份、刷新令牌、API Key 或改写其他字段。轮换账号走 P2 续期，不在推理内交换。

更新策略后重新加载实例或重启服务。通过 v8 登录后调用 `POST /v8/management/plugins/<逻辑插件 ID>/models/refresh`，再用**客户端 API Key** 查询 `GET /v1/models`。管理端可见的目录可能更大。按公开 ID 调用，例如：

```sh
curl "$CPA_URL/v1/chat/completions" \
  -H "Authorization: Bearer $CPA_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"magpie-multi/chat-model","messages":[{"role":"user","content":"hello"}],"stream":true}'
```

Responses 使用 `/v1/responses`，Messages 使用 `/v1/messages`。客户端协议与模型协议不同时，只有宿主具备对应方向的请求和响应翻译器才能调用。工具声明、调用增量和工具结果是模型协议数据；CLIProxyAPI 不执行插件工具。仅在有下一轮请求时由客户端提交工具结果。

## 故障与边界

- 只支持已验证的未签名 JSON 路径。每次执行允许一次业务 POST；同源 307/308 只转发已定稿的字节。插件完成改写后才应用 CPA 的 `payload` 规则，控制请求不应用。拒绝签名、预压缩、任意 HTTP、未实现的计数、透传和特殊媒体协议。不要把代理当作插件商店、MCP 或命令执行环境。
- 上传为有界缓冲，单次最多 8 MiB。每个进程最多同时执行 16 次推理；每次最多 4 个并发子请求、累计 64 个。双向传输按 32 KiB 分片，单流窗口 4 帧。流缺少协议终态、业务错误或 IPC 中断不是成功。发生未知计费结果时不要手动盲重试。
- 响应 `usage` 走原有用量统计。声明 `auth.usage` 的账号可查询只读额度；未知值不表示余额为零，不能通过重置本地状态恢复上游额度。额度查询不触发推理或解除冷却。
- 禁用账号、删除授权或停用实例可撤回路由；明确空目录撤回该账号的模型，临时发现失败不提升静态回退为权限。Home、`cpa_no_bun`、缺少授权及没有可用加载器的实例不走该路径。
- 回归使用固定本地原包、回环 HTTP 或内存上游；不代表对供应商线上服务、全部插件版本或全部平台的认证。远端安装和通用管理表单不属于 P3。
