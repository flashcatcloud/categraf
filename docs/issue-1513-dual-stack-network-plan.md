# Categraf 出站 IPv4 / IPv6 策略与网卡绑定方案

> **提案，尚未实现。** 基线为 [main 的 6da9a9c7](https://github.com/flashcatcloud/categraf/commit/6da9a9c7e93f96dee5f79f15f1cc411aa0371921)。下文新增配置仅用于讨论。现有 IPv4 开关的适用范围见[实施记录](issue-1513-plugin-ipv4-implementation.md)。

[Issue #1513](https://github.com/flashcatcloud/categraf/issues/1513) 报告了一个容易漏掉的路径。即使 Writer 用 `tcp4`，启动和每分钟刷新主机 IP 时的 UDP 探测仍可能解析同一个域名，HTTP 配置拉取也有自己的客户端。[#1517](https://github.com/flashcatcloud/categraf/pull/1517) 和 [#1519](https://github.com/flashcatcloud/categraf/pull/1519) 已把 IPv4 策略扩展到这些入口和一批插件。后续增加 IPv6 时，需要让预解析、实际连接和重连都使用同一份策略，同时允许不同采集实例选择不同地址族。

方案把两个决定分开。**地址族**决定本机解析和连接 IPv4 还是 IPv6。**出口绑定**只约束指定的平台连接从哪个源地址、哪个设备发出。两者在创建客户端时合并校验，共用 `pkg/netx`，避免为 IPv6 另加一套环境变量、拨号器或插件分支。

## 1. 如何配置

以下各段主配置示例独立使用。第一段让普通连接使用 IPv4，内置 Prometheus 使用 IPv6，日志 Kafka 客户端按原生网络栈选族。实际目标和本地路由必须支持相应地址族。

```toml
# conf/config.toml
[global]
ip_family = "ipv4"
ip_family_strict = true
network_overrides = { "agent.prometheus" = "ipv6", "logs.kafka" = "auto" }
```

在同一个插件中，用两个实例分别验证双栈服务的两条路径。标签用于区分采集结果，由用户设置。

```toml
# conf/input.http_response/http_response.toml
ip_family = "ipv4"

[[instances]]
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv4" }

[[instances]]
ip_family = "ipv6"
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv6" }
```

| 配置位置 | 取值与继承顺序，从左到右取第一个已设置值 |
| --- | --- |
| 采集插件 | 实例 `ip_family` → 插件根部 `ip_family` → `global.ip_family` → 旧环境兼容来源 → 原行为 |
| 独立模块 | `global.network_overrides["模块名"]` → `global.ip_family` → 旧环境兼容来源 → 原行为 |
| 主机身份 | 优先使用 `HOSTIP`，否则沿用身份探测的环境规则，详见第 3 节 |

- 只接受小写 `auto`、`ipv4`、`ipv6`。字段缺失表示继承，空字符串报错。显式 `auto` 终止继承，屏蔽该作用域的旧选族开关，保留显式协议、源地址与设备约束。双栈候选的排序和回退由原客户端决定。
- 只有环境变量 `PREFER_IPV4_STACK` 的值恰好为 `true` 时才启用兼容模式。普通连接用 IPv4，原有 `tcp6`、`udp6`、IPv6 专项探测等仍有效。新配置固定族时，对显式相反协议、直连异族字面量或不兼容的本地地址报错，连接失败不跨族重试。
- 独立模块按白名单解析，未知键报错。开源接入清单包括 `agent.writer`、`agent.heartbeat`、`agent.http_provider`、`agent.ibex`、`agent.upgrade`、`agent.prometheus` 及 `logs.http`、`logs.tcp`、`logs.kafka`、`logs.docker`、`logs.kubelet`。只开放已接入的键。`agent.prometheus` 不影响 `input.prometheus`，`agent.writer` 作用于 Writer 模块，网卡绑定可按 Writer 选择。

### 能力不足时怎么处理

按插件、实例模式和独立模块登记能否控制首次解析、最终拨号和旧开关。纯本地采样、监听、Unix socket、named pipe 和串口维持原行为。调用外部工具的路径（如 Greenplum 的 gpstate、IPMI 的 FreeIPMI）应单列，不能仅凭外层 Go 客户端支持就声明整条路径可控。

| 有效策略 | 已启用路径无法满足时 |
| --- | --- |
| 未设置新字段，仅使用旧环境开关 | 保留旧行为，未覆盖的网络路径告警，不因兼容开关新增启动失败 |
| 继承全局固定族 | `ip_family_strict` 默认 true，拒绝并列出模块、模式、来源和缺失能力。显式 false 时仅未覆盖部分保留原行为并告警 |
| 插件、实例或模块显式固定族 | 拒绝，不能用全局非严格模式放宽 |
| 显式或继承的 `auto` | 无旧选族规则生效时可直接沿用原生路径。需要屏蔽却无法屏蔽时，按上面全局或局部的规则处理 |

非严格模式不放宽非法值、明确冲突或受管连接的出口约束。启动时输出有效来源和未覆盖项，更新时只报告变化，日志不包含凭据、请求头或完整带参 URL。

## 2. 平台出口与地址族如何组合

开源配置目前分别定义 Writer、心跳和 Provider。建议新增可选的 `[global.n9e_server.network]`，复用这些模块现有的目标 URL 和认证，不要求先把它们改成同一个平台地址。以下示例让普通采集走 IPv6，受管 Writer 经管理网卡走 IPv4，另一个 Writer 使用系统路由并继承 IPv6。

```toml
[global]
ip_family = "ipv6"

[global.n9e_server.network]
interface_regex = '(?:eth1|ens192)'
bind_mode = "interface"
address_family = "ipv4"
source_cidrs = ["192.0.2.0/24"]

[[writers]]
url = "https://monitor.example.org/prometheus/v1/write"

[[writers]]
url = "https://archive.example.org/api/v1/write"
network_policy = "system"
```

省略整个绑定表即关闭绑定，空表报错。支持选择出口的 Writer、心跳、HTTP Provider 和显式 Ibex 连接默认 `network_policy = "n9e"`，可显式设为 `"system"`。其他值报错。`system` 仅退出设备和源地址绑定，仍执行本模块的地址族策略。采集插件、Prometheus 抓取及服务发现、第三方日志输出不自动继承平台绑定。

| 受管连接的配置组合 | 应有结果 |
| --- | --- |
| 未配置绑定表 | 使用第 1 节的地址族策略和原有路由 |
| 有绑定表，省略 `address_family`，全局未设置、为 `auto` 或为 `ipv4` | 绑定默认 IPv4，报告隐含默认值 |
| 全局 IPv6 或受管模块显式 IPv6，绑定表省略地址族 | 拒绝，要求显式选择绑定族 |
| 全局固定族与显式绑定族不同 | 受管连接使用绑定族，启动时报告覆盖。其他连接不变 |
| 模块显式固定族与绑定族不同，或仍生效的旧 IPv4 环境策略与 IPv6 绑定冲突 | 拒绝。一个模块的覆盖不能屏蔽其他模块的冲突 |
| 模块 `auto` 与显式绑定并用 | 仍按绑定族连接 |

### 设备选择与故障恢复

1. `interface_regex` 匹配完整设备名，必须唯一，DOWN 设备也参与歧义判断。选中的设备须 UP 且非回环。按 `address_family`（仅 `ipv4` 或 `ipv6`）和可选的同族 `source_cidrs` 筛出唯一可用单播地址。排除链路本地、IPv6 tentative 和 DAD failed 地址，多地址可用 `/32` 或 `/128` 收窄。
2. 默认 `bind_mode = "interface"` 仅支持 Linux，设置源地址及 `SO_BINDTODEVICE`。显式 `source_ip` 只设置源地址，内核仍可选择其他出口。正则、CIDR、平台或模式不合法时拒绝配置。运行时权限不足、无路由、无唯一设备或地址时，受管请求失败并报告原因，不改走系统出口。
3. 进程共享一个 `Outbound` 做发现，按 5 秒周期刷新。首次成功后固定设备名，允许同名设备以新索引恢复，禁止自动改选其他名称。设备、地址或可用性改变时递增 generation，撤销旧代拨号和存量连接。HTTP 池和 RPC 客户端在发布前复核代次，迟到的旧请求不能覆盖新连接。单个调用取消不影响其他客户端的共享发现。
4. 临时故障不使 Agent 反复退出。恢复后按各模块原有节奏重连。Writer 同步发送和[持久化队列](writer-persistent-queue.md)补发复用同一客户端策略，保留既有队列身份、重试和确认规则。

## 3. DNS、代理和主机身份

普通 TCP/UDP 在首次解析前选择 `tcp4/tcp6` 或 `udp4/udp6`，不多做一次预解析。SDK 已自行解析时在其 Lookup 入口选择 `ip4/ip6`，保留全部同族候选、轮换、IPv6 zone 和上下文取消。不能先查询 A 和 AAAA 再过滤。保留 URL、Host、TLS SNI、证书校验和认证。主动 DNS 探测的记录类型、协议需要的 SRV/TXT/PTR 查询、DNS 服务器的传输地址族相互独立。

代理场景约束本机到代理的首跳。仅在本机负责目标解析时才限制该次查询，代理端解析的异族目标可以保留。每次重定向和 `NO_PROXY` 命中时重新判断实际拨号路径，受管连接继续绑定。代理失败不绕过代理直连。系统解析服务、外部命令和远端代理产生的流量不在本机连接策略保证内。

**主机身份是 #1513 的独立验收项。** [启动及周期刷新](../config/hostname.go)优先读取 `HOSTIP`，否则调用 [GetOutboundIP](../config/config.go)。新全局族、模块覆盖、`auto` 和管理网卡均不改写身份探测的旧环境来源，也不把连接源地址写入 `$ip`、hostname 或心跳资产字段。因此只设 `global.ip_family = "ipv4"` 不能保证身份探测不查 AAAA。需要固定资产身份时使用 `HOSTIP`，并检查标签及时间序列连续性。

**待评审的兼容点**是旧环境开关开启且 UDP4 探测失败时的行为。当前开源版转向本机网卡选择 IPv4。若再次用普通 UDP 按域名探测，可帮助 IPv6-only 主机取址，却可能每分钟重新产生 AAAA。建议将“旧开关开启时不因身份探测失败追加 AAAA”作为共同约束，IPv6-only 环境可显式提供 `HOSTIP`。移植前用无 A 记录、无 IPv4 路由及纯 IPv6 主机分别验证。若需兼容自动获取 IPv6 身份，应先统一失败分支的规则和测试，再迁移该调用点。

## 4. 代码接入顺序

下面按依赖拆分后续实现。各阶段复用相同的字段、类型和行为测试，复用已有提交时将公共层和调用点分开核对。模块是否存在、SDK 版本及构建标签以开源仓库为准。

| 阶段 | 改动与交付条件 |
| --- | --- |
| 1. 出口绑定基础 | 在 [pkg/netx](../pkg/netx) 增加 `OutboundSpec`、`CompileOutbound`、共享发现和每客户端的 `OutboundDialer`。在 config 增加校验和生命周期管理。无配置不启动发现，不修改全局 Transport 或 Resolver |
| 2. 统一选族 | 在网卡绑定基础上增加不可变 `FamilyPolicy`，保存 family、source、compatibility。[config](../config/config.go) 在 `InitHostInfo` 和客户端构造前冻结环境与全局配置，用 `ResolveFamily` 合并作用域、`ManagedFamily` 校验绑定。保留旧 [Dialer](../pkg/netx/dialer.go)、[Resolver](../pkg/netx/resolver.go) 和 [HTTP](../pkg/netx/http.go) 入口作为兼容适配。受管 TCP 由 `OutboundDialer` 最终拨号，避免重复套用环境策略 |
| 3. Agent 和独立模块 | 接入 [Writer](../writer/writer.go)、[心跳](../heartbeat/heartbeat.go)、[HTTP Provider](../inputs/http_provider.go)、[Ibex](../ibex/client/cli.go) 和[升级下载](../agent/update)。同步覆盖探测、重连、下载重定向。日志 HTTP、TCP、Kafka 和容器发现按各自模块接入，显式平台 HTTP 输出方可选择绑定 |
| 4. 插件和 SDK | 用 `FamilySettings` 承载插件及实例配置，在 [RegisterInput](../agent/metrics_agent.go) 的初始化流程中、创建网络客户端前执行 `PrepareInputFamily`。按实际注册项维护 `FamilyCapabilities` 及一致性测试。先接入 HTTP 和探测，再接入数据库、消息队列、gRPC、云认证和派生客户端。每批列出新增覆盖、未覆盖模式及迁移影响 |
| 5. 内置 Prometheus | 扩展[现有网络适配](../prometheus/ipv4.go)，分别验证抓取、发现、通知、远程读写与认证刷新。绑定仅应用于受管 remote write。复用上游配置格式和开源仓库的[依赖补丁机制](../third_party/README.md)，避免引入第二份同用途依赖 |

### 公共实现与迁移边界

公共层只依赖网络参数，不读取全局配置。配置层负责解析来源，调用方声明模块和目标用途。迁移时先对齐 `pkg/netx` 类型和表驱动用例，再接各模块，避免把同一套优先级写进每个插件。

| 调用点 | 需要保持一致的行为 |
| --- | --- |
| `ResolveFamily` → `FamilyPolicy.Network` / `LookupIPAddr` | 输入相同的配置和旧环境值，得到相同的族、来源、兼容标志、查询类型和冲突结果 |
| `ManagedFamily` → `OutboundDialer.DialContext` | 受管路径由绑定层选族和创建 socket，系统路径只应用地址族。绑定关闭时不创建额外发现任务 |
| `ValidateFamilyFragment` → `PrepareInputFamily` | 静态校验与运行时使用同一套继承规则。测试覆盖同一插件中两个实例的不同策略 |

对已有 IPv4 适配的 SDK，先比对当前依赖版本和 hook，再移植所缺的选族逻辑及协议测试。不要整体替换 `third_party` 或只修改生成的 vendor。每批实现随代码更新覆盖清单，列明开源特有的接入点和仍缺失的能力。

**客户端生命周期。** 在最终 Transport 设置完成、签名或认证层包装前注入策略，保留已有超时、LocalAddr、Control、KeepAlive、HTTP/2 和代理。按有效族、兼容模式、绑定、代理和 TLS 身份隔离共享池。客户端重建、发现新节点、凭据刷新和池补连都沿用创建时的策略。实例退出只关闭自己拥有的资源。

**本地和远端加载。** 全局配置、环境及绑定变更需重启。插件配置跟随原有加载和更新流程。

- [LocalProvider](../inputs/local_provider.go) 对同目录实际读取的 TOML、YAML、JSON 文件合计计数，包含空文件。只有单文件可设根部默认值。多文件在拼接前按格式检查，发现根部 `ip_family` 即提示移到实例级，避免 TOML 串表。保留其他字段的合并方式。
- [HTTP Provider](../inputs/http_provider.go) 按 checksum 解码片段，根部设置只作用于当前片段。开源版当前在 `LoadConfig` 中直接计算差异，需要先增加轻量静态校验和按插件保留旧配置的能力。校验不创建插件，不执行 Init、DNS 或拨号。
- 某个片段静态校验失败时，在计算差异和 `preStop` 前保留该插件全部旧片段，无旧配置则暂不启动。其他有效插件照常更新。区分观察到的版本和已确认版本，有待处理项时继续拉取，按 checksum 避免重复注册。修正或显式删除后再确认整版。限频记录拒绝与恢复，不承诺所有运行时初始化失败均可回滚。

**跨进程与独立发送链路。** 心跳发起升级时，将冻结的策略通过受限长度的标准输入交给子进程。绑定快照 v1 传规则、固定设备名和网络命名空间，v2 增加地址族、来源和兼容标志并可携带绑定。子进程校验版本、命名空间和冲突后重新选址，不传活连接或缓存 IP。手工下载可单独指定 `--ip-family`，与父进程快照互斥。

内置 Prometheus 的显式目标可通过 `[[prometheus.remote_write_network]]` 按规范化完整 URL 映射到 `n9e` 或 `system`，冲突映射报错。无平台基地址且无映射时走系统路由。若后续提供平台基地址，显式目标默认按协议、主机、有效端口判断同源，平台自动生成的目标始终受管。受管目标在建立连接前拒绝尚未覆盖的 OAuth2、云签名、远程密钥来源和 round-robin DNS，防止辅助请求使用其他出口。未绑定目标保留原有能力。

## 5. 如何验收与回退

| 场景 | 必须观察到的结果 |
| --- | --- |
| #1513 回归 | 扩展[出口探测](../config/outbound_ip_test.go)和[HTTP 配置拉取](../inputs/http_provider_dns_test.go)测试。用可计数 DNS 服务分别观察启动、重复刷新、首次拉取和重连。旧开关为 true 且 A 可用时，两条路径均无 AAAA。另测身份探测失败分支的 A/AAAA 次数和最终身份 |
| 固定族与混合实例 | 双栈、仅 A、仅 AAAA、IP 字面量分别验证。受控 Go 解析器中 IPv4 只查 A，IPv6 只查 AAAA，异族目标失败。服务端记录实际连接族。两个实例并发、断连重建、凭据轮换后仍各走指定族 |
| 作用域与配置更新 | 覆盖未设置、显式 auto、环境 true/TRUE/false、strict 两值、旧协议冲突、多文件根字段。远端同时下发一项有效和一项非法变更，验证旧实例保留、重复快照幂等、修正后确认版本 |
| 设备和路由故障 | Linux 独立网络命名空间内用双网卡和双栈服务，默认路由指向另一网卡。观察源 IP 和两侧抓包。覆盖 DOWN、多设备匹配、地址变更、同名重建、权限失败、删路由及恢复。受管连接不能从其他设备发起握手或发送业务数据，`system` 对照组仍可用 |
| 辅助路径 | 验证代理及绕过代理、TLS/SNI、RPC 长连接撤销、Writer 积压补发、升级子进程重定向、Prometheus 队列复用和密钥轮换。按连接检查旧代清理，禁止仅断言配置字段 |

保留[现有 IPv4 CI](../.github/workflows/ci.yml)，对新增适配运行 race 回归，继续用 [verify-network-patches.py](../scripts/verify-network-patches.py) 校验固定版本补丁。分别记录 Linux 实机、非 Linux 构建和缺少网络权限时跳过的用例。只有通过对应验证的路径才能进入支持清单。

灰度时先保持旧配置，核对身份、解析计数和连接来源，再从单个实例或独立模块扩展到全局，最后单独启用出口绑定。回退时删除新增局部和全局字段、移除整个绑定表，恢复旧环境值并重启。显式 `auto` 仍会屏蔽旧开关。降级到不识别绑定的旧版本前，需确认允许恢复系统路由。
