# Issue 1562 P1 设计方案：格式覆盖、链复用、采样与受控路由

- 设计日期：2026-12-29，交付完成于 2026-12-30
- 进度：[方案 #1567](https://github.com/flashcatcloud/categraf/pull/1567)、[M1 #1568](https://github.com/flashcatcloud/categraf/pull/1568)、[M2 #1569](https://github.com/flashcatcloud/categraf/pull/1569)、[M3 #1570](https://github.com/flashcatcloud/categraf/pull/1570) 均已合入。多目的地交付见 [P2 方案](issue-1562-log-processors-p2-plan.md)。
- 代码基线：`a10bc3e4`（已合入 P0 [PR #1566](https://github.com/flashcatcloud/categraf/pull/1566)）
- 已关闭的需求：[Issue #1562：【Feature】为日志采集增加可配置的解析、字段处理和条件过滤](https://github.com/flashcatcloud/categraf/issues/1562)
- 前置方案：[P0 设计与演进方案](issue-1562-log-processors-plan.md)

本文记录已交付的 P1 能力，覆盖**更多解析格式、处理链组合复用、静态字典与条件采样、白名单受控 Topic 路由（支持 Kafka 与 HTTP）、失败事件元数据隔离输出（DLQ）**。配置见[日志采集说明](../logs/README.md)，各里程碑的实测数据见[验收记录](issue-1562-log-acceptance.md)。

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

| 板块 | P1 交付范围 | 后续交付与范围外事项 |
| --- | --- | --- |
| **格式覆盖** | `logfmt`、`kv`、`csv`、`dissect`、内置 `preset` 模板（Nginx/Syslog）、受限 Go RE2 `grok` | 自定义脚本/WASM 解析、多行结构化重组 |
| **规则复用** | `[logs.fragments.<name>]` 独立复用片段、`use` 片段引用、`[[logs.items]]` 合成入口 `pipelines = [...]`（编译期检环 + 展平 + 入口隔离 + 敏感策略统一重验） | 跨节点配置中心同步、动态热拉取外部模板 |
| **清洗与降噪** | `translate` 静态字典映射、`sample` 条件/一致性采样（`xxhash/v2` + 来源级 `counter`） | GeoIP、远程富化、跨事件聚合与去重由 [#1575](https://github.com/flashcatcloud/categraf/issues/1575) 跟踪 |
| **受控路由** | 白名单 `allowed_topics` 约束的 `route` 动态 Topic 选择（同时支持 `kafka` 与 `http`：`kafka` 投递到物理 Topic，`http` 覆写 JSON 载荷的 `topic` 字段） | P2 已交付异步 Kafka 复制与分流。HTTP 动态 URL 路由未开放 |
| **失败隔离** | `dead_letter`（DLQ）失败事件隔离输出（P1 统一仅支持 `metadata_only`，不附带原始正文） | P2 已交付独立的[日志磁盘队列与重放](issue-1562-log-spool-plan.md)。带原文的失败回放未开放 |

---

## 二、格式覆盖：新解析算子

所有新增解析算子复用 P0 [compile.go](../logs/processor/pipeline/compile.go) 与 [run.go](../logs/processor/pipeline/run.go) 中的统一约束：

- 默认 `source = "@raw"`（支持指向已提取字符串字段做二次解析）；
- `target` 支持根工作区（默认）、嵌套业务路径或 `@tmp.<path>`；
- `overwrite` 遵循 P0 三态 `putResult`（`written` / `skipped` / `invalidParent`），`overwrite = false` 时保留原目标不报 `convert_error`；
- 统一支持 `when`、`on_error`，仅有未匹配结果的 `kv`、`dissect`、`preset` 和 `grok` 支持 `on_unmatched`；
- 所有输出字段数与嵌套深度计入 `max_depth` / `max_fields` 预算；
- **`@raw` 在所有模式（含 `sensitive = false` 与 `sensitive = true`）下均严格只读**，且任何解析器或算子均不得写入内部非公开槽位（如私有路由目标）；
- `sensitive = true` 下仍严格遵守“`@raw` 仅限解析算子读取”，不产生绕过路径。

### 2.1 `logfmt`

- **参数**：`source`（默认 `@raw`）、`target`、`overwrite`（默认 `true`）、`on_error`（`keep` | `drop`）。
- `logfmt` 与 `kv` 共用[单行扫描器](../logs/processor/pipeline/delimited.go)，直接处理已分帧的日志，支持引号和转义。
- **关键语义**：
  - 按 `key=value` 解析，裸键（如 `flag`）和空值均得到空字符串。数值或布尔转换使用 `mutate.convert`。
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
  - 所有模式下禁止写入 `@raw`（`@raw` 全模式只读），且禁止写入非公开内部槽位（如路由目标）。
- **运行期**：纯 `strings.Index` 顺序扫描，无回溯、低分配，适合 Nginx / Tomcat / 自定义空格分隔访问日志。未命中定界符记 `unmatched`（非错误）。

### 2.5 内置 `preset`

- **内置 `preset`（P1 交付）**：在 `regex` 或新 `preset` 算子中提供少量经测试、无回溯风险的常用格式模板（编译期展开为 Go RE2 或 `dissect`）：
  - `nginx_combined`、`nginx_error`
  - `syslog_rfc3164`、`syslog_rfc5424`

### 2.6 受限 Go RE2 `grok`（P1-M1 范围调整，见 [#1568](https://github.com/flashcatcloud/categraf/pull/1568)）

- `pattern` 必填，`%{NAME:field}` 提取字符串，`%{NAME}` 只匹配。至少有一个命名字段，默认按子串搜索。嵌套目标用 `target`，类型转换用 `mutate.convert`。
- 内置 `IP`、`IPV4`、`IPV6`、`PORT`、`WORD`、`DATA`、`GREEDYDATA`、`URI`、`URIPATH`、`HTTPDATE`、`TIMESTAMP_ISO8601`、`NUMBER`、`INT`、`LOGLEVEL`。可选 `patterns` 仅在当前算子内生效，最多 64 条。
- 编译期检查所有定义。模式名和字段名符合 `[A-Za-z_][A-Za-z0-9_]*`。拒绝内置名覆盖、未知引用、循环、重复字段和原生命名捕获。引用深度含内置模式最多 4 层，展开后含生成的分组最多 8192 字节，展开过程中即检查预算。
- 仅使用 Go 标准库 `regexp` 编译，不引入回溯引擎。运行期复用 `regex` 提取、字段预算及未匹配策略，配置示例见 [logs/README.md](../logs/README.md#受限-grok)。

---

## 三、全局处理链组合复用（`[logs.fragments.<name>]`、`use` 与 `pipelines`）

P0 已支持单命名入口链 `[logs.pipelines.<name>]` 及采集项 `pipeline = "<name>"`。P1 通过引入**独立的复用片段块 `[logs.fragments.<name>]`** 解决多服务共享“基础解析 + 公共字段清洗 + 公共脱敏”的配置重复问题，同时从结构上彻底杜绝复用片段被误当入口绑定导致的原文泄露风险。

### 3.1 独立复用片段与两种引用形态

- **独立片段块 `[logs.fragments.<name>]`**：
  - 仅允许声明 `processors` 与可选的 `sensitive = true` 标记；
  - 结构上禁止 `export`、`allowed_topics`、`dead_letter`、`keep_raw_content` 以及 `max_depth` / `max_fields` / `max_output_bytes` 等入口级字段；
  - **禁止作为独立入口绑定**：文件采集项 `pipeline = "<name>"`、K8s Pod 注解 `categraf/logs.stdout.pipeline` 以及 `categraf logs test --pipeline` 均不得选择片段名（编译/绑定期直接报错），避免像 `base_logfmt` 这类只删除密钥但未声明 `sensitive = true` 或安全正文的片段被误当入口运行时把含密钥的整行原文直接发出。
  - **片段敏感声明提示**：普通（非 `sensitive`）片段内的 `mutate.remove` 只会修改解析后的字段树，**不会**阻止入口缺少 `@body` 时回填整行原文；因此用于移除密钥/凭据的复用片段应显式声明 `sensitive = true`，以便误放入非敏感 `pipelines = [...]` 合成入口时在编译期直接拦截。
- **两种引用形态**：
  1. **在入口链或片段内引用片段**：`processors` 中支持 `{ type = "use", fragment = "<name>" }`（仅引用 `[logs.fragments.<name>]`；**P1 禁止 `use` 携带 `when`**，防止外层条件绕过敏感链内原本无条件的 `mutate(mask/remove)`）。
  2. **在文件采集项上形成合成入口**：`[[logs.items]]` 新增 `pipelines = ["base_json", "app_rules"]`（按顺序引用一个或多个 `[logs.fragments.<name>]`），此时该采集项本身作为**合成入口**，允许在采集项上声明 `sensitive`、`export`、`keep_raw_content`、`max_depth`、`max_fields`、`max_output_bytes`、`allowed_topics` 与 `dead_letter`；拒绝空列表 `pipelines = []`，且与 `pipeline`、内联 `processors`、`log_format` 互斥。K8s Pod 注解仍只支持单一入口链 `[logs.pipelines.<name>]`（不能绑定 `fragments`）。

### 3.2 编译期展平与环检测

- 编译期对 `fragment -> fragment` 引用图执行 **DFS 有向图环检测**（如 `A -> B -> A` 直接报错并打印完整环路径 `fragment.A -> fragment.B -> fragment.A`）；
- 限制最大嵌套深度（默认 `<= 8`）与展平后总步骤数（默认 `<= 64`）；
- 编译成功后**展平为一维不可变 `[]step` 切片**，运行期零额外函数跳转或 map 查找开销；
- 每个展平步骤保留完整来源路径（例如 `use(base_logfmt)/step[0](id=parse)`），同时服务于 `categraf logs test --verbose` trace 和 DLQ 的 `dlq_step_path`，避免不同片段内步骤 `id` 重复导致排障歧义。

### 3.3 入口权限隔离与 `sensitive` 单调校验

这是组合复用最重要的安全不变量，编译期强制校验：

1. **入口与片段硬隔离（已锁定硬规则）**：
   - `[logs.fragments.<name>]` 仅允许包含步骤列表及可选 `sensitive = true`，禁止定义 `export`、`allowed_topics`、`dead_letter`、`keep_raw_content` 与限额字段；
   - `export`、`allowed_topics`、`dead_letter` 及限额仅归属入口链 `[logs.pipelines.<name>]` 或采集项（内联 / `pipelines = [...]` 合成入口）。
2. **展平后按最终入口策略统一重验与 `sensitive` 严格单调**：
   - 若入口链或合成入口声明 `sensitive = true`，展平后的**全部片段步骤必须按 `sensitive = true` 规则重新校验**（禁止 `mutate(mask/remove)` 带 `when`、禁止非解析算子读 `@raw`），并且**安全正文规则在整条展平链上统一检查一次**；
   - 若任意被引用片段自身声明 `sensitive = true`，则 **`sensitive = false`（或未声明）的入口禁止引用该片段**（编译期直接报错，绝不静默降级）。

### 3.4 热重载与错误隔离（含撤销白名单保护）

- 当某片段或入口链修改失败时，所有直接或间接依赖它的入口链与采集项均按 P0 [pipelines.go](../config/logs/pipelines.go) 与 [logs_agent.go](../agent/logs_agent.go) 的既有策略处理：
  - 新增项/无合法旧快照：暂停并写入 `logs/status`；
  - 明文升敏感失败：强制暂停（绝不回退旧明文）；
  - **撤销白名单防回退**：仅当旧快照中**全部可达目标**（含旧 `route` 规则目标、旧 `dead_letter.topic` **以及旧的非空静态 `old.Config.Topic` / `item.topic`**）**仍在新版 `allowed_topics` 允许范围内**时，才允许复用旧快照；若任一可达目标被撤销或无法确认（例如新版白名单无法解析/生效，或片段编译失败且新配置已撤销旧静态默认 `item.topic`），强制暂停该采集项，**绝不继续向已撤销的 Topic 发送数据**。同时明确热重载边界：已在旧 Sender 队列中的在途消息按 P0 停机/重载语义继续排空，重载后新读取的消息严格服从暂停/撤销结论，绝不发往已撤销目标；
  - 已合法且全部可达目标仍获新版允许的快照：保留上一版完整的不可变扁平快照继续运行。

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
  - `counter` 模式：使用确定性无锁累积计数器（或固定步长），**状态归属每个采集项实例（`LogSource`）**而非多来源共享的不可变 `Pipeline` 快照，避免多个文件/容器共用同一条命名链时互相影响；热重载重建采集项/采样器时确定性重置；
  - `hash` 模式：复用仓库已有直接依赖 **`github.com/cespare/xxhash/v2`**（`xxhash.Sum64String`），**不使用 FNV-1a**（FNV-1a 对连续/递增 ID 存在严重高位偏差，例如 `i = 1..10000`、`rate = 0.1` 时，对 `fmt.Sprintf("%032x", i)` 的 FNV-1a / xxHash64 分别保留 `0` / `1028` 条，对 `fmt.Sprintf("%016x", i)` 分别为 `1536` / `1009` 条）：
    - 固定键字节表示：字符串原样 UTF-8，数值/布尔按标准十进制/`strconv` 文本序列化后再调用 `xxhash.Sum64String(key)`；
    - 阈值判定：`rate == 1.0` 全保留，其余按精确 `uint64` 阈值比较（`hash < threshold`），具体测试向量（含 `%032x`、`%016x`、`req-%08d` 与随机 ID）纳入 P1-M2 验收；
    - 一致性范围说明：“同一 `trace_id` 全留或全丢”**仅适用于命中同一 `when` 条件、且 `key_field` 与 `rate` 相同的事件**（例如 `ERROR` 日志会绕过带 `when = { field = "lvl", eq = "INFO" }` 的采样步骤）。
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
  - **展平后整链最多允许一个 `route` 算子**（编译期拒绝出现多个 `route`），首条匹配规则生效并写入**私有内部结果字段**（如 `event`/`Result` 上的 `targetTopic`）；
  - **不注册通用可写路径（禁止 `@topic` 出现在 `parsePath` 中）**：严禁 `mutate`、`dissect`、`translate` 等任意算子写入路由目标，防止日志字段值绕过白名单污染目标 Topic；同时重申 `@raw` 在所有模式下只读；
  - 编译期强制校验每条 `rule.topic` 均在 `allowed_topics` 中；
  - 支持给 `route` 本身加 `when`；
  - **未命中默认值与 Pod `topic` 注解信任边界**：未命中时回退静态默认值 `item.topic` → `logs.topic`。凡入口链配置了 `allowed_topics`，任何非空的静态 `item.topic`（含 K8s Pod 注解 `categraf/logs.stdout.topic`）在绑定/编译期**也必须属于 `allowed_topics`**，否则拒绝绑定；`item.topic` 为空时回退至集群级可信配置 `logs.topic`。
- **热重载白名单撤销保护**：详见 §3.4，撤销白名单导致重载失败时，回退检查必须覆盖旧快照**全部可达目标（`route`、`dead_letter` 与旧的非空静态 `item.topic`）**；任一目标被撤销或无法确认时禁止回退并直接暂停采集项（已在途旧消息按 P0 语义排空，重载后新读取消息绝不发往已撤销目标）。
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

## 六、失败事件隔离输出（`dead_letter` / DLQ）

### 6.1 配置结构（入口链级）

```toml
[logs.pipelines.<name>.dead_letter]
enable = true
topic = "logs-dlq"                                      # 必须在 allowed_topics 中，支持 kafka 与 http
include_errors = ["parse_error", "convert_error", "limit_exceeded"]  # 默认值，不含 filtered/sampled/missing_safe_body
mode = "metadata_only"                                  # P1 唯一允许模式（默认 metadata_only，其他值编译期报错）
```

> 说明：由于前置整行 `mask_sequences` 不会覆盖处理链内的字段级 `mutate(mask/remove)`，即使在普通链中把处理后的“原文”送进 DLQ 仍可能泄露已被字段级删除的敏感键。因此 **P1 无论 `sensitive = true` 或 `false`，统一仅支持 `mode = "metadata_only"`**；带原文的失败回放模式延后至 P2+，且须使用不含误导性的命名并要求显式授权确认。

### 6.2 唯一去向矩阵与 `metadata_only` 零泄露构造

每个源位点（offset）严格遵循**唯一去向原则**：最终只产生**正常消息 / DLQ 消息 / 本地 Drop Marker** 三者之一。DLQ 的触发判定为：**事件最终被丢弃，且其根因错误位于 `include_errors` 中**（避免单看 `r.Error` 抢走 `on_error = "keep"` 事件，也避免单看 `r.Drop` 漏掉敏感链的 `sensitive_guard`）。

| 事件结果 / 场景 | P0/P1 内部状态 | 最终去向（DLQ 开启时） |
| --- | --- | --- |
| 普通链解析/转换失败且 `on_error = "keep"` | `r.Error != ""`, `r.Drop == ""` | **正常消息**（不进 DLQ） |
| 主动 `drop` / `on_unmatched = "drop"` / `sample` 命中 | `Drop = "filtered"` / `"sampled"` | **本地 Drop Marker**（不进 DLQ） |
| 处理链失败且根因在 `include_errors`（含敏感链 `Drop = "sensitive_guard"` 且根因 `r.Error` 为 `parse_error` / `convert_error` / `limit_exceeded`） | 最终丢弃 + 根因命中 `include_errors` | **1 条 DLQ 消息**（替换正常投递） |
| 编码失败（`convert_error`）或编码后超过 `max_output_bytes`（`limit_exceeded`）且命中 `include_errors` | 编码阶段失败 | **1 条 DLQ 消息**（从空载荷按白名单重新构造，零业务字段/`trace_id`/原文残留） |
| 敏感链无前置解析错误、仅缺安全正文（根因 `missing_safe_body`） | `Drop = "sensitive_guard"`, 根因 `missing_safe_body` | 默认**本地 Drop Marker**（可在 `include_errors` 中显式加入） |
| 根因不在 `include_errors` 或 DLQ 未开启 | 最终丢弃 | **本地 Drop Marker** |

**`metadata_only` 构造规则（业务元数据白名单与传输字段分离）**：强制从全新空载荷构建，绝不复用原 `Message.Exported`、`ExtraFields` 或正文：
- **业务元数据白名单**：
  - `message` 固定为 `""`；
  - 绝不包含 `@raw`、任何中间变量、导出业务字段、`trace_id` / `span_id`；
  - 仅写入来源元数据（`agent_hostname`、`fcservice`、`fcsource`、`fctags`）、`dlq_error_kind`、`dlq_step_path`（展平后的来源步骤路径，如 `use(base_logfmt)/step[0](id=parse)` 或 `encode`，避免片段内步骤 ID 重复）、`status` 与 `timestamp`。
- **传输字段**：
  - `topic`：Kafka 与 HTTP 均固定写入 `dead_letter.topic`；
  - `msg_key`（仅 Kafka）：按 P0 来源键生成规则（`hostname + "/" + msg.Origin.GetIdentifier()`，见 [json.go](../logs/processor/json.go)）或独立的安全非空键显式填充；**严禁缺省 `msg_key` 回退至 `d.apiKey` 凭据兜底**（避免空 `api_key` 触发 `Message (key) must not be nil`，或将凭据泄露为 Kafka record key）。

### 6.3 投递、大小检查、不可重试错误与位点

- **同一有序发送链路**：DLQ 事件把目标 Topic 设为 `dead_letter.topic` 后继续送入同一 `Sender`，**只有 DLQ 消息确认发送成功后才推进 `auditor` 位点**：
  - `kafka`：投递至物理 `dead_letter.topic`，通过既有 `receipt` 确认回调有序推进 `auditor`；
  - `http`：仍 POST 至同一 `send_to` URL，载荷顶层 JSON `"topic"` 设为 `dead_letter.topic`，与正常日志共用同一 `BatchStrategy` 有界 Ordered Commit Queue；
- **提交前统一大小检查（补齐 Kafka 缺口）**：
  - `http`：复用现有 `batch_strategy.go` 的 `batch_max_content_size` 检查；
  - `kafka` 异步路径（[batch_strategy.go](../logs/sender/batch_strategy.go) 中 `s.submit != nil` 分支目前会在大小检查前直接返回）与同步路径（[stream_strategy.go](../logs/sender/stream_strategy.go) 目前无大小检查）：P1 必须在提交前统一检查最终编码大小，超限时计 `too_large` 并走有序 Drop Marker；
- **不可重试错误分类**：
  - `http`：沿用现有 400/403 不可重试错误暂停位点逻辑；
  - `kafka`：扩展 [destination.go](../logs/client/kafka/destination.go) 与 [sender.go](../logs/sender/sender.go)（P0 目前把全部 Kafka 错误包装为可重试），区分**本地超限**、**Broker 不可重试拒绝**（如 Sarama `ErrTopicAuthorizationFailed`、`ErrInvalidTopic`、`ErrMessageSizeTooLarge` → 暂停推进位点，不无限重试也不丢弃消息）与**可重试瞬时错误**；
- **严禁越位提交**：当前序 DLQ 消息失败/暂停时，后序已 ACK 的正常消息绝不能越过它推进 `auditor`；停机干净退出，配置修复重启/重载后可继续恢复；
- **不递归进 DLQ**：DLQ 消息本身不再重新进入处理链；
- **低基数指标**：`categraf_logs_processor_dlq_total{reason}`（固定枚举 `parse_error` / `convert_error` / `limit_exceeded` / `missing_safe_body`）。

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

### 示例 2：`[logs.fragments.<name>]` + `use` 复用 + `logfmt` + `sensitive = true` + `metadata_only` DLQ

```toml
[logs.fragments.base_logfmt]
sensitive = true

  [[logs.fragments.base_logfmt.processors]]
  id = "parse"
  type = "logfmt"

  [[logs.fragments.base_logfmt.processors]]
  id = "drop_secrets"
  type = "mutate"
  remove = ["token", "secret"]

[logs.pipelines.payment_logfmt]
sensitive = true
allowed_topics = ["payment-dlq"]

  [[logs.pipelines.payment_logfmt.processors]]
  id = "reuse_base"
  type = "use"
  fragment = "base_logfmt"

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

> 说明：`base_logfmt` 位于 `[logs.fragments.*]` 且显式声明 `sensitive = true`——不仅不能被文件采集项、Pod 注解或 CLI 直接当独立入口绑定，即使误写成非敏感合成入口 `pipelines = ["base_logfmt"]` 也会在编译期因单调性校验失败而被拦截（普通片段内的 `mutate.remove` 仅影响字段树，不会阻止缺 `@body` 时回填原文）；`sample_trace` 仅对命中 `lvl == "INFO"` 的事件执行 `xxhash64` 一致性采样，`ERROR` 等其他级别日志会绕过采样全量保留。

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
| [config/log_processors.go](../config/log_processors.go) | `resemblesProcessorKey` 补齐 `fragments`、`pipelines`、`allowed_topics`、`dead_letter` 等新键，继续拦截拼写错误 |
| [config/logs/integration_config.go](../config/logs/integration_config.go)、[config/logs/pipelines.go](../config/logs/pipelines.go) | 新增 `[logs.fragments.<name>]` 独立配置与采集项合成入口 `Pipelines []string`（拒空、与 `Pipeline`/`Processors`/`LogFormat` 互斥）；禁止把片段当入口绑定；`Bind` 校验非空静态 `item.topic`（含 Pod 注解）在 `allowed_topics` 内；`Fallback` 增加白名单撤销检查，覆盖旧快照**全部可达目标（含旧的非空静态 `item.topic`）**，无法确认时直接暂停 |
| [logs/processor/pipeline/compile.go](../logs/processor/pipeline/compile.go) | `options` 白名单扩展 `logfmt`、`kv`、`csv`、`dissect`、`preset`、受限 `grok`、`use`（禁 `when`）、`translate`、`sample`、`route`（展平后限 1 个）；新增 `allowed_topics`、`dead_letter`（仅 `metadata_only`）严格未知键校验；展平后统一重验敏感规则与安全正文规则 |
| [logs/processor/pipeline/path.go](../logs/processor/pipeline/path.go)、[logs/processor/pipeline/run.go](../logs/processor/pipeline/run.go) | 明确 `@raw` 全模式只读；路由目标改为 `event`/`Result` 私有字段（不注册进 `parsePath`）；保留 `dlq_step_path` 展平来源路径与根因错误；`sample` 使用 `xxhash/v2` 与来源级 `counter` 状态 |
| [logs/processor/processor.go](../logs/processor/processor.go)、[logs/processor/json.go](../logs/processor/json.go)、[logs/message/message.go](../logs/message/message.go) | 按 §6.2 唯一去向矩阵处理普通消息/DLQ/本地 Drop，`metadata_only` 区分业务元数据白名单（从空载荷构造、编码失败/超限零字段残留）与传输字段（`topic` + Kafka 显式安全非空 `msg_key`）；`Message` 增加 `TargetTopic` 与 `DLQ` 标记；Kafka 与 HTTP 共用的 `jsonEncoder` 优先级为 `msg.TargetTopic > item.topic > logs.topic`，硬性保护保留字段 |
| [logs/client/kafka/destination.go](../logs/client/kafka/destination.go)、[logs/sender/sender.go](../logs/sender/sender.go) | 禁止 DLQ 缺省 `msg_key` 回退至 `d.apiKey` 凭据兜底；区分本地超限、Sarama Broker 不可重试拒绝（如 `ErrTopicAuthorizationFailed` / `ErrInvalidTopic` / `ErrMessageSizeTooLarge`）与可重试瞬时错误，避免不可重试错误无限重试 |
| [logs/sender/batch_strategy.go](../logs/sender/batch_strategy.go)、[logs/sender/stream_strategy.go](../logs/sender/stream_strategy.go) | 为 Kafka 异步（`s.submit != nil` 分支）与同步流式路径补齐提交前最终编码大小检查，超限统一记 `too_large` 并走有序 Drop Marker |
| [logs/processor/metrics.go](../logs/processor/metrics.go) | 新增 `categraf_logs_processor_routed_total{outcome}`、`categraf_logs_processor_dlq_total{reason}`，并在 `dropped_total` 新增 `sampled` 原因枚举 |
| [logs/preview/preview.go](../logs/preview/preview.go) | 禁止将 `[logs.fragments.*]` 作为 `--pipeline` 独立入口；预览输出保留/路由后的最终 `topic` 与 DLQ 产出标记（`sensitive = true` 下隐藏敏感原文），不发网络、不写位点 |

**上线门禁沿用 P0 §4.14**：旧版 Agent 会忽略新字段；启用 P1 新算子、`pipelines`、`route` 或 `dead_letter` 前，须确认目标节点及可调度 K8s 节点 DaemonSet 已升级到支持 P1 的版本。

---

## 九、P1 交付记录与设计决策

### 9.1 三个里程碑均已合入

| 阶段 | 交付内容 | 验证重点 |
| --- | --- | --- |
| [#1568](https://github.com/flashcatcloud/categraf/pull/1568) **P1-M1 · 新解析算子** | `dissect`、`logfmt`、`kv`、`csv`、内置 `preset`、受限 `grok` | 各格式正常/异常/引号转义/重复键/列不匹配/预算超限/`sensitive` 单测；`grok` 模式和展开上限；`dissect` / `regex` / `grok` 吞吐与分配 `Benchmark` |
| [#1569](https://github.com/flashcatcloud/categraf/pull/1569) **P1-M2 · 组合复用、字典与采样** | `[logs.fragments.<name>]`、`use`（禁 `when`）、`pipelines` 合成入口（DFS 检环、展平、`sensitive` 单调重验与安全正文检查）、`translate`、`sample`（`xxhash/v2` + 来源级 `counter` + Drop Marker） | 片段直绑拒绝（文件/Pod/CLI）、`sensitive = true` 片段误入非敏感合成入口拒绝、`use.when` 拒绝、环检测、嵌套上限、片段热重载失效隔离、`xxhash/v2` 测试向量（`%032x` / `%016x` / `req-%08d` 与随机 ID）、多源 `counter` 隔离与位点推进 |
| [#1570](https://github.com/flashcatcloud/categraf/pull/1570) **P1-M3 · 受控路由与 DLQ** | `allowed_topics`、`route`（私有字段、限 1 个、Pod `topic` 注解白名单校验）、`dead_letter`（P1 仅 `metadata_only`、业务白名单与传输字段分离）、Kafka 同步/异步大小检查与 Sarama 错误分类、低基数指标、`categraf logs test` 预览与示例文档 | 非白名单/通用路径写入拒绝、TCP/Proto 拒绝、撤销白名单重载暂停（**覆盖旧的非空静态 `item.topic`，同时测 Kafka 与 HTTP，并区分在途消息与重载后新消息**）、编码超限 DLQ 零业务字段/`trace_id`/原文残留、Kafka 同步与异步 DLQ 断言实际 `sarama.ProducerMessage` 的 `Topic`/`Key`（非空且非 `api_key`）/`Value`、Kafka 异步多物理 Topic 乱序回调确认与 HTTP 载荷 `topic` 覆写（URL 不变）双传输验证、Sarama `ErrTopicAuthorizationFailed`/`ErrMessageSizeTooLarge`/瞬时失败恢复、前序 DLQ 失败阻断后序正常消息越位提交、停机与配置修复后恢复、预览零泄露 |

### 9.2 已确认的 6 项设计决策

1. **`grok` 范围**：P1-M1 按第 2.6 节同步交付受限 Go RE2 子集，完整 Logstash 模式库及回溯引擎不在范围内。
2. **独立复用片段 `[logs.fragments.<name>]` 与入口边界**：复用片段独立于 `[logs.pipelines.<name>]` 声明，禁止文件/Pod 注解/CLI 直接把片段当入口绑定；`export`、`allowed_topics`、`dead_letter` 及限额仅归属入口链或采集项合成入口 `pipelines = [...]`；P1 禁止 `use` 携带 `when`，展平后按入口策略统一重验敏感规则与安全正文。
3. **`route` 安全性与协议范围**：路由目标为私有内部结果字段（禁注册通用 `@topic` 路径、`@raw` 全模式只读），展平后限 1 个 `route`；非空静态 `item.topic`（含 Pod `topic` 注解）须在 `allowed_topics` 内；撤销白名单导致重载失败时，回退检查必须覆盖旧快照**全部可达目标（含旧的非空静态 `item.topic`）**，无法确认即暂停（区分在途消息与重载后新消息）。协议同时支持 `send_type = "kafka"` 与 `send_type = "http"`（`tcp` / `proto` 拒绝）：Kafka 路由至物理 Topic，HTTP 仅覆写 JSON 载荷中的 `"topic"` 字段（不改变目标 `send_to` URL）。
4. **P1 `dead_letter` 统一仅支持 `metadata_only`**：无论 `sensitive = true` 或 `false`，P1 首版均仅允许 `metadata_only`，业务元数据白名单（从空载荷构造，零原文/业务字段/`trace_id`）与传输字段（固定 `dead_letter.topic` + Kafka 显式安全非空 `msg_key`，禁回退 `d.apiKey`）分离；按“最终丢弃且根因命中 `include_errors`”保障 1 个位点唯一去向；带原文的失败回放模式延后至 P2+ 并需无误导命名与显式授权。
5. **Kafka 大小检查与不可重试错误分类**：补齐 Kafka 异步（`batch_strategy.go`）与同步（`stream_strategy.go`）提交前最终编码大小检查，并在 `kafka/destination.go` 与 `sender.go` 区分本地超限、Sarama Broker 不可重试拒绝与可重试错误。
6. **一致性采样算法与状态归属**：`hash` 模式由 FNV-1a 替换为仓库已有直接依赖 `github.com/cespare/xxhash/v2`（`Sum64String`），固定键字节表示与顺序/随机 ID 测试向量；`counter` 状态按采集项实例 `LogSource` 隔离，不挂在共享快照上。
