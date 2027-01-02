# Magpie 插件商店：部署与审批

商店为受信的 Bun Provider 提供另一种安装方式，不替代原生二进制商店，也不要求 CGO。需要支持 Bun 的构建、稳定版 Bun `>=1.4.0, <2`、可写配置和 v8 管理权限。Home 模式不开放本机管理。**Bun 不是沙箱**；进程隔离不能代替代码审查、系统用户权限、网络和文件系统隔离。

## 托管安装：仅部署时开启一次

如果系统已有 Bun，从服务进程的启动环境开启（不是项目 `.env`、`config.yaml` 或面板设置）：

```sh
CLIPROXY_MAGPIE_MODE=managed ./cli-proxy-api
```

默认从启动时的 `PATH` 定位 Bun，并在 `~/.cliproxyapi/magpie-store` 初始化独占目录。可以通过 `CLIPROXY_MAGPIE_BUN` 和 `CLIPROXY_MAGPIE_ROOT` 指定绝对路径。Unix 目录应为 `0700`，Windows 限制 ACL；不要与其他进程、插件目录或账号目录共享。缺少 Bun、版本不兼容、目录不安全或本机策略无效时，先修复部署，不要从管理配置指定可执行文件。

- 标准版和标准镜像不附带 Bun。可选的 `*_magpie.tar.gz` / `*_magpie.zip` 原生套件支持 Linux glibc、macOS、Windows 的 amd64 和 arm64。核对发行校验值，解压至新目录，执行 `python3 -I install-bun.py`（Windows 用 `py -3 -I install-bun.py`）。安装器按同目录 `bun-lock.json` 下载该次发行测试通过的官方 Bun 和许可文件，核对 SHA-256，不运行下载的程序。将 `CLIPROXY_MAGPIE_BUN` 指向解压目录中的 `bun` 或 `bun.exe`，再显式开启托管模式。
- Docker：使用 `rizxfrog/cli-proxy-api:magpie`，或在具体版本标签后追加 `-magpie`。同一标签支持 `linux/amd64`、`linux/arm64`。也可在解压后的 `*_docker_magpie.tar.gz` 中执行 `docker build --target magpie -t cliproxy:magpie .`（直接从源码构建则使用仓库内的基线锁）。运行时不下载或自动升级 Bun。沿用原来的配置、端口和账号挂载，在 `docker run` 中增加 `-e CLIPROXY_MAGPIE_MODE=managed -v cpa-magpie:/var/lib/cliproxy/magpie`。若用绑定目录，预先设好权限。
- 未设置模式时，有 `CLIPROXY_BUN_POLICY` 沿用严格授权，否则禁用。显式 `strict` 不引入自动授权，`disabled` 禁止加载所有 Magpie 实例。`cpa_no_bun` 构建不能启用。原生商店不使用此授权。

打开“插件商店 → Magpie → 已验证”，选择已审核的精确版本，查看权限和技术详情后确认。后端生成 `js-` 实例、Provider 映射和制品摘要；安装不等于运行。显式打开全局插件、Bun 两个开关后，可选“启用并登录”“仅启用”或稍后处理。**全局开关也影响原生插件**，启用前先核对其他实例。多 Provider 只切换父实例，登录、模型和额度按子实例区分。更新检查只读元数据，每次安装、更新、固定版本和回滚仍须确认。

| 模板 | 已审核发布版本 | 账号、模型与额度 | 推理上限 |
|---|---|---|---|
| `zen-free` | 0.1.42、0.1.41 | 单账号免密；套餐信息，不代表剩余额度 | 9 个 Chat 模型 |
| `loomy` | 0.1.27、0.1.26 | 短信、会话或 JSON、导入；积分 | 10 个 Chat 模型（含 `auto`） |
| `deveco` | 0.1.11、0.1.10 | 请先在官方客户端接受协议；粘贴 JWT，查询动态模型、积分及用量窗口。无本机回环登录，注意供应商的账号限制 | 无已核验的固定模型 ID，不开放推理 |
| `minimax` | 0.2.29、0.2.28 | 中国和国际站分别设备登录、轮换刷新、模型和套餐额度 | 各站 7 个 Messages 模型 |

这些是精确制品和授权上限，不是线上账号可用性保证。可执行模型还须匹配账号实际目录和协议。均不授权请求中写回凭据，不开放签到、重置、媒体生成或外部工具。新版本或其他社区 Provider 可以只读预览，`unverified_release` 不签发批准值。同版本内容不符会被拒绝，不能以换来源、重试或手填摘要绕过。清单随 CPA 更新，不从社区下载权限。

