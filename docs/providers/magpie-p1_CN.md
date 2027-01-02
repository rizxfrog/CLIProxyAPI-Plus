# Magpie P1：受信本地包的宿主与静态注册

只需静态目录时使用本页。需要登录、导入、轮换或按账号发现模型时，完成本页后再按 [P2 指南](magpie-p2_CN.md) 单独授权。

P1 在 CLI 服务和使用默认 Plugin Host 的 SDK 中加载本机已审核的 Magpie Provider 包。只执行模块初始化、工厂和 `config`，注册逻辑插件和它实际声明的静态模型。**不提供登录、凭据、动态模型、推理、工具执行或远程安装**。注册不意味着 `/v1/models` 可用，也不会自动借用同名原生执行器。P0 的模拟请求仍只在测试运行。

## 1. 准备本机文件

需要稳定版 Bun `>=1.4.0, <2.0.0`。把完整的已审查、自包含包放到独立目录，例如 `/srv/cpa/plugins-js/loomy/package.json` 及同目录源码。不要把原生动态库目录当作包根目录。禁止使用符号链接、特殊文件、路径穿越、安装脚本和自动补依赖。每包最多 4,096 个条目、32 层目录、64 MiB，`package.json` 不超过 1 MiB。

**Bun 不是沙箱。** 仅启用信任的代码。同组共享进程、全局对象及模块缓存，不同信任方用不同的组。进程不继承 CPA 的环境变量，常用网络入口在加载前关闭；仍需操作系统或容器限制文件、凭据、网络和资源。不要给不受信的插件 CPA 的系统用户权限。管理员应保护 Bun 程序、包根目录和策略文件，普通配置编辑者及插件不得有写权限。

按 [P0 的摘要定义](magpie-p0_CN.md) 独立校验来源后，在部署机上计算整个包的摘要。以下命令只读文件，不导入包。**不要把未知来源的现算摘要当作审核证明。**

```bash
python3 - /srv/cpa/plugins-js/loomy <<'PY'
from pathlib import Path
import hashlib, os, sys
root = Path(sys.argv[1])
h = hashlib.sha256()
def visit(path):
    if path.is_symlink(): raise ValueError(path)
    if path.is_dir():
        for child in sorted(path.iterdir(), key=lambda p: os.fsencode(p.name)): visit(child)
    elif path.is_file():
        digest = hashlib.sha256(path.read_bytes()).hexdigest()
        h.update(os.fsencode(path.relative_to(root).as_posix()) + b'\0' + digest.encode() + b'\n')
    else: raise ValueError(path)
visit(root)
print(h.hexdigest())
PY
```

## 2. 由部署者授权

在配置目录及管理接口可写范围之外放置 `/etc/cpa/bun-policy.yaml`。下例摘要仅适用于 P0 所记录的 Loomy 检出，路径必须换成本机绝对路径。策略是授权上限，不是第二份启用列表；不允许未知字段或多个 YAML 文档。

```yaml
executable: /opt/bun/bin/bun
package-root: /srv/cpa/plugins-js
instances:
  js-loomy:
    package: loomy
    version: "0.1.27"
    sha256: 1944f1a7706159452d531ef02dafc1d3a27447638ca268341a9d58f66c252566
    trust-group: reviewed
    providers: {loomy: magpie-loomy}
    options: {}
```

## 3. 启用并检查

把以下内容并入现有 `config.yaml` 的 `plugins` 段，保留原生实例。三个 `enabled` 都必须为 `true`。实例的包、固定版本、组、映射及 `options` 必须与本机授权一致。只有 `options` 作为工厂第二参数传入，不要在这里放凭据。`executable`、`package-root` 可省略，若另行配置只能匹配策略。`network: host-http` 为后续阶段预留，P1 不开放上游请求。

```yaml
plugins:
  enabled: true
  dir: plugins
  runtimes:
    bun:
      enabled: true
      isolation: trust-group
      network: host-http
  configs:
    js-loomy:
      enabled: true
      priority: 10
      runtime: bun
      package: loomy
      version: "0.1.27"
      trust-group: reviewed
      providers: {loomy: magpie-loomy}
      options: {}
```

从服务进程的启动环境设置策略路径，而不是写入可热更新的 YAML。CLI 在加载项目 `.env` 前创建宿主。SDK 自行注入的 Host 不会被替换。Home 模式和 `cpa_no_bun` 发行物不启用该入口。

```bash
CLIPROXY_BUN_POLICY=/etc/cpa/bun-policy.yaml ./cli-proxy-api --config /etc/cpa/config.yaml
```

检查日志 `magpie: group ready` 和宿主已注册插件列表。单 Provider 的逻辑 ID 是实例名 `js-loomy`。多 Provider 必须一并声明实际导出的全部 ID，例如 MiniMax 的 `providers: {minimax-code: magpie-cn, minimax-code-global: magpie-global}`；实例 `js-mm` 会发布 `js-mm.minimax-code` 和 `js-mm.minimax-code-global`。配置、包、组和映射标识使用小写字母、数字、`_` 或 `-`，以字母或数字开头，最长 64 字符；CPA 目标须以 `magpie-` 开头且不能重复。未映射的声明、冲突、缺依赖或初始化失败不会切换成通用执行器。

## 4. 更新、停用与恢复

- 只读取已审核的本地包，启动前复制到私有只读快照。修改源文件不会改变已运行的快照。升级时先审查新包并更新摘要及策略，再重载匹配的配置。**策略文件不单独监听**；撤权时禁用实例并重载配置或停止服务。
- 未变的组复用进程。变更按组准备，成功后替换；准备失败仅保留仍获授权的旧组。移除实例、撤权或关闭开关优先于回退。最后一个租约释放后排空并回收进程，服务关闭等待回收。
- `runtime_unavailable` 是宿主不可用，不是账号失效。崩溃会终结当次控制调用，不重放。重新校验策略、快照和脚本后，以 100 ms、400 ms、1.6 s 退避重启。稳定运行一分钟后重置计数；连续失败超过限额时停止拉起，修复后重新应用配置。
- 本机复测：设置 [P0 的环境变量](magpie-p0_CN.md)，执行 `go test -count=1 -v ./internal/magpie ./sdk/cliproxy -run 'Test(Bridge|Process|BuilderMagpie|Snapshot|LoadPolicy)'`。跳过外部包用例不代表该包已验证。
