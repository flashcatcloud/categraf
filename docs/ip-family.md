# 出站连接地址族（ip_family）

用 `ip_family` 把 Categraf 的出站连接固定为 IPv4 或 IPv6。固定后，本机只查询对应的记录类型（A 或 AAAA），只建立对应地址族的连接，失败时不改用另一族重试。设计方案见 [#1535](https://github.com/flashcatcloud/categraf/pull/1535)。

## 配置

```toml
# conf/config.toml
[global]
ip_family = "ipv4"          # auto | ipv4 | ipv6，不写表示未设置
ip_family_strict = true     # 缺省 true

[global.network_overrides]
"agent.prometheus" = "ipv6"
"logs.kafka" = "auto"
```

```toml
# conf/input.http_response/http_response.toml（目录下只有这一个文件时才允许写根部 ip_family）
ip_family = "ipv4"

[[instances]]
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv4" }

[[instances]]
ip_family = "ipv6"
targets = ["https://metrics.example.org/health"]
labels = { network_family = "ipv6" }
```

取值规则：

- 只接受小写的 `auto`、`ipv4`、`ipv6`。不写这个字段表示继承上一级；写空字符串或其他值会报错。
- `auto` 停止继承：该作用域不固定地址族，同时屏蔽 `PREFER_IPV4_STACK`。
- `PREFER_IPV4_STACK=true` 仍然有效，优先级最低，相当于 IPv4。环境变量只有值恰好为 `true` 时才生效。
- 全局和模块配置修改后执行重载即生效，规则见 [重载主配置](config-reload.md#地址族)。插件配置随原有的加载和更新流程生效。

生效顺序（取第一个已设置的值）：

| 位置 | 顺序 |
| --- | --- |
| 采集插件 | 实例 `ip_family` → 插件根部 `ip_family` → `global.ip_family` → `PREFER_IPV4_STACK` → 原行为 |
| 独立模块 | `global.network_overrides["模块"]` → `global.ip_family` → `PREFER_IPV4_STACK` → 原行为 |
| 主机身份 | `HOSTIP` → `agent.writer` 的有效地址族 |

`network_overrides` 可用的模块：`agent.writer`、`agent.heartbeat`、`agent.http_provider`、`agent.ibex`、`agent.upgrade`、`agent.prometheus`、`logs.http`、`logs.tcp`、`logs.kafka`、`logs.docker`、`logs.kubelet`。写了其他键会启动失败，重载时则整次重载失败。`agent.prometheus` 只作用于内置 Prometheus，不影响 `input.prometheus` 插件。

`categraf --update --update_url <url>` 不读 `config.toml`，需要时用 `--ip-family ipv4|ipv6|auto` 指定下载使用的地址族。

## 主机身份

设置了 `HOSTIP` 时直接使用。否则按 `agent.writer` 的有效地址族，对第一个 writer 地址做 UDP 探测。探测失败时，回退到同一地址族的本机网卡地址：`ipv4` 和未设置时取首个非回环、非链路本地的 IPv4 地址，`ipv6` 取首个全局单播 IPv6 地址。

如果 hostname、ident 或标签通过 `$ip` 生成，地址族变化会改变身份和时间序列。上线前应先固定 `HOSTIP`。

## strict

每个插件在 `inputs/family_capabilities.go` 中登记了能力：纯本地、已适配、仅支持 `PREFER_IPV4_STACK`、外部边界。组件不能执行配置的地址族时：

| 有效来源 | 处理 |
| --- | --- |
| 仅 `PREFER_IPV4_STACK=true` | 保持原行为并告警 |
| 全局 `ipv4`/`ipv6`，`ip_family_strict = true` | 拒绝启动该插件，日志列出插件、模式、来源和缺失能力 |
| 全局 `ipv4`/`ipv6`，`ip_family_strict = false` | 保持原行为并告警 |
| 插件、实例或模块中显式写了 `ipv4`/`ipv6` | 拒绝，`ip_family_strict = false` 也不放宽 |

使用 HTTP Provider 时，每个下发片段单独校验。校验失败的片段不启动，同插件的其他片段照常加载。被拒绝的片段如果替换了旧版本，旧版本也会停止。修正配置后，中心下发新的 checksum 即可恢复。

同一插件目录下有多个配置文件时，根部的 `ip_family` 会被拒绝，需要写到各个 `[[instances]]` 里。

## 灰度与回退

1. 先只用 `PREFER_IPV4_STACK` 验证行为没有变化。
2. 在单个实例或模块上显式设置 `ip_family`，观察日志中的 `ip_family` 行和 DNS 查询。
3. 最后设置 `global.ip_family`。

回退时删除新增的字段并重载。如果启动时设置了 `PREFER_IPV4_STACK=true`，会恢复为 IPv4 兼容行为。修改 `PREFER_IPV4_STACK` 本身仍需重启。