同时设置 `CLIPROXY_BUN_POLICY` 时，以本机策略中的 Bun、显式实例和已配置的 `store` 为准；只有 `id: magpie-community, type: community` 可使用内置清单。`store.managed-profiles: [loomy, zen-free]` 可限制模板，`[]` 撤销全部自动授权；省略时允许全部内置模板。显式同名实例或同来源同包的本机授权优先，包括空 `digests`。修改策略后触发配置重载或重启；撤权后旧版本也不能离线启动或回滚。要长期停用某个插件，请同时关闭实例。

### 发布者：自动选择 Bun 和发布预装镜像

无需设置 Bun 版本或材料地址。推送新的 `v*` 产品标签时，[发行工作流](../../.github/workflows/release.yaml) 用既有 Docker Hub 凭据独立发布标准镜像，并从 [Bun 官方发行页](https://github.com/oven-sh/bun/releases) 选择 `>=1.4.0, <2.0.0` 的最新稳定版。草稿、Canary、Beta、RC 均不参与。每次发行只解析一次候选版本，核对标签提交、许可和六个平台的 ZIP 摘要，再运行 [平台兼容性测试](../../.github/workflows/magpie-platforms.yml)。

- 任一平台的 Magpie 兼容性测试失败，改用之前产品发行中最近一个更低且已验证的 Bun 版本；没有历史记录时使用仓库基线。回退版本须重新核对官方摘要并通过整套平台测试。只回退一次。缺少可用历史版本、制品校验失败、结果不全或复测失败时，不发布新的 Magpie 套件或镜像。
- 通过后将 `bun-lock.json` 附到产品 Release，原生套件、Docker 套件和预装镜像共用这一份锁。同一产品标签重跑时复核原锁，不随上游更新换版。可用 `docker image inspect --format '{{ index .Config.Labels "io.cliproxyapi.bun.version" }}' rizxfrog/cli-proxy-api:magpie` 查看本地镜像实际使用的 Bun 版本。
- 预装镜像要求公开仓库。工作流先创建或核验 `bun-materials-<Bun 版本>` 独立预发布页，再推送两种架构的 `:magpie` 和 `:<产品版本>-magpie`，不覆盖标准标签。材料包括 Bun、WebKit、TinyCC 对应源码、构建脚本、按上游顺序应用的补丁、许可及第三方声明、两个 Linux 发行包摘要、`SHA256SUMS` 和 `relink.sh`。材料缺失、校验失败或构建配方无法识别时停止预装镜像发布，不绕过检查或覆盖同名附件。已发布材料须保留；自动校验不能替代再分发许可审核。

镜像内的 `/usr/local/share/doc/bun/REDISTRIBUTION.txt` 指向对应材料页。按说明下载全部附件，不要使用 GitHub 自动生成的 CPA 源码包。在目标架构的 glibc Linux 上运行 `bash relink.sh prepare`，按需修改源码后运行 `bash relink.sh build`。重建需要工具链、引导用 Bun 和联网获取其他依赖，不保证二进制逐字节相同。

## 1. 严格模式或扩展托管来源

先创建独立的本地包目录和商店目录，例如 `install -d -m 0700 /srv/cpa/packages /srv/cpa/magpie-store`。商店目录须归服务用户独占，Windows 使用相应 ACL。不要和原生插件、账号、离线源码、管理面板或其他 CPA 进程共用。保护 Bun、策略文件和商店目录，不能允许插件或配置编辑者改写授权。

将环境变量 `CLIPROXY_BUN_POLICY` 指向管理接口不可写的绝对路径。已有 [P1 本机策略](magpie-p1_CN.md) 时保留 `instances`，在同级加 `store`。下面三种来源按需保留；**仅离线部署请删除两个在线来源**，否则打开目录会发出元数据请求。

```yaml
executable: /opt/bun/bin/bun
package-root: /srv/cpa/packages
store:
  root: /srv/cpa/magpie-store
  sources:
    - {id: magpie-community, type: community}
    - id: team
      type: github
      repository: example-org/example-repo
      ref: release
      subdir: packages/proof
      token-env: CPA_TEAM_GITHUB_TOKEN
      package: "@demo/proof"
      providers: [proof]
    - id: local
      type: local
      path: /srv/import/proof
      package: "@demo/proof"
      providers: [proof]
  grants:
    - instance: js-proof
      source: local
      package: "@demo/proof"
      providers: {proof: magpie-proof}
      digests: []
```

示例只允许预览本地 `@demo/proof`，不会授予任何包执行权。为其他来源另建授权，使用目录里的完整 npm 包名，不是显示名或目录名。GitHub 的 `subdir`、`token-env` 可省略；私有令牌只放在服务环境中，不要放入普通配置、URL 或面板。GitHub 和本地来源的 `providers` 必须与授权左侧的 JS 标识一致。右侧 CPA 名以 `magpie-` 开头，不能和其他实例冲突。商店实例使用独立进程组，不与 P1 的同名实例共用。

## 2. 配置发现和运行开关

合并到普通 `config.yaml` 的 `plugins` 节点：

```yaml
plugins:
  enabled: true
  runtimes:
    bun: {enabled: true, isolation: trust-group, network: host-http}
  magpie-sources:
    - {id: local, disabled: false}
  magpie-updates: {check: true, auto-install: false}
```

未指定 `magpie-sources` 时选择全部部署来源，非空列表只启用匹配项。面板可开关这些来源，不能新增主机或路径。`check: true` 每小时检查元数据，不安装任何版本；`auto-install: true` 会被拒绝。手动刷新可提前重新检查。检查失败时旧目录标为过期，已安装列表和本地运行不依赖网络。停用来源只停止发现和新下载；要撤销运行权，停用实例或收回本机授权并触发配置重载。

## 3. 预览、批准和启用

1. 在“插件商店 → Magpie”按来源、包名或 Provider 搜索。严格模式下没有匹配授权时仅供浏览。选择实例和三段精确版本（例如 `1.0.0`），预览不会导入 JS，也不运行构建或安装脚本。
2. 核对来源、提交、制品 SHA-512、入口、依赖、Provider 映射、权限和目录 SHA-256。`local_approval_required` 表示尚无对应本机批准。**不要直接信任面板显示的摘要。** 从独立可信渠道核验并审查相同内容，按 [P1 摘要算法](magpie-p1_CN.md) 计算含锁定运行依赖的最终目录摘要，将审核通过的 64 位小写十六进制值加入对应 `digests`，保留仍允许回滚的旧摘要。
3. 重新预览并确认。计划在同一管理密钥和客户端地址下有效十分钟，重启、授权或运行代变化后重新预览。初装默认关闭，确认后再打开实例开关。全局、Bun 和实例三个开关都打开才能加载。未验证的包不代表兼容性认证。
4. 默认只授权静态目录。需要账号或推理时，在对应 `grants` 条目中按 [P2](magpie-p2_CN.md) 和 [P3](magpie-p3_CN.md) 限定 `accounts`、`origins`、`execution`，重新预览并批准。商店执行端点不允许查询串。不要把凭据写进策略或包。

## 4. 来源限制和恢复

- 社区目录固定为 `magpie-community/plugins` 的 `main/registry.json`。按精确版本优先获取 npm；只有 npm 不可达或缺版时，`@magpie-community/` 才能回退到该仓库 `dist/index.json` 指定的同版本 `.tgz`。校验失败不换源。非 Provider 分类仅展示。
- GitHub 分支或标签解析到完整提交。离线来源须指向单个已部署的绝对目录或 `.tgz`，不在线补依赖。归档上限 32 MiB，解包树上限 64 MiB、4,096 项、32 层。拒绝链接、路径穿越、预置 `node_modules` 和缺失入口。运行依赖需要 npm v2/v3 的 `package-lock.json` 或 `npm-shrinkwrap.json`、精确版本及 SHA-512；只支持精确声明或完整发布版的 `^`、`~` 范围，不支持动态构建。
- “更新”和“固定版本”都需要新计划。已启用的实例先检查候选代，就绪后才提交。失败时原版本仍可用。断网重启读取 `installations.json` 和本地 `artifacts`；备份时还要保留本机策略及托管目录中的隐藏文件 `.approval-key`。密钥丢失或安装锁校验失败时从同一份可信备份恢复，不要手工改锁。审批记录含时间、脱敏操作者和版本对应的权限指纹；完整性校验不能防御能同时改写密钥和记录的进程。商店按单进程管理，不支持跨进程共享写入。
- 回滚仅切回上一份仍获授权、账号格式兼容的制品，不恢复旧 token。卸载撤下路由并清理不再引用的制品，保留账号、外部源码和同版本摘要记录。若同一来源重新发布了不同内容，必须换版本，不要手改安装锁。

接口和错误码见 [v8 管理 API](../management-api-v8.md#magpie-package-store)。
