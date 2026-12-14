# Categraf 出站连接 IPv4 / IPv6 地址族选择方案

> **提案，尚未实现。** 基线为 main 的 6da9a9c7。下文新增配置仅用于讨论。

## 背景与范围

[#1506](https://github.com/flashcatcloud/categraf/issues/1506) 反馈 Writer 双栈解析给 CoreDNS 带来大量 AAAA 查询，[#1507](https://github.com/flashcatcloud/categraf/pull/1507) 增加了 `PREFER_IPV4_STACK=true`。[#1513](https://github.com/flashcatcloud/categraf/issues/1513) 继续指出：主机出口 IP 探测和 HTTP 配置拉取仍会查 AAAA，且所有可配置域名的插件都有同类问题。[#1517](https://github.com/flashcatcloud/categraf/pull/1517) 和 [#1519](https://github.com/flashcatcloud/categraf/pull/1519) 已把该环境变量覆盖到 Agent 连接、身份探测和一批插件，v0.5.23 发布，#1513 的 IPv4 诉求已有解决方案。

本方案是在此基础上的新功能：用配置文件选择 IPv4 或 IPv6，并允许全局、模块、插件和实例使用不同地址族。

**目标**

- 普通出站连接可固定为 IPv4 或 IPv6，固定后本机只查询对应记录类型（A 或 AAAA），只建立对应族的连接。
- 同一插件的不同实例可使用不同地址族，例如同时探测双栈服务的 v4 和 v6 路径。
- `PREFER_IPV4_STACK=true` 继续有效，行为不回退。

**非目标**

- 不做出口网卡或源地址绑定。出口设备和源地址仍由系统路由表决定。插件自带的 `interface` 选项保持原含义。
- 不改变监听端、Unix socket、串口等本地通信。
- 不改造配置加载器和 HTTP Provider 的增量更新机制。

## 1. 配置

```toml
# conf/config.toml
[global]
ip_family = "ipv4"          # auto | ipv4 | ipv6，缺省表示未设置
ip_family_strict = true     # 缺省 true

[global.network_overrides]
"agent.prometheus" = "ipv6"
"logs.kafka" = "auto"
```

```toml
# conf/input.http_response/http_response.toml（单文件）
ip_family = "ipv4"

[[instances]]
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv4" }

[[instances]]
ip_family = "ipv6"
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv6" }
```

| 配置位置 | 生效顺序（取第一个已设置的值） |
| --- | --- |
| 采集插件 | 实例 `ip_family` → 插件根部 `ip_family` → `global.ip_family` → `PREFER_IPV4_STACK` → 原行为 |
| 独立模块 | `global.network_overrides["模块"]` → `global.ip_family` → `PREFER_IPV4_STACK` → 原行为 |
| 主机身份探测 | `HOSTIP` → `agent.writer` 的有效地址族，详见第 4 节 |

取值规则：

- 只接受小写 `auto`、`ipv4`、`ipv6`。字段缺失表示继承，空字符串和其他值报错。
- 显式 `auto` 终止继承：该作用域不固定地址族，同时屏蔽 `PREFER_IPV4_STACK`，由客户端按原生双栈逻辑选择。
- `PREFER_IPV4_STACK` 只有值恰好为 `true` 时生效，等价于优先级最低的 IPv4 兼容来源。兼容来源保留显式 `tcp6`/`udp6` 和 ping `ipv6 = true` 等原有专项设置；新配置固定族时，这类显式冲突报错。
- 全局和模块配置变更需要重启。插件配置跟随原有加载和更新流程。

独立模块白名单（未知键报错）：`agent.writer`、`agent.heartbeat`、`agent.http_provider`、`agent.ibex`、`agent.upgrade`、`agent.prometheus`、`logs.http`、`logs.tcp`、`logs.kafka`、`logs.docker`、`logs.kubelet`。`agent.prometheus` 只指内置 Prometheus，不影响 `input.prometheus`。

## 2. 连接行为

- 普通 TCP/UDP 在拨号时把 `tcp`/`udp` 换成 `tcp4`/`tcp6`、`udp4`/`udp6`，由标准库只查询对应记录，不额外预解析。
- SDK 自行解析的入口（gRPC、数据库驱动、服务发现、云认证等）在其 Lookup hook 中使用 `ip4`/`ip6`，保留全部同族候选、轮换和 IPv6 zone，不先查 A+AAAA 再过滤。
- 固定族后连接失败不跨族重试。目标只有异族地址或使用异族字面量时，返回明确错误。
- URL、Host、TLS SNI、证书校验和认证保持不变。
- 代理只约束本机到代理的首跳。代理端解析的目标不受限制。每次重定向和 `NO_PROXY` 命中重新判断实际拨号路径。代理失败不绕过代理直连。
- 主动 DNS 探测（如 `dns_query`）查询的记录类型由插件配置决定，地址族只约束到 DNS 服务器的传输连接。
- 重连、客户端重建、凭据刷新、派生客户端沿用创建时的策略。不同策略的实例不共享连接池。

## 3. 未适配组件与 strict

每个插件按"实例模式、可控入口"登记能力：纯本地、可控、外部边界（如 Greenplum 调用 gpstate、IPMI 调用 FreeIPMI）。CI 检查登记项与注册的插件一致。

| 有效来源 | 组件已适配 | 组件未适配 |
| --- | --- | --- |
| 仅 `PREFER_IPV4_STACK=true` | 使用 IPv4 | 保持原行为并告警，不新增启动失败 |
| 全局 `ipv4`/`ipv6`，`ip_family_strict = true`（缺省） | 固定族 | 拒绝启动该组件，一次列出插件、模式、来源和缺失能力，提示可显式设 `ip_family_strict = false` |
| 全局 `ipv4`/`ipv6`，`ip_family_strict = false` | 固定族 | 保持原行为并告警 |
| 插件、实例或模块显式 `ipv4`/`ipv6` | 固定族 | 拒绝，不受全局 strict 放宽 |
| `auto` | 不固定族 | 无旧选族规则生效时直接通过；需要屏蔽却无法屏蔽时按上面对应行处理 |

strict 不放宽非法值和明确冲突。启动时输出每个组件的有效地址族和来源，更新时只输出变化，日志不含凭据、请求头和带参 URL。

## 4. 主机身份

#1513 的核心是身份探测与 Writer 选族不一致。规则如下：

1. 设置 `HOSTIP` 时直接使用，不做探测。
2. 否则按 `agent.writer` 的有效地址族，对第一个可用 Writer 地址做 UDP 探测（`udp4`/`udp6`，`auto` 为 `udp`）。只设 `global.ip_family = "ipv4"` 也能保证身份探测不查 AAAA。
3. 探测失败时不跨族、不改用双栈按域名重试，回退到按同一地址族读取本机网卡地址：`ipv4` 和 `auto` 维持现有行为（首个非回环 IPv4）；`ipv6` 选首个全局单播 IPv6，排除链路本地地址。
4. 顺带修复 `getLocalIP` 对非 `*net.IPNet` 地址的空指针问题，并跳过 169.254.0.0/16。

纯 IPv6 主机设置 `ip_family = "ipv6"` 即可自动取得身份，或显式设置 `HOSTIP`。若 hostname、ident 或标签通过 `$ip` 派生，地址族变化会改变身份和时间序列，上线前应固定 `HOSTIP`。

## 5. 配置加载与 HTTP Provider

- **本地单文件**：允许插件根部 `ip_family`。
- **本地多文件**：同一插件目录下实际读取的 TOML/YAML/JSON 文件合计超过一个时，拼接前逐文件按格式解析根部字段，任一文件根部出现 `ip_family` 即报错并提示改写到实例级，该插件不启动。其他字段的合并方式不变。
- **HTTP Provider**：每个 checksum 片段单独解析，根部设置只作用于该片段。地址族校验与现有解码错误同等处理：片段在 `LoadSingleConfig` 后执行静态校验（取值、继承、能力、冲突），失败则拒绝该片段，记录插件名、checksum 和原因，同插件其他片段和其他插件照常加载。校验不执行 Init、DNS 或拨号。
  - 与现有解码失败一致，被拒绝片段不保留旧版本：若它替换了旧 checksum，旧片段会按差异正常停止。修正后中心下发新 checksum 即可恢复。
  - 相同错误按插件和 checksum 限频记录，恢复时输出一次恢复日志。

## 6. 代码结构

| 位置 | 内容 |
| --- | --- |
| `pkg/netx` | 不可变的 `FamilyPolicy`（family、source、compatibility），提供 `Network`、`DialContext`、`LookupIPAddr`、HTTP Transport 配置。不读取环境变量或全局配置。保留现有 `*FromEnv` 函数作为兼容适配 |
| `config` | `ip_family`、`ip_family_strict`、`network_overrides` 字段；在 `InitHostInfo` 和任何客户端创建前冻结环境与全局配置；`ResolveFamily` 计算作用域策略；`ModuleFamily(name)` 供独立模块使用 |
| `inputs` | 插件和实例嵌入的 `FamilySettings`；`FamilyCapabilities` 登记表及一致性测试；`PrepareInputFamily` 在 `RegisterInput` 中、`Init` 之前为插件和每个实例写入策略并校验 |
| 插件 | 将现有 `netx.*FromEnv` 调用改为读取实例策略；ping、http_response、nginx_upstream_check 的 `interface` 选项按地址族挑选源地址 |
| `third_party` | 复用现有 SDK 补丁，hook 已接收网络类型函数，无需新增快照；如需修改，按 [third_party/README.md](../third_party/README.md) 更新补丁和校验 |
| 测试工具 | 可计数 A/AAAA 的测试 DNS 服务，供各模块和插件复用 |

## 7. 实施方式

在一个 draft PR 中按阶段提交，全部插件覆盖并通过验收后再合并，避免发布半覆盖的 strict 行为。

1. **公共层**：`FamilyPolicy`、配置解析与校验、测试 DNS。现有 `PREFER_IPV4_STACK` 测试全部保持通过。
2. **Agent 和独立模块**：Writer、心跳、HTTP Provider、Ibex、升级下载（`--update` 增加 `--ip-family`）、主机身份、日志 HTTP/TCP/Kafka/Docker/Kubelet。
3. **插件框架**：`FamilySettings`、`PrepareInputFamily`、本地多文件检查、HTTP Provider 片段校验、能力登记表。
4. **插件**：先 HTTP 和探测类（http_response、net_response、ping、dns_query、x509_cert、prometheus、openmetrics），再数据库、消息队列、gRPC、云服务等。每批更新能力登记表。
5. **内置 Prometheus**：抓取、服务发现、通知、远程读写和认证刷新。

## 8. 验收

| 场景 | 必须观察到的结果 |
| --- | --- |
| #1513 回归 | `PREFER_IPV4_STACK=true` 或 `global.ip_family = "ipv4"` 时，启动、身份周期刷新、HTTP 配置首次拉取和重连均无 AAAA 查询；身份探测失败分支同样无 AAAA |
| 固定族 | 双栈、仅 A、仅 AAAA、IP 字面量四类目标：`ipv4` 只查 A，`ipv6` 只查 AAAA，异族目标明确失败；服务端记录实际连接族 |
| 混合实例 | 同一插件两个实例分别走 IPv4 和 IPv6，并发、断连重建、凭据刷新后仍各走指定族，连接池不共享 |
| 作用域 | 未设置、显式 `auto`、环境变量 `true`/`TRUE`/`false`、strict 两种取值、显式协议冲突、未知模块键、多文件根部字段 |
| HTTP Provider | 同时下发一个有效片段和一个非法片段：有效片段生效，非法片段被拒绝并有日志，修正后恢复 |
| 主机身份 | `HOSTIP`、IPv4、IPv6、探测失败回退、纯 IPv6 主机 |
| 代理 | 代理首跳族、`NO_PROXY` 直连、重定向、代理失败不直连 |

保留现有 IPv4 CI，新增用例运行 race 检测，继续用 [verify-network-patches.py](../scripts/verify-network-patches.py) 校验依赖补丁。

## 9. 灰度与回退

先只使用旧环境变量验证无行为变化，再在单个实例或模块上显式设置，最后设置全局值。回退时删除新增字段并重启；若仍设置 `PREFER_IPV4_STACK=true`，将恢复为 IPv4 兼容行为。
