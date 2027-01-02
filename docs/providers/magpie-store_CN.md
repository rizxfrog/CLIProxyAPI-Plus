# Magpie 插件商店：部署与审批

商店为受信的 Bun Provider 提供另一种安装方式，不替代原生二进制商店，也不要求 CGO。需要支持 Bun 的构建、稳定版 Bun `>=1.4.0, <2`、可写配置和 v8 管理权限。Home 模式不开放本机管理。**Bun 不是沙箱**；进程隔离不能代替代码审查、系统用户权限、网络和文件系统隔离。

## 1. 由部署者指定来源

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

1. 在“插件商店 → Magpie”按来源、包名或 Provider 搜索。没有匹配授权时仅供浏览。选择实例和三段精确版本（例如 `1.0.0`），预览不会导入 JS，也不运行构建或安装脚本。
2. 核对来源、提交、制品 SHA-512、入口、依赖、Provider 映射、权限和目录 SHA-256。`local_approval_required` 表示尚无对应本机批准。**不要直接信任面板显示的摘要。** 从独立可信渠道核验并审查相同内容，按 [P1 摘要算法](magpie-p1_CN.md) 计算含锁定运行依赖的最终目录摘要，将审核通过的 64 位小写十六进制值加入对应 `digests`，保留仍允许回滚的旧摘要。
3. 重新预览并确认。计划在同一管理密钥和客户端地址下有效十分钟，重启、授权或运行代变化后重新预览。初装默认关闭，确认后再打开实例开关。全局、Bun 和实例三个开关都打开才能加载。未验证的包不代表兼容性认证。
4. 默认只授权静态目录。需要账号或推理时，在对应 `grants` 条目中按 [P2](magpie-p2_CN.md) 和 [P3](magpie-p3_CN.md) 限定 `accounts`、`origins`、`execution`，重新预览并批准。商店执行端点不允许查询串。不要把凭据写进策略或包。

## 4. 来源限制和恢复

- 社区目录固定为 `magpie-community/plugins` 的 `main/registry.json`。按精确版本优先获取 npm；只有 npm 不可达或缺版时，`@magpie-community/` 才能回退到该仓库 `dist/index.json` 指定的同版本 `.tgz`。校验失败不换源。非 Provider 分类仅展示。
- GitHub 分支或标签解析到完整提交。离线来源须指向单个已部署的绝对目录或 `.tgz`，不在线补依赖。归档上限 32 MiB，解包树上限 64 MiB、4,096 项、32 层。拒绝链接、路径穿越、预置 `node_modules` 和缺失入口。运行依赖需要 npm v2/v3 的 `package-lock.json` 或 `npm-shrinkwrap.json`、精确版本及 SHA-512；只支持精确声明或完整发布版的 `^`、`~` 范围，不支持动态构建。
- “更新”和“固定版本”都需要新计划。已启用的实例先检查候选代，就绪后才提交。失败时原版本仍可用。断网重启读取 `installations.json` 和本地 `artifacts`；备份时保留两者及本机策略。商店按单进程管理，不支持跨进程共享写入。
- 回滚仅切回上一份仍获授权、账号格式兼容的制品，不恢复旧 token。卸载撤下路由并清理不再引用的制品，保留账号、外部源码和同版本摘要记录。若同一来源重新发布了不同内容，必须换版本，不要手改安装锁。

接口和错误码见 [v8 管理 API](../management-api-v8.md#magpie-package-store)。
