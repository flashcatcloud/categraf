# Issue 1562 P1 设计方案：格式覆盖、链复用、采样与受控路由

- 日期：2026-12-29
- 状态：P1 设计方案评审中（仅文档，不含代码实现）
- 代码基线：`a10bc3e4`（已合入 P0 [PR #1566](https://github.com/flashcatcloud/categraf/pull/1566)）
- 关联需求：[Issue #1562：【Feature】为日志采集增加可配置的解析、字段处理和条件过滤](https://github.com/flashcatcloud/categraf/issues/1562)
- 前置方案：[P0 设计与演进方案](issue-1562-log-processors-plan.md)

本文基于已合入的 P0 实现（`a10bc3e4`），给出 P1 阶段的施工级设计草案，覆盖**更多解析格式、处理链组合复用、静态字典与条件采样、白名单受控 Topic 路由（支持 Kafka 与 HTTP）、脱敏后失败事件隔离输出（DLQ）**。本文仅包含设计文档，不代表代码已实现。

---

## 一、P0 落地基线与 P1 范围界定

### 1.1 P0 已落地能力（不再重复设计）

[PR #1566](https://github.com/flashcatcloud/categraf/pull/1566) 已完成以下基础能力：

- 5 个基础算子：`json`（含重复键拒绝与深度/字段预算）、`regex`（Go RE2 命名捕获，按子匹配索引跳过未参与分支）、`mutate`（`set`/`copy`/`rename`/`convert`/`mask`/`remove`/`keep`，三态 `putResult`）、`standard`（候选时间格式、`logs/level` 写入 `@status` 即归一化、`consume`、`allow_empty_message` 按事件保留）、`drop`；
- 条件树：已在 P0 一步到位支持 `and` / `or` / `not` 与 `exists` / `eq` / `in` / `regex` / `gt`~`lte`（原 Issue P1 中的 OR/NOT 已完成）；
- 命名处理链 `[logs.pipelines.<name>]`、文件项 `pipeline` / 内联 `processors`、K8s Pod 级及容器级覆盖注解；
- 单一链级 `sensitive = true` fail-closed 开关（强制 `explicit` 导出、`@raw` 仅限解析器、禁 `mutate(mask/remove)` 带 `when`、安全正文规则、diagnostic 仅收安全副本）；
- 有序交付与确认：HTTP 批内合并与有界 Ordered Commit Queue（`too_large` 有序 Drop、400/403 不提交）、Kafka `AsyncProducer` 基于 `receipt` 的真实回调有序确认、`Processor.Flush` 单消费协程串行化、Auditor `Generation` 代次防护、`RetirePod`/`awaitSource` 立即暂停与 `PauseSource` 首次 ACK 前恢复；
- `categraf logs test` 离线预览、新配置块未知键/拼写校验、低基数 Prometheus 指标（`logs/util/metrics.go`）。

### 1.2 P1 范围与 P2 边界

| 板块 | P1 交付范围 | 明确延后至 P2 |
| --- | --- | --- |
| **格式覆盖** | `logfmt`、`kv`、`csv`、`dissect`、内置 `preset` 模板（Nginx/Syslog） | `grok`（待明确 Logstash Grok 迁移需求时再按受限 Go RE2 评估）、自定义脚本/WASM 解析、多行结构化重组 |
| **规则复用** | `use` 子步骤引用、`[[logs.items]]` 的 `pipelines = [...]` 顺序组合（编译期检环 + 展平 + `sensitive` 单调校验） | 跨节点配置中心同步、动态热拉取外部模板 |
| **清洗与降噪** | `translate` 静态字典映射、`sample` 条件/一致性采样 | GeoIP、远程 HTTP/Redis 富化、跨事件聚合与去重 |
| **受控路由** | 白名单 `allowed_topics` 约束的 `route` 动态 Topic 选择（同时支持 `kafka` 与 `http`：`kafka` 投递到物理 Topic，`http` 覆写 JSON 载荷的 `topic` 字段） | 多目的地复制与分流、HTTP 动态目标 URL 路由 |
| **失败隔离** | `dead_letter`（DLQ）脱敏后失败事件隔离输出（敏感链仅允许 `metadata_only`） | 本地磁盘缓冲队列与重放（复用 [writer-persistent-queue.md](writer-persistent-queue.md)） |

---

## 二、格式覆盖：新解析算子

所有新增解析算子复用 P0 [compile.go](../logs/processor/pipeline/compile.go) 与 [run.go](../logs/processor/pipeline/run.go) 中的统一约束：

- 默认 `source = "@raw"`（支持指向已提取字符串字段做二次解析）；
- `target` 支持根工作区（默认）、嵌套业务路径或 `@tmp.<path>`；
- `overwrite` 遵循 P0 三态 `putResult`（`written` / `skipped` / `invalidParent`），`overwrite = false` 时保留原目标不报 `convert_error`；
- 统一支持 `when`、`on_error` / `on_unmatched`；
- 所有输出字段数与嵌套深度计入 `max_depth` / `max_fields` 预算；
- `sensitive = true` 下仍严格遵守“`@raw` 仅限解析算子读取”，不产生绕过路径。

### 2.1 `logfmt`

- **参数**：`source`（默认 `@raw`）、`target`、`overwrite`（默认 `true`）、`on_error`（`keep` | `drop`）。
- **实现参考**：`go.mod` 已包含间接依赖 `github.com/go-logfmt/logfmt v0.5.1`，可直接复用其状态机解码（零正则、支持引号与转义），或按相同语法封装严格解码器。
- **关键语义**：
  - 按 `key=value` 解析，裸键（如 `flag`）按空字符串还是布尔 `true` 需固定（默认同 `logfmt` 标准设为 `""`，保留字符串类型，数值/布尔后续走 `mutate.convert`）；
  - 同一输入内出现**重复键**时与 `json` 一致记 `parse_error`（避免同名字段歧义；`sensitive = true` 下触发 `sensitive_guard` 丢弃）；
  - 格式错误或超过 `max_fields` 分别记 `parse_error` / `limit_exceeded`。

### 2.2 `kv`

- **参数**：
  - `source`（默认 `@raw`）、`target`、`overwrite`（默认 `true`）
  - `field_split`（字段分隔符，默认 `" "`，编译期禁空）
  - `value_split`（键值分隔符，默认 `"="`）
  - `quote`（可选引号字符，如 `"` 或 `'`，用于包裹含分隔符的值）
  - `trim_key` / `trim_value`（可选要裁剪的字符集，如 `" "`）
  - `on_unmatched`（`continue` | `drop`，默认 `continue`）、`on_error`（`keep` | `drop`）
- **关键语义**：
  - 编译期校验 `field_split` 与 `value_split` 非空且不冲突；
  - 跳过连续空白/空段；找不到 `value_split` 的片段不中断整行（若整行未提取出任何键值则记 `unmatched`）；
  - 重复键同样记 `parse_error`；值保留为字符串，类型转换统一交由 `mutate.convert`。

### 2.3 `csv`

- **参数**：
  - `source`（默认 `@raw`）、`target`、`overwrite`（默认 `true`）
  - `columns`（必填，非空、无重复、非保留前缀的列名数组）
  - `separator`（单 ASCII 字符，默认 `","`；编译期拒绝多字符或 `\r`/`\n`/`"`）
  - `trim_space`（默认 `false`）
  - `on_column_mismatch`（`error` | `truncate` | `pad_empty`，默认 `error`）
  - `on_error`（`keep` | `drop`）
- **关键语义**：
  - 复用标准库 `encoding/csv`（支持 RFC 4180 引号转义），严格单行读取；
  - 列数与 `len(columns)` 不一致时：
    - `error`：记 `parse_error`（`sensitive = true` 下丢弃）；
    - `truncate`：截断多余列；不足仍按 `parse_error`；
    - `pad_empty`：缺失列写入空字符串 `""`（与路径缺失严格区分）。

### 2.4 `dissect`（高性能零正则模板）

- **参数**：`source`（默认 `@raw`）、`pattern`（必填定界符模板）、`target`、`overwrite`（默认 `true`）、`on_unmatched`（`continue` | `drop`，默认 `continue`）。
- **模板语法**（对齐 Logstash / Elastic Dissect 习惯，易迁移）：
  - `%{field}`：提取到下一个字面量定界符并写入 `field`；
  - `%{}`：跳过字段不保存；
  - `%{+field}` / `%{+field/sep}`：将多段按顺序拼接到同一字段（可选连接符 `sep`）；
  - `%{field->}`：跳过字段后连续出现的同种定界符（如对齐空格）。
- **编译期校验**：
  - 禁止两个占位符之间无字面量定界符（如 `%{a}%{b}`）；
  - 校验占位符字段名符合 P0 `parsePath` 语法（含点号键与 `@tmp`）；
  - `sensitive = true` 时禁止写入 `@raw`。
- **运行期**：纯 `strings.Index` 顺序扫描，无回溯、低分配，适合 Nginx / Tomcat / 自定义空格分隔访问日志。未命中定界符记 `unmatched`（非错误）。

### 2.5 内置 `preset`（P1 不引入 `grok`）

- **内置 `preset`（P1 交付）**：在 `regex` 或新 `preset` 算子中提供少量经测试、无回溯风险的常用格式模板（编译期展开为 Go RE2 或 `dissect`）：
  - `nginx_combined`、`nginx_error`
  - `syslog_rfc3164`、`syslog_rfc5424`
- **P1 明确不引入 `grok`**：包括受限 Go RE2 `grok` 在内均延后至 P2+，避免在 P1 引入模式库膨胀、维护成本以及潜在的回溯引擎依赖；常见结构化与半结构化格式由 `dissect` + `preset` + P0 `regex` 覆盖。后续仅在出现明确的 Logstash Grok 迁移需求时再重新评估，且若未来引入，仍须严格限定为 Go 标准库 RE2 编译（禁止 Oniguruma / `regexp2` 等回溯引擎），并限制模式展开深度 `<= 4` 与展开后正则总长度 `<= 8192` 字节。

---

## 三、全局处理链组合复用（`use` 与 `pipelines`）

P0 已支持单命名链 `[logs.pipelines.<name>]` 及采集项 `pipeline = "<name>"`。P1 补充**链与链之间的组合复用**，解决多服务共享同一段“基础 JSON 解析 + 公共字段清洗 + 公共脱敏”的配置重复问题。

### 3.1 两种引用形态

1. **在命名链内引用子链**：`processors` 中支持 `{ type = "use", pipeline = "<name>" }`；
2. **在文件采集项上按顺序组合**：`[[logs.items]]` 新增 `pipelines = ["base_json", "app_rules"]`（与 `pipeline`、内联 `processors`、`log_format` 互斥）。K8s Pod 注解仍只支持单一命名链名称 `categraf/logs.stdout.pipeline`，避免多链顺序在注解字符串里难以表达和排错。

### 3.2 编译期展平与环检测

- 编译期执行 **DFS 有向图环检测**（如 `A -> B -> A` 直接报错并打印完整环路径 `pipeline.A -> pipeline.B -> pipeline.A`）；
- 限制最大嵌套深度（默认 `<= 8`）与展平后总步骤数（默认 `<= 64`）；
- 编译成功后**展平为一维不可变 `[]step` 切片**，运行期零额外函数跳转或 map 查找开销；
- `categraf logs test --verbose` trace 保留来源路径，例如 `use(base_json)/step[0](id=parse)`，便于快速定位问题步骤。

### 3.3 `sensitive` 传播单调性与入口链边界

这是组合复用最重要的安全不变量，编译期强制校验：

1. **严格单调（只可升级为敏感，绝不可静默降级）**：
   - 若父链（或采集项）声明 `sensitive = true`，所有被 `use` 的子链步骤**必须按 `sensitive = true` 规则重新校验**（禁止 `mutate(mask/remove)` 带 `when`、禁止非解析算子读 `@raw`、禁止子链 `keep_raw_content = true` 或 `export.strategy = "top_level"`）；
   - 若**子链本身**声明 `sensitive = true`，则 **`sensitive = false`（或未声明）的父链禁止引用该子链**（校验直接报错，防止用户以为引了敏感子链就自动开启了全链保护，实际上父链其他步骤仍可能回填原文或走 `top_level` 泄露）；
   - 对 `[[logs.items]]` 的 `pipelines = ["a", "b", ...]` 采用完全一致的语义：末尾链视为入口链，其之前的所有链视为子链——若末尾链声明 `sensitive = true`，前置链全部按 `sensitive = true` 重新校验；若任一非末尾链声明 `sensitive = true` 而末尾链未声明，编译期直接报错。
2. **导出与路由归属入口链（已锁定硬规则）**：
   - `export`、`allowed_topics`、`dead_letter` 仅允许定义在**入口链**（或采集项内联）上；被 `use` 引用的子链若定义了这些块，编译期直接报错，消除合并冲突和隐式覆盖；
   - 对 `[[logs.items]]` 的 `pipelines = ["a", "b", ...]`，仅**最后一条链**作为入口边界允许定义 `export` / `allowed_topics` / `dead_letter`，前面的所有链均按子链约束校验（禁止定义上述块）。

### 3.4 热重载与错误隔离

- 当某子链修改失败时，所有直接或间接依赖它的父链与采集项均按 P0 [pipelines.go](../config/logs/pipelines.go) 与 [logs_agent.go](../agent/logs_agent.go) 的既有策略处理：
  - 新增项/无合法旧快照：暂停并写入 `logs/status`；
  - 明文升敏感失败：强制暂停（绝不回退旧明文）；
  - 已合法敏感项：保留上一版完整的不可变扁平快照继续运行。

---

## 四、静态字典映射（`translate`）与条件采样（`sample`）

### 4.1 `translate`（静态字典映射）

- **参数**：
  - `source`（必填，字段路径；`sensitive = true` 下禁读 `@raw`）
  - `target`（可选，默认写回 `source` 原地）
  - `dictionary`（必填，`map[string]string`，键值均按字符串精确匹配，上限 `max_entries = 1024`）
  - `fallback`（可选，未命中字典时的默认值；未配置则保留原值/不写入 `target`）
  - `ignore_missing`（默认 `true`）、`overwrite`（默认 `true`，遵循三态 `putResult`）
  - `when`、`on_error`
- **关键语义**：启动/重载时构建只读 `map[string]string`，运行期 O(1) 查找、零分配；标量先转字符串查表（对象/数组跳过或按 `on_error` 处理）。

### 4.2 `sample`（条件与一致性采样）

- **参数**：
  - `rate`（必填，浮点 `(0, 1]`；`1` 表示全保留，编译期拒绝 `<= 0` 或 `> 1` 及 `NaN`/`Inf`）
  - `mode`（`"counter"` | `"hash"`，默认 `"counter"`）
  - `key_field`（`mode = "hash"` 时必填，如 `@trace_id` 或 `trace_id`；`sensitive = true` 下禁读 `@raw`）
  - `on_missing_key`（`"keep"` | `"drop"` | `"fallback_counter"`，默认 `"keep"`）
  - `when`（可选，仅对命中条件的事件执行采样，例如只采样 `2xx` 请求而 `5xx` 100% 保留）
- **关键语义**：
  - `counter` 模式：使用确定性无锁累积计数器（或固定步长），**单管线内行为可预测、便于单元测试复现**，无需引入随机源锁竞争；
  - `hash` 模式：使用 FNV-1a 64-bit 计算 `hash(key) / 2^64 < rate`，保证同一 `trace_id` / `request_id` 的所有日志要么全留、要么全丢；
  - 被采样丢弃的事件走 P0 **Drop Marker** 有序推进文件位点，计入 `categraf_logs_processor_events_total{result="dropped"}` 与 `categraf_logs_processor_dropped_total{reason="sampled"}`。

---

## 五、白名单受控 Topic 路由（`route`，支持 Kafka 与 HTTP）

### 5.1 安全原则

- **绝不允许日志字段值直接拼装 Topic 名**（防止异常或恶意日志污染 Kafka 集群创建大量垃圾 Topic，或越权写入其他业务/HTTP 路由 Topic）。
- 必须在入口链显式声明静态白名单 **`allowed_topics = [...]`**。

### 5.2 配置与执行语义

- **链级字段**：`allowed_topics = ["logs-access", "logs-error", "logs-dlq"]`（编译期去重、禁空）。
- **算子 `type = "route"`**：
  - `rules`：有序条件列表 `[ { when = <cond>, topic = "<topic>" }, ... ]`；
  - 首条匹配规则生效并写入内部槽位 `@topic`；未命中时保持原 `@topic`（最终回退 `item.topic` → `logs.topic`）；
  - 编译期强制校验每条 `rule.topic` 均在 `allowed_topics` 中；
  - 支持给 `route` 本身加 `when`。
- **传输范围与行为差异**：同时支持 **`send_type = "kafka"`** 与 **`send_type = "http"`**（`tcp` / `proto` 仍在校验期报错拒绝）。
  - `kafka`：`jsonEncoder` 写入载荷 `topic` 字段，Kafka `destination` 据此投递至对应的物理 Kafka Topic；
  - `http`：仅将上报 JSON 载荷中的顶层 `"topic"` 字段改写为命中的白名单值，供 HTTP 日志服务端按 `topic` 字段分流；**不修改 HTTP 请求的目标 URL（`send_to`）**，也不引入动态 Endpoint 或按 Topic 拆分连接池。
- **编码与保留字段保护**：
  - `logs/message.Message` 新增内部字段 `TargetTopic string`（不序列化进用户扩展字段）；
  - Kafka 与 HTTP 共用的 `jsonEncoder` 按优先级 **`msg.TargetTopic > item.topic > logs.topic`** 写入载荷的 `"topic"` 字段；
  - `export.fields` 仍硬性禁止写入保留字段 `topic` 与 `msg_key`（维持 P0 保护）。
- **有序确认兼容**：
  - Kafka：`AsyncProducer` 现有的 `receipt` 序号模型本身与 Topic 无关，同一管线向多个物理 Topic 交错发送时，仍严格按连续成功前缀推进 `auditor`；
  - HTTP：改写 `topic` 后的 JSON 载荷仍进入同一 `BatchStrategy` 批次，复用 P0 有界 Ordered Commit Queue 推进位点（无需按 Topic 拆批）。
- **低基数指标**：`categraf_logs_processor_routed_total{outcome}`，`outcome` 仅取 `"matched"` | `"default"`（**严禁将 topic 名作为指标标签**）。

---

## 六、脱敏后失败事件隔离输出（`dead_letter` / DLQ）

### 6.1 配置结构（链级）

```toml
[logs.pipelines.<name>.dead_letter]
enable = true
topic = "logs-dlq"                                      # 必须在 allowed_topics 中，支持 kafka 与 http
include_errors = ["parse_error", "convert_error", "limit_exceeded"]  # 默认值，不含 filtered/sampled
mode = "metadata_only"                                  # "metadata_only" | "redacted_raw"
max_body_bytes = 4096                                   # 仅 redacted_raw 生效
```

### 6.2 敏感保护硬红线

| 处理链模式 | 允许的 `dead_letter.mode` | 实际发送到 DLQ 的内容 |
| --- | --- | --- |
| **`sensitive = true`** | 默认关闭；开启时**仅允许 `metadata_only`**（配置 `redacted_raw` 校验期直接报错） | `message` 固定为 `""`，不携带任何 `@raw`、未脱敏中间值或导出业务字段；仅附带来源元数据、`dlq_error_kind`、`dlq_step_id`、`status`、`timestamp` |
| **`sensitive = false`** | `metadata_only` 或 `redacted_raw` | `redacted_raw` 发送前置 `mask_sequences` 处理后的 `@raw`（按 `max_body_bytes` UTF-8 安全截断），并附带 `dlq_error_kind`、`dlq_step_id` |

### 6.3 投递、位点与指标

- **同一有序发送链路**：DLQ 事件只是把目标 Topic 改为 `dead_letter.topic` 后继续送入同一 `Sender`，**只有 DLQ 消息确认发送成功后才推进 `auditor` 位点**：
  - `kafka`：投递至物理 `dead_letter.topic`，通过既有 `receipt` 确认回调有序推进 `auditor`；
  - `http`：仍 POST 至同一 `send_to` URL，载荷顶层 JSON `"topic"` 设为 `dead_letter.topic`，与正常日志共用同一 `BatchStrategy` 有界 Ordered Commit Queue；遇到 400/403 不可重试错误同样暂停推进位点（不会丢弃失败事件）；
- **自身超限**：若 DLQ 载荷仍超过 `batch_max_content_size`，按 `too_large` 丢弃计数并走有序 Drop Marker；
- **不递归进 DLQ**：DLQ 消息本身不再重新进入处理链；
- **低基数指标**：`categraf_logs_processor_dlq_total{reason}`（固定枚举 `parse_error` / `convert_error` / `limit_exceeded`）。

---

## 七、完整配置示例（TOML）

### 示例 1：Nginx `dissect` + `translate` + `sample` + 白名单 `route`

```toml
[logs.pipelines.nginx_dissect]
sensitive = false
allowed_topics = ["nginx-access", "nginx-error"]

  [[logs.pipelines.nginx_dissect.processors]]
  id = "parse"
  type = "dissect"
  pattern = '%{client_ip} - - [%{ts}] "%{method} %{path} %{proto}" %{status} %{bytes} %{elapsed_ms}'

  [[logs.pipelines.nginx_dissect.processors]]
  id = "cast"
  type = "mutate"
  convert = { status = "int", bytes = "int", elapsed_ms = "float" }

  [[logs.pipelines.nginx_dissect.processors]]
  id = "status_class"
  type = "translate"
  source = "method"
  target = "@tmp.method_norm"
  dictionary = { GET = "read", HEAD = "read", POST = "write", PUT = "write" }
  fallback = "other"

  [[logs.pipelines.nginx_dissect.processors]]
  id = "sample_2xx"
  type = "sample"
  when = { field = "status", gte = 200, lt = 300 }
  rate = 0.1
  mode = "counter"

  [[logs.pipelines.nginx_dissect.processors]]
  id = "route_by_status"
  type = "route"
  rules = [
    { when = { field = "status", gte = 500 }, topic = "nginx-error" },
    { when = { field = "status", lt = 500 }, topic = "nginx-access" },
  ]

  [[logs.pipelines.nginx_dissect.processors]]
  id = "map_std"
  type = "standard"
  timestamp = "ts"
  timestamp_format = ["02/Jan/2006:15:04:05 -0700"]
  consume = true

  [logs.pipelines.nginx_dissect.export]
  strategy = "top_level"
  exclude = ["client_ip"]
```

> 说明：上述 `route` 处理链在 `send_type = "kafka"` 与 `send_type = "http"` 下表现一致——`kafka` 下路由至物理 Topic `nginx-access` / `nginx-error`；`http` 下仍 POST 至配置的 `send_to` URL，仅将 JSON 载荷中的顶层 `"topic"` 改写为 `nginx-access` / `nginx-error`，由 HTTP 日志服务端按字段分流。

### 示例 2：`use` 子链复用 + `logfmt` + `sensitive = true` + `metadata_only` DLQ

```toml
[logs.pipelines.base_logfmt]
  [[logs.pipelines.base_logfmt.processors]]
  id = "parse"
  type = "logfmt"

  [[logs.pipelines.base_logfmt.processors]]
  id = "drop_secrets"
  type = "mutate"
  remove = ["token", "secret"]

[logs.pipelines.payment_logfmt]
sensitive = true
allowed_topics = ["payment-dlq"]

  [[logs.pipelines.payment_logfmt.processors]]
  id = "reuse_base"
  type = "use"
  pipeline = "base_logfmt"

  [[logs.pipelines.payment_logfmt.processors]]
  id = "sample_trace"
  type = "sample"
  when = { field = "lvl", eq = "INFO" }
  mode = "hash"
  key_field = "trace_id"
  rate = 0.2
  on_missing_key = "keep"

  [[logs.pipelines.payment_logfmt.processors]]
  id = "map_std"
  type = "standard"
  message = "msg"
  level = "lvl"
  timestamp = "ts"
  trace_id = "trace_id"

  [logs.pipelines.payment_logfmt.export]
  strategy = "explicit"
  fields = { order_id = "order_id" }

  [logs.pipelines.payment_logfmt.dead_letter]
  enable = true
  topic = "payment-dlq"
  mode = "metadata_only"
```

### 示例 3：`csv` + `kv` 解析

```toml
[logs.pipelines.audit_csv]
sensitive = false

  [[logs.pipelines.audit_csv.processors]]
  id = "parse_csv"
  type = "csv"
  columns = ["ts", "app", "detail"]
  separator = ","
  on_column_mismatch = "error"

  [[logs.pipelines.audit_csv.processors]]
  id = "parse_detail"
  type = "kv"
  source = "detail"
  field_split = " "
  value_split = "="
  quote = '"'
  target = "@tmp.kv"

  [[logs.pipelines.audit_csv.processors]]
  id = "promote"
  type = "mutate"
  copy = { action = "@tmp.kv.action", code = "@tmp.kv.code" }

  [[logs.pipelines.audit_csv.processors]]
  id = "map_std"
  type = "standard"
  message = "action"
  timestamp = "ts"
```

---

## 八、与 P0 现有模块对接清单及兼容性

| 模块 | P1 增量改动 |
| --- | --- |
| [config/log_processors.go](../config/log_processors.go) | `resemblesProcessorKey` 补齐 `pipelines`、`allowed_topics`、`dead_letter` 等新键，继续拦截拼写错误 |
| [config/logs/integration_config.go](../config/logs/integration_config.go)、[config/logs/pipelines.go](../config/logs/pipelines.go) | 新增 `Pipelines []string`（与 `Pipeline`/`Processors`/`LogFormat` 互斥）；`NewPipelines` 支持多遍/DFS 编译展平与依赖反向报错 |
| [logs/processor/pipeline/compile.go](../logs/processor/pipeline/compile.go) | `options` 白名单扩展 `logfmt`、`kv`、`csv`、`dissect`、`preset`、`use`、`translate`、`sample`、`route`；新增 `allowed_topics`、`dead_letter` 严格未知键校验 |
| [logs/processor/json.go](../logs/processor/json.go)、[logs/message/message.go](../logs/message/message.go) | `Message` 增加 `TargetTopic` 与 `DLQ` 标记；Kafka 与 HTTP 共用的 `jsonEncoder` 优先级为 `msg.TargetTopic > item.topic > logs.topic`，仍硬性保护保留字段 |
| [logs/processor/metrics.go](../logs/processor/metrics.go) | 新增 `categraf_logs_processor_routed_total{outcome}`、`categraf_logs_processor_dlq_total{reason}`，并在 `dropped_total` 新增 `sampled` 原因枚举 |
| [logs/preview/preview.go](../logs/preview/preview.go) | 预览输出保留/路由后的最终 `topic` 与 DLQ 产出标记（`sensitive = true` 下同样隐藏敏感原文），不发网络、不写位点 |

**上线门禁沿用 P0 §4.14**：旧版 Agent 会忽略新字段；启用 P1 新算子、`pipelines`、`route` 或 `dead_letter` 前，须确认目标节点及可调度 K8s 节点 DaemonSet 已升级到支持 P1 的版本。

---

## 九、P1 实施分阶段计划与已确认设计决策

### 9.1 拆分为 3 个独立 PR 实施

| 阶段 | 交付内容 | 验证重点 |
| --- | --- | --- |
| **P1-M1 · 新解析算子** | `dissect`、`logfmt`、`kv`、`csv`、内置 `preset`（不含 `grok`） | 各格式正常/异常/引号转义/重复键/列不匹配/预算超限/`sensitive` 单测；`dissect` vs `regex` 吞吐与分配 `Benchmark` |
| **P1-M2 · 组合复用、字典与采样** | `use` / `pipelines`（DFS 检环、展平、`sensitive` 单调校验）、`translate`、`sample`（`counter` / `hash` + Drop Marker） | 环检测、嵌套上限、敏感单调降级拒绝、子链热重载失效隔离、采样率与 `trace_id` 一致性及位点推进 |
| **P1-M3 · 受控路由与 DLQ** | `allowed_topics`、`route`、`dead_letter`（`metadata_only` / `redacted_raw`）、低基数指标、`categraf logs test` 预览与示例文档 | 非白名单拒绝、TCP/Proto 拒绝、敏感链拒绝 `redacted_raw`、Kafka 异步多物理 Topic 乱序回调确认与 HTTP 载荷 `topic` 覆写（URL 不变）双传输验证、DLQ 400/403 暂停不丢位点、预览零泄露 |

### 9.2 已确认的 4 项设计决策

1. **`grok` 范围**：P1 仅落地 `dissect` + 内置 `preset`（`nginx_combined` / `nginx_error` / `syslog_rfc3164` / `syslog_rfc5424`），不引入 `grok`；后续若有明确 Logstash Grok 迁移需求再按受限 Go RE2 评估。
2. **子链 `export` / 路由 / DLQ 限制**：被 `use` 引用的子链（以及 `pipelines = [...]` 中非末尾子链）强制禁止定义 `export`、`allowed_topics`、`dead_letter`，仅由入口链统一定义，编译期校验拦截。
3. **`route` 与 `dead_letter` 协议范围**：同时支持 `send_type = "kafka"` 与 `send_type = "http"`（共享 `allowed_topics` 静态白名单，`tcp` / `proto` 拒绝）；Kafka 路由至物理 Topic，HTTP 仅覆写 JSON 载荷中的 `"topic"` 字段（不改变目标 URL），由 HTTP 日志服务端按字段分流。
4. **敏感链 `dead_letter` 策略**：`sensitive = true` 下默认关闭，开启时仅允许 `mode = "metadata_only"`（配置 `redacted_raw` 校验期报错）；`sensitive = false` 允许 `metadata_only` 或 `redacted_raw`。
