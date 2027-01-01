# Magpie 常驻 Bun：P0 本地差异报告

**结论：受信本地包的标准 HTTP 路径值得继续做 P1；不能开放远程安装或处理真实账号。** 本次验证了同一个 CPA Host 的能力注册和回收，以及原包经 Bun 回调 Go 后的真实 HTTP 请求。只接入了可选的 Go 能力来源。Bun 进程、原包适配和模拟网络均由 `internal/magpie/` 的测试启动，没有 CLI、配置或管理面板入口。原生 `pluginhost.New()` 不会启动 Bun。

以上为 P0 阶段的结论。现有的本地加载入口、配置和限制见 [P1 宿主与注册](magpie-p1_CN.md)。

## 重放

在 CPA 仓库根目录执行。需要本机 Bun 和两个可信本地检出，不下载插件或执行安装脚本。不要将环境变量指向未经审查的目录。测试进程使用临时工作目录、合成凭据及回环 HTTP 服务，绝不需要真实账号。`--no-install` 和覆盖 `fetch` 不是进程沙箱。

```bash
export MAGPIE_PACKAGES="$HOME/github/magpie/plugins/packages"
export MAGPIE_HOST="$HOME/github/magpie/magpie/internal/plugin/host.js"
test -d "$MAGPIE_PACKAGES" && test -f "$MAGPIE_HOST" && command -v bun && \
  go test -count=1 -v -timeout 60s ./internal/magpie ./internal/pluginhost \
  -run 'Test(Original|AccountPayloadIsolation|PluginCancels|BackpressureCancellation|CapabilitySource)'
```

不设 `MAGPIE_PACKAGES` 时跳过外部原包；不设 `MAGPIE_HOST` 时不运行参考宿主。没有 Bun 的普通开发环境可以运行纯 Go Host 测试。**跳过不能算通过。** 重放时检查 `TestOriginalPackages` 输出的版本、摘要和五条参考宿主对照日志。显式使用 `-count=1`，避免进程外 JS 变更命中 Go 测试缓存。

本次环境：macOS arm64、Go 1.27.5、Bun 1.4.5。参考检出为 `magpie-community/plugins`（基线 `72295d4d`）和 Magpie（基线 `cf93be448`），均为本地源码，无插件源码随 CPA 分发。包摘要算法见 `packageDigest`：按相对路径遍历普通文件，累加路径、NUL、文件 SHA-256 小写十六进制与换行，再取 SHA-256。不是 npm tarball 的 integrity，也不保证执行期间源码不可变。

| 包 | 本地包 SHA-256 |
|---|---|
| zen-free 0.1.42 | `4cf94843fa3348051cd7edb03e72c0643e0f20ab6bb7cbf7e2af26f32fb01e8d` |
| loomy 0.1.27 | `1944f1a7706159452d531ef02dafc1d3a27447638ca268341a9d58f66c252566` |
| deveco 0.1.11 | `48f4c5cce43096ecc1feadfe714b9d2dc66eadcbf14c23d23b3a988f1807b6f4` |
| minimax 0.2.30 | `ddc89ce2c35e100c10034a36ddb3f3fceed0297c4ed8f948899fd3fae8174d85` |

## 实测与差异

`TestOriginalPackages` 将同一组脱敏请求分别交给 CPA 的 Bun worker 和原版 Magpie `host.js`。后者用 `init → load → fetch` 协议，使用 `load` 返回的 `baseURL`；预加载脚本仅把 fetch 目标转向同一套回环夹具。两侧均检查方法、路径、凭据、关键头、模型、特定业务字段和答复，不比较随机 ID 的值，也不声称逐字节一致。下表均为**本地夹具通过**，不是线上兼容认证。

| 原包 / ID | 验证结果 | 差异与限制 |
|---|---|---|
| Zen Free / `opencode-zen-free` | Chat 流、会话头、模型选择。另在 `TestOriginalCatalogLifecycle` 中由真实 Host 注册模型和执行器，Manager 取得的适配器完成非流式和流式请求，子请求走 `HostHTTPClient.DoStream` | 目录获取失败时识别 `magpie.fellBack`，保留上一轮；成功空目录清除模型。未验证真实工具对话、Responses 和多协议选择 |
| Loomy / `loomy` | `max` 折叠为 `high`，鉴权头和会话 token 到达 `/api/v1/chat/completions`；独立定稿试验让仅匹配 `high` 的规则覆盖为 `low` 并删除 `temperature` | 对同一非流式输入，原生 `LoomyChatBody` 请求上游流式，JS 保留 `stream=false`。未测短信、积分、媒体 |
| DevEco / `deveco` | 过期 JWT 触发续期，新 access 用于非流式 Chat，核对 Chat-Id、任务头及路径。原生 `DevEcoPayload` 对照模型和非流式字段 | 参考 Host 写入临时 auth 文件；CPA 独立调用 `auth.refresh` 后用 `Manager.Modify` 按 epoch 和旧值提交，拒绝重复提交。JWT 保留，不等于一次性 refresh token 轮换、崩溃恢复或持久化验证。未测浏览器登录、区域同意、队列清理 |
| MiniMax / `minimax-code`、`minimax-code-global` | `exports["./server"]` 发现两个工厂和无重复工具名称；两个 ID 用不同合成账号发送 Messages，核对会话头和协议头 | 未执行工具；未覆盖共享模块全局变量隔离和真实地区限制 |

## 故障与放行边界

- **宿主。** `TestCapabilitySource*` 使用原生加载夹具和外部来源，检查同名拒绝、准备失败保留获准旧代、重载后旧代失效、定向刷新、卸载、扫描失败时撤销、熔断和重复关闭。`TestOriginalCatalogLifecycle` 另用未修改的 Zen 包完成实际重载，拒绝旧执行器，刷新 `chat-free → next-free → 失败保留 → 空目录`，禁用后执行器消失。没有更改动态库 ABI 或增加第二套调度器。
- **流与隔离。** `TestAccountPayloadIsolation` 使用最小对照包，在同一进程交错两个账号的闭包及多帧正文，并核对线上字节形态的默认、覆盖、过滤和定稿次数。`TestPluginCancelsOnlyItsSubrequest` 要求 JS 取消预请求后父调用仍可发下一跳。`TestBackpressureCancellationAndCrash` 证明无下游 credit 时回调不读正文，同进程另一流可完成；首事件后分别取消和杀死 Bun，回环上游收到断开，原调用不重放。
- **预算。** 原型每进程最多 16 个活动调用，每次最多 8 个并行 HTTP 回调，JSON 行上限 8 MiB，两层响应流按每次拉取最多 16 KiB 传递。`DoStream` 自身另有读取缓冲。输入体、插件自行缓冲的数据和 JS 堆不在窗口保证内。未测容量、长时间暂停或恶意插件。
- **定稿。** 真实 Host 的 Zen 执行验证没有启用用户 Payload 规则。独立 Loomy 和最小对照包试验证明可以在 Go 回调对明确的业务目标定稿，**没有**让同一请求先在 `prepareExecutorCall` 再在回调定稿。生产接入前仍须评审通用的延迟定稿接口；无法确认业务目标或签名前定稿点时拒绝该操作。
- **部署。** 仅验证本机，包括 `CGO_ENABLED=0` 的原型测试，不代表禁止插件的发行物可以启用。其他平台、未知包、预签名、定制 HTTP/2、WebSocket、子进程和直连 socket 均未获放行。受信包可以访问进程权限下的资源；需要操作系统隔离、不可变快照、目标授权及租约排空后才可评估实际部署。没有启动生产服务器、访问真实上游、修改账号或启用商店。
