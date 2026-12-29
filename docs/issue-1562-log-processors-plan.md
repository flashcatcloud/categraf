# Issue 1562 日志可配置解析、字段处理与条件过滤：设计与演进方案

- 日期：2026-12-29
- 状态：设计方案评审中（待确认后分阶段实施）
- 代码基线：`17b13423`
- 关联需求：[Issue 1562：【Feature】为日志采集增加可配置的解析、字段处理和条件过滤](https://github.com/flashcatcloud/categraf/issues/1562)

本文记录 Issue #1562 的 P0 详细设计方案、主流采集 Agent 调研结论、相对 Issue 原文约定的调整说明、分阶段设计与实施计划，以及 P1/P2 架构预留与演进蓝图。本文仅包含设计方案，不代表代码已实现。

---

## 一、背景与现有代码基线分析

当前日志链路已经支持全局/采集项整行规则（`exclude_at_match`、`include_at_match`、`mask_sequences`）以及基于 `log_format` 的 Logstash JSON / Spring Boot 文本头解析。基于当前基线代码核对，要支持可配置的通用解析、字段处理、敏感保护和条件过滤，存在以下 **6 个核心技术边界与缺口**：

| 模块 | 当前实现 | 关键缺口或风险 |
| --- | --- | --- |
| [processor.go](../logs/processor/processor.go)、[batch_strategy.go](../logs/sender/batch_strategy.go)、[auditor.go](../logs/auditor/auditor.go) | `processMessage` 在规则过滤丢弃时直接 `return`，不通知 `auditor`；`BatchStrategy` 在 `batch_max_concurrence > 0` 时并发发送多个 batch 并按完成顺序写入 `auditor`；`RegistryAuditor.updateRegistry` 直接覆盖记录，无水位线顺序保证 | 文件末尾连续过滤或整文件过滤时位点无法推进，重启会重复读取；若丢弃消息直接旁路写 `auditor`，可能越过前序未确认发送的日志，破坏续读语义 |
| [structured.go](../logs/parser/structured.go) | `log_format = "logstash"` 将 MDC 数字/布尔强制转成字符串，跳过嵌套对象和数组；默认 `keep_raw_content = true` 将整行写入 `ExtraFields["content"]`；未匹配或解析失败时保留原文进入 `message` | 业务 JSON 字段不固定时无法提取；数字/布尔失真导致数值范围过滤困难；敏感信息可能经由 `content` 或失败回退原文泄露 |
| [cfg.go](../pkg/cfg/cfg.go) | 通过 `multiconfig` 同时支持 TOML、YAML、JSON 配置加载 | 对嵌套动态 `map[string]any` / 多态接口解析较敏感；新配置结构应尽量扁平、强类型，并在编译期归一化跨格式字面量类型（如 `int`/`int64`/`float64`） |
| [config.go](../config/config.go)、[logs_agent.go](../agent/logs_agent.go)、[http_provider.go](../inputs/http_provider.go) | `config.go` 中 `c.Logs.Validate()` 返回错误后被硬编码改写为 `invalid logs.file_close_timeout`；启动时对非法 `item` 仅 warn 跳过，重载 `validateLogs` 则拒绝整份配置；`http_provider` 按单配置隔离失败并记录状态 | 吞掉具体错误信息会导致排障困难；在 Web 下发（`http_provider`）批量配置时，若一个处理链写错就整包回滚，会拖垮其他正常采集项 |
| [launcher.go](../logs/input/kubernetes/launcher.go) | `categraf/logs.stdout.log_format` 写错会 warn 后回退纯文本；`categraf/logs.stdout.processing_rules` 非法 JSON 会拒绝创建 `LogSource` 暂停采集 | 新处理链引用不存在或校验失败时，必须采用后者的暂停采集（fail-closed）策略，绝不能静默回退为明文采集 |
| [json.go](../logs/processor/json.go)、[raw.go](../logs/processor/raw.go)、[proto.go](../logs/processor/proto.go)、[destination.go](../logs/client/kafka/destination.go) | JSON 输出可带顶层扩展字段，Kafka `Destination` 用 `easyjson` 从编码后的 JSON 读取 `topic` / `msg_key`；TCP `rawEncoder` 为 RFC5424 纯文本且仅在 `LogFormat != ""` 时转义 `\r`/`\n`；`pb.Log` 为固定 7 个字段 | TCP/Proto 协议本身无位置承载自定义导出字段；JSON 编码层必须继续硬性保护保留字段不被业务字段覆盖 |

---

## 二、主流采集 Agent 横向调研与选型结论

围绕“声明式配置、临时字段与输出解耦、含点号键名、条件与错误处理、离线调试、丢弃后位点推进”对比了 7 个主流采集器与开源项目：

| 维度 | Filebeat | OpenTelemetry Collector (`filelog`/Stanza) | Fluent Bit (v3 Processors) | Vector (VRL) | Grafana Alloy (`loki.process`) | Logstash | `tsaikd/gogstash` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **配置模型** | YAML 声明式 `processors` 列表 | YAML 声明式 `operators` 顺序/DAG | YAML `processors.logs` 挂载于 input | TOML/YAML + VRL 脚本 (`remap`) | River DSL `stage.*` 顺序管道 | DSL `filter { ... }` | JSON/YAML 声明式 `filter` 数组 |
| **临时字段与输出解耦** | 单一事件文档，无独立临时区 | `body` + `attributes` + **`cache` 临时区** | `body` + `attributes` | 事件根 `.` + 局部变量 + `%metadata` | **原始行 + `extracted` 临时 map**，显式导出 | 事件字段 + **`@metadata` 临时区** | 统一 `LogEvent`，`Extra` 默认全导出 |
| **含点号键名** | 易与嵌套路径冲突，靠 `dot_expander` 补救 | 反斜杠转义 `attributes.a\.b` 或 OTTL `attributes["a.b"]` | 嵌套访问器 `$http['status']` | 路径段引号 `."http.status"` | JMESPath 表达式 | `[http][status]` 天然无歧义 | 动态 map 键 |
| **条件表达** | 结构化 `when`（`equals`/`regexp`/`range`/`and`/`or`/`not`） | `if` 表达式（expr-lang / OTTL） | `Condition` 键值对 | VRL 原生 `if` | `stage.match` + `stage.drop` | DSL `if ... and/or ...` | `cond` 表达式过滤器 |
| **错误处理** | `ignore_missing`、`fail_on_error`、`add_error_key` | `on_error`: `send`/`send_quiet`/`drop`/`drop_quiet` | 各 filter 不统一 | 强制显式错误处理 + `drop_on_abort` | 默认静默跳过 stage、保留原文 | `_jsonparsefailure` tag | 失败记日志/tag |
| **离线调试** | 较弱 | 依赖单测/debug exporter | 无内置样本预览命令 | **标杆**：`vector test` 离线单测 | 较弱 | 外部工具 | 较弱 |
| **丢弃后位点推进** | Dropped 事件发 ACK，绑定 publisher 顺序 | `fileconsumer` checkpoint 同步追踪 | 引擎读 chunk 后统一刷 SQLite | `EventStatus::Dropped` 触发有序 Finalizer ACK | 读取/过滤后写 `positions.yaml` | `sincedb` 按读位置更新 | — |

### 选型定位

本方案采用 **“OTel/Filebeat 声明式算子骨架 + Logstash/`gogstash` 的 `mutate` 语法习惯 + Alloy 的显式输出投影边界 + Vector 的离线预览与 Drop ACK”**：

- 借鉴 **`tsaikd/gogstash`** 的统一内存事件抽象、线性 filter 链心智模型和 `date` 多格式候选列表（`timestamp_format` 可配数组）；同时刻意避开它“默认全导出 Extra 字段”“`%{field}` 模板插值高内存分配”和“缺乏 sensitive fail-closed 与有序位点保障”的短板。
- 不引入自研脚本语言（如 Vector VRL）：纯声明式、强类型、每步明确 `type` 的配置更适配 Categraf 的 TOML 配置体系，也最适合 **Web 页面通过 `http_provider` 表单化下发、自动化校验和精确定位报错**。

---

## 三、相对 Issue #1562 原文约定的调整与理由

经过讨论评审，本方案在保留 Issue #1562 核心目标（通用解析、字段清洗、标准映射、条件过滤、敏感 fail-closed、兼容性、丢弃推进位点、离线预览、低基数指标与基准）的前提下，对部分约定进行了合理调整：

| 项目 | Issue #1562 原约定 | 本方案调整 | 调整理由 |
| --- | --- | --- | --- |
| **1. 算子组织与命名** | 按设置、重命名、保留、删除、转换、遮盖拆成多个独立步骤 | 精简为 **5 个高辨识度算子**：`json`、`regex`、`mutate`、`standard`、`drop`；`mutate` 支持单步批量 `set`/`copy`/`rename`/`convert`/`mask`/`remove`/`keep`（固定执行顺序） | 致敬 Logstash/`gogstash` 用户最熟悉的 `mutate` 语义，降低迁移与记忆成本；避免 5 个字段转换写 5 个 `[[...processors]]` 块，配置行数减半，Web 表单仍易渲染 |
| **2. 条件语法与 P0 范围** | P0 仅支持 `AND`，将 `OR`、`NOT` 放进 P1 | P0 一步到位支持 Filebeat 风格的 `and`、`or`、`not` 及短操作符 `exists`、`eq`、`in`、`regex`、`gt`/`gte`/`lt`/`lte` | 生产第一天就需要“丢弃 `/health` 或 `/ready` 或 `/metrics`”和“非 2xx 保留”；条件本来就是结构体树，多几十行代码即可覆盖 90% 过滤场景，避免用户复制粘贴多份 `drop` 规则 |
| **3. 与旧 `log_format` 的关系** | 新 `processors` 放在 `log_format` 之后执行 | 同一采集项中 **`log_format` 与 `processors`/`pipeline` 互斥**（旧配置完全不动） | `log_format = "logstash"` 会提前丢弃嵌套对象和数组、将数字/布尔转字符串、并默认把原文写入 `content`；叠加执行既拿不到原生类型，又易与 `sensitive = true` 冲突且增加排障心智负担 |
| **4. 错误与重载隔离粒度** | 重载失败保留上一版有效配置 | 全局传输/公共参数错保留整体上一版；**单个 `pipeline`/`item` 错误按项隔离**（适配 `http_provider`：新增项 `warn` 跳过并暂停，已有项保留旧版继续运行，报错写入日志与 `logs/status`） | Web 批量下发 20 个采集项时，第 20 个写错不应卡死前 19 个正常采集项的生效或拖垮其他日志采集；安全底线不变：跳过 = 暂停采集该问题项，绝不降级明文 |
| **5. TCP / Proto 输出组合** | 明确提示不支持的输出组合 | P0 **直接拒绝在 `send_type = "tcp"` 或启用 `Proto` 时配置 `processors`/`pipeline`**，明确提示仅支持 HTTP/Kafka JSON | TCP 文本（RFC5424）和 `pb.Log` 均无法承载自定义导出字段；一刀切拒绝可保持 TCP/Proto 零改动、零协议歧义（后续若有需求再评估放行无导出链） |
| **6. 敏感开关、导出策略、命名链与预览 CLI** | 声明敏感字段处理时默认关闭原文保留；首期默认扁平标量导出；命名链复用列在 P1；未限定预览 CLI 形态 | 保留**单一链级开关 `sensitive = true/false`**；提供 `export.strategy = "explicit" \| "top_level"` 配合 `exclude` 和 `standard.consume`；P0 落地 `[logs.pipelines.<name>]` 供 Pod 注解及容器级覆盖引用；预览采用子命令 `categraf logs test` | 单一开关无隐式猜测风险；高频场景中“白名单导出”和“自动导出顶层标量”比例接近，双策略可配最实用；Pod 按名称引用本就依赖命名链注册表；子命令模式与现有 `main.go` 服务 flag 解耦清晰 |

---

## 四、P0 详细设计

### 4.1 整体流水线位置与零开销快路径

```text
Tailer / Container Decoder (CRI·Docker + MultiLine)
  -> processing_rules (全局 + 采集项：exclude_at_match / include_at_match / mask_sequences)
  -> [互斥分支]
       ├── 旧配置 log_format (logstash / spring-boot，100% 保持原行为)
       └── 新配置 CompiledPipeline (processors -> export 投影，未配置则完全跳过)
  -> Diagnostic (仅保留且已安全处理的消息)
  -> JSON Encoder (HTTP / Kafka)
  -> Sender (支持 Drop Marker 的有序位点确认)
  -> Auditor (registry.json)
```

- 未配置 `pipeline` 或内联 `processors` 的采集项完全跳过新处理链，零额外内存分配。
- `send_type = "tcp"` 或启用 `Proto` 时，若采集项或 Pod 引用了 `processors`/`pipeline`，校验直接报错并按 4.3 节隔离策略处理。

### 4.2 配置模型与跨格式兼容性

1. **命名处理链**：`[logs.pipelines.<name>]`，供文件采集项与 K8s Pod 按名称引用，启动/重载时预编译为不可变 `*CompiledPipeline`。
2. **文件采集项**：`[[logs.items]]` 下新增：
   - `pipeline = "<name>"`（引用命名处理链），或
   - 内联 `[[logs.items.processors]]` + `sensitive` / `max_depth` / `max_fields` / `max_output_bytes` / `[logs.items.export]`。
   - 同一采集项禁止同时配置 `pipeline` 与内联 `processors`，禁止同时配置 `log_format` 与 `pipeline`/`processors`。
3. **Kubernetes Pod 注解**：
   - Pod 级：`categraf/logs.stdout.pipeline: "<name>"`
   - 容器级覆盖：`categraf/logs.stdout.<container_name>.pipeline: "<name>"`（优先于 Pod 级）
   - 若注解引用的处理链不存在或无效，拒绝创建该容器 `LogSource` 并记录错误（暂停采集，不退回明文）；修复注解或恢复有效处理链后从记录位置继续。
4. **`multiconfig` 兼容**：所有配置结构使用强类型字段；条件中的 `eq`、`in` 及 `mutate.set` 常量值在编译期统一归一化跨 TOML/YAML/JSON 的数字/布尔/字符串表示（如 `int` / `int64` / `uint64` / `float64`）。

### 4.3 校验与错误隔离策略

- **错误定位**：所有校验和编译错误必须精确携带来源（`pipeline.<name>` / `item[<idx>]` / `pod <ns>/<name>/<container>`）及步骤位置（`step[<idx>](id=<id>)`）。
- **透传修复**：修复 [config/config.go](../config/config.go) 吞掉 `c.Logs.Validate()` 具体错误的问题，确保调用方与日志都能拿到完整定位信息。
- **分层隔离**：
  - **全局公共/传输配置错误**（如 `send_to` 非法、TLS 配置错）：启动按原逻辑报错；重载保留上一版整体 `LogsAgent`。
  - **单个 `pipeline` 或 `item` 错误**（适配 `http_provider` 批量下发）：
    - 启动 / 新增采集项：打印 `WARN/ERROR` 日志，写入 [logs/status](../logs/status/status.go) 可查询错误状态，计入 `config_invalid` 指标，**跳过该问题项（暂停不采集，绝不降级明文）**，其余正常项照常启动。
    - 热重载修改已有项：若某 `pipeline` 或 `item` 被改坏，**仅该项保留上一版有效配置继续运行**（其他合法变更正常生效），同时记录错误日志、`logs/status` 与 `config_invalid` 指标。
- **不可变快照与在途事件**：`CompiledPipeline` 绑定在 `LogSource` 上；已进入管道的 `Message` 持有原 `LogSource` 指针，配置切换期间在途事件沿用原配置；Pod 注解更新通过 [tailer.go](../logs/input/file/tailer.go) 的 `refreshPodSource` 原子切换。

### 4.4 内部事件模型与路径语法

参考 `gogstash` 的 `LogEvent` + OTel `cache` + Alloy `extracted` 思路，处理期内存结构与最终输出协议解耦：

- **标准槽位**：
  - `@body`：日志正文（初始为经过整行过滤/遮盖后的内容）
  - `@timestamp`：事件时间（`time.Time`，UTC）
  - `@status`：规范化级别（复用现有 `statusFromLevel`）
  - `@trace_id`、`@span_id`：链路追踪标识
- **工作区字段树（`Fields`）**：无 `@` 前缀访问；强类型 `Value` 支持 `String`、`Int64`、`Float64`、`Bool`、`Object`、`Array`、`Null`，严格区分**缺失（Missing）**与 **`Null` / 空字符串**。JSON 解码使用 `json.Decoder` + `UseNumber()` 精确区分整数与浮点，避免大整数经 `float64` 失真。首期不展开数组。
- **临时命名空间（`@tmp`）**：`@tmp.<path>` 用于保存中间解析结果或条件判断辅助值，**永不导出到最终载荷**。
- **含点号键名路径语法**：启动/重载时预编译为 `Path{Root, Segments []string}`，运行期零解析分配：
  - 普通嵌套：`http.status` → `["http", "status"]`
  - 字面量含点键：支持 `["service.name"]`、`http["req.id"]`（同时兼容反斜杠转义 `service\.name`）。在 TOML 单引号字面量 `'["a.b"].c'` 中无需双重转义。

### 4.5 5 个算子完整规范

所有算子共享公共字段：`id`（可选，错误定位与调试展示）、`when`（可选条件树，未命中记 `unmatched` 并跳过该步）、`on_error`（可选错误处理）。

| 算子 `type` | 参数 | 关键语义 |
| --- | --- | --- |
| **`json`** | `source`（默认 `@body`，支持字段内 JSON 字符串二次解析）、`target`（默认根工作区，可指向子路径或 `@tmp.xxx`）、`overwrite`（默认 `true`）、`on_error`（`keep` \| `drop`） | 仅接受 JSON 对象；截断 JSON、非对象、超 `max_depth`/`max_fields` 记 `parse_error` 或 `limit_exceeded`；`sensitive = true` 时强制丢弃 |
| **`regex`** | `source`（默认 `@body`）、`pattern`（Go RE2，至少包含 1 个命名捕获组 `(?P<name>...)`）、`target`（默认根工作区）、`overwrite`（默认 `true`）、`on_unmatched`（`continue` \| `drop`，默认 `continue`） | 启动/重载时预编译；未匹配归类 `unmatched`（非错误）；来源缺失按 `on_unmatched` 处理 |
| **`mutate`** | `set`（常量 map）、`copy`（`{ dst = "src" }`）、`rename`（`{ old = "new" }`）、`convert`（`{ field = "int\|float\|bool\|string" }`）、`mask`（`{ field = "placeholder" }`）、`remove`（路径数组）、`keep`（路径白名单）、`ignore_missing`（默认 `true`）、`overwrite`（默认 `false` 保护 `rename`/`copy` 目标冲突；`set` 默认覆写）、`on_error`（`keep` \| `drop`，默认 `keep`） | 单步内按固定确定顺序执行：`set` → `copy` → `rename` → `convert` → `mask` → `remove` → `keep`；如需自定义顺序，拆成多个 `mutate` 步骤即可。`convert` 失败记 `convert_error`；`mask` 对存在且非缺失的字段整体替换；`keep` 仅裁剪 `Fields`，不影响 `@tmp` 与标准槽位 |
| **`standard`** | `message`、`level`、`timestamp`、`timestamp_format`（单值或数组：`rfc3339` / `unix_s` / `unix_ms` / 自定义 Go layout）、`timezone`（默认 `UTC`）、`on_timestamp_error`（`keep_existing` \| `use_now` \| `drop`，默认 `keep_existing`）、`trace_id`、`span_id`、`consume`（默认 `false`，为 `true` 时移除已映射源字段） | 级别归一化复用 [structured.go](../logs/parser/structured.go) 的 `statusFromLevel`；时间按候选格式依次解析，失败记 `convert_error` 并按 `on_timestamp_error` 处理 |
| **`drop`** | `when`（必填，防止误丢全量日志） | 命中条件即主动丢弃，记 `dropped{reason="filtered"}` |

### 4.6 条件语法 `when` 规范

- **布尔组合节点**（三选一，可嵌套）：
  - `and = [ <cond>, ... ]`
  - `or = [ <cond>, ... ]`
  - `not = { <cond> }`
- **叶子条件节点**：必须指定 `field`，且只允许指定以下一类断言：
  - `exists = true | false`（严格区分缺失与 `null`/空字符串）
  - `eq = <scalar>`（同类匹配，数值间 `int64`/`float64` 兼容）
  - `in = [ <scalar>, ... ]`（非空枚举列表匹配）
  - `regex = "..."`（预编译 Go RE2 正则，对标量生效）
  - 数值范围（可组合）：`gt` / `gte` / `lt` / `lte`（**纯数值比较**，在输出编码前完成；字符串数值需先经 `mutate.convert`）

### 4.7 `export` 导出规则与保留字段硬保护

- **`export.strategy`**：
  - `"explicit"`（默认）：只导出 `export.fields` 显式声明的字段（支持嵌套提升与改名，如 `http_status = "http.status"`）。
  - `"top_level"`：自动导出 `Fields` 中全部顶层标量（跳过对象/数组/`null`/保留字段/`@tmp` 及 `export.exclude` 中的字段），同时可叠加 `export.fields` 提升嵌套字段或改名（`fields` 优先）。
- **`export.mode`**：
  - `"flat_string"`（默认）：标量按确定性规则转字符串写入顶层，完全兼容现有下游协议，不新增 `attributes` 包装层。
  - `"structured"`（显式开启）：允许输出原生数字/布尔与嵌套对象（仍不新增 `attributes` 包装层）。
- **标准映射输出**：`trace_id`、`span_id` 非空时写入顶层字符串（与现有 `log_format` 一致）；`@body`、`@status`、`@timestamp` 写入 `message`、`status`、`timestamp`。
- **9 个保留字段硬保护**：`message`、`status`、`timestamp`、`agent_hostname`、`fcservice`、`fcsource`、`fctags`、`topic`、`msg_key`。校验期拒绝将 `export.fields` 的目标键设为保留字段，编码期（[json.go](../logs/processor/json.go)）再次拦截，确保业务字段绝不覆盖保留字段或改变 Kafka `topic` / `msg_key` 语义。
- **输出长度限制**：超过 `max_output_bytes` 时记 `limit_exceeded`；`sensitive = true` 时强制丢弃，普通模式可配置丢弃。

### 4.8 配置示例

#### 示例 A：Issue 验收样例（敏感模式 + 白名单导出）

```toml
[logs.pipelines.gateway_json]
sensitive = true              # 单一链级敏感保护开关（fail-closed）
max_depth = 16
max_fields = 128
max_output_bytes = 65536

  [[logs.pipelines.gateway_json.processors]]
  id = "parse"
  type = "json"               # 默认 source = "@body"，解析到工作区根路径

  [[logs.pipelines.gateway_json.processors]]
  id = "clean"
  type = "mutate"
  remove = ["token"]
  convert = { elapsed_ms = "int" }

  [[logs.pipelines.gateway_json.processors]]
  id = "drop_health_2xx"
  type = "drop"
  when = { and = [
    { field = "http.path", eq = "/health" },
    { field = "http.status", gte = 200, lt = 300 },
  ]}

  [[logs.pipelines.gateway_json.processors]]
  id = "map_std"
  type = "standard"
  message = "msg"
  level = "lvl"
  timestamp = "ts"
  timestamp_format = ["rfc3339"]

  [logs.pipelines.gateway_json.export]
  strategy = "explicit"       # 默认：仅导出 fields 白名单
  mode = "flat_string"        # 默认：扁平字符串兼容输出（"structured" 显式启原生/嵌套）
  fields = { http_status = "http.status", elapsed_ms = "elapsed_ms" }

[[logs.items]]
type = "file"
path = "/var/log/gateway/*.log"
source = "gateway"
service = "api-gateway"
pipeline = "gateway_json"
```

#### 示例 B：Nginx 文本正则 + 多路径丢弃 + 自动导出顶层标量

```toml
[logs.pipelines.nginx_access]
sensitive = false

  [[logs.pipelines.nginx_access.processors]]
  id = "parse_nginx"
  type = "regex"
  pattern = '^(?P<remote_addr>\S+) \S+ \S+ \[(?P<time_local>[^\]]+)\] "(?P<method>\S+) (?P<path>\S+) [^"]+" (?P<status>\d{3}) (?P<bytes>\d+) (?P<elapsed_ms>[\d.]+)'

  [[logs.pipelines.nginx_access.processors]]
  id = "cast"
  type = "mutate"
  convert = { status = "int", bytes = "int", elapsed_ms = "float" }

  [[logs.pipelines.nginx_access.processors]]
  id = "drop_health"
  type = "drop"
  when = { and = [
    { field = "path", in = ["/health", "/ready", "/metrics"] },
    { field = "status", gte = 200, lt = 300 },
    { not = { field = "elapsed_ms", gt = 1000 } },
  ]}

  [[logs.pipelines.nginx_access.processors]]
  id = "map_std"
  type = "standard"
  timestamp = "time_local"
  timestamp_format = ["02/Jan/2006:15:04:05 -0700"]
  consume = true              # 映射后从工作区移除 time_local，避免重复导出

  [logs.pipelines.nginx_access.export]
  strategy = "top_level"      # 自动导出工作区剩余全部顶层标量
  exclude = ["remote_addr"]   # 可选：排除少量不导出的顶层字段
```

#### 示例 C：二次解析字段内 JSON 字符串 + 含点号键名 + `@tmp` 临时字段

```toml
[logs.pipelines.nested_json]
sensitive = true

  [[logs.pipelines.nested_json.processors]]
  id = "parse_outer"
  type = "json"

  [[logs.pipelines.nested_json.processors]]
  id = "parse_inner"
  type = "json"
  source = "payload"          # 对字符串字段二次解析 JSON
  target = "@tmp.inner"       # 写入临时命名空间（永不导出）

  [[logs.pipelines.nested_json.processors]]
  id = "extract_svc"
  type = "mutate"
  copy = { service_name = '@tmp.inner["service.name"]' }
  mask = { phone = "***" }

  [logs.pipelines.nested_json.export]
  strategy = "explicit"
  fields = { service_name = "service_name", phone = "phone" }
```

#### 示例 D：Kubernetes Pod 注解（Pod 级 + 容器级覆盖）

```yaml
metadata:
  annotations:
    categraf/logs.stdout.collect: "true"
    categraf/logs.stdout.pipeline: "gateway_json"
    categraf/logs.stdout.nginx.pipeline: "nginx_access"
```

### 4.9 错误分类与 `sensitive = true` 单一开关

- **4 类明确状态**：
  1. `unmatched`：条件未命中或正则未匹配（正常分支，非错误）
  2. `parse_error`：截断 JSON、非对象 JSON、来源非字符串等
  3. `convert_error`：类型转换失败或时间戳解析失败
  4. `dropped`：主动 `drop` 过滤，或因 `on_error = "drop"` / `limit_exceeded` / `sensitive_guard` 丢弃
- **`sensitive = true`（单一链级开关，默认 `false`）**：
  - `sensitive = false`：解析/转换失败按 `on_error` 保留已做整行处理后的正文或丢弃；允许显式开启 `keep_raw_content`。
  - `sensitive = true`（fail-closed）：
    1. 强制关闭原文保留（不写入 `content` 副本；若显式配置 `keep_raw_content = true`，校验报错）；
    2. 发生 `parse_error`、深度/字段数/输出大小超限、或处理链因错误中止导致脱敏未完成时，**一律丢弃并按 `sensitive_guard` 计数**；
    3. 原始未脱敏行绝不进入 `message`、`content`、`diagnostic`、Agent 日志或 `categraf logs test` 报错输出。
- **两类脱敏边界**：`mutate.remove` / `mutate.mask` 仅作用于结构化提取后的字段；正文中独立出现的敏感文本（如异常栈、自由文本中的 Token/手机号）必须另配整行 `log_processing_rules` 的 `mask_sequences`（在进入处理链之前执行）。

### 4.10 丢弃事件有序推进文件位点（Drop-Safe Offset Ack）

1. **同一文件单管线流转**：单个 `Tailer` 固定绑定单一 `Pipeline`，消息严格按读取顺序流经同一 `Processor` → 同一 `Sender`。
2. **丢弃标记（Drop Marker）**：`Processor` 丢弃消息（含旧 `processing_rules` 过滤与新处理链 `drop`/错误丢弃）时，立即清空 `msg.Content = nil`、`msg.ExtraFields = nil`（释放内存并杜绝敏感泄露），置 `msg.Dropped = true`，**继续送入 `senderChan`**。
3. **Sender 有序确认**：
   - **Kafka (`StreamStrategy`)**：读到 `msg.Dropped == true` 直接跳过网络发送，按顺序透传给 `auditor`。
   - **HTTP (`BatchStrategy`)**：
     - 当前 `buffer` 为空且无更早未确认 batch 时，`Dropped` 标记直接推进给 `auditor`（覆盖**整文件过滤**和**文件末尾连续过滤**，不发空 HTTP 请求）；
     - 当前 `buffer` 非空时，`Dropped` 标记挂载在当前 batch 的尾部确认列表，待该 batch 发送确认成功后按顺序交给 `auditor`；
     - `batch_max_concurrence > 0` 时，新增轻量**按批序号有序提交器（Ordered Commit Queue）**，确保并发发送的批次及其跟随的 `Dropped` 标记严格按批序号提交到 `auditor`，**绝不越过前序未确认发送的记录**。

### 4.11 离线预览子命令 `categraf logs test`

在 [main.go](../main.go) 入口检测 `len(os.Args) > 1 && os.Args[1] == "logs"` 分发到独立子命令 `FlagSet`，不破坏现有 flag 行为：

```bash
# 指定命名处理链测试样本文件（支持 --sample - 从 stdin 读取）
categraf logs test --configs conf --pipeline gateway_json --sample sample.log --verbose

# 指定某个采集项，完整演练 processing_rules + processors + JSON 编码
categraf logs test --configs conf --item 0 --sample sample.log --format json
```

- 复用生产环境的配置校验、编译、执行与 JSON 编码代码；
- **不连接任何下游、不启动 tailer、不读写 `registry.json`**；
- `--verbose` 输出每步状态（命中/跳过/字段变化/错误分类）；`sensitive = true` 下报错和预览同样脱敏，绝不回显原始敏感行；
- 配置校验失败返回非零退出码并输出定位到 `item`/`pipeline`/`step` 的错误，供 Web 后台或 CI 发布前预检。

### 4.12 安全限额、低基数指标与性能基准

- **默认限额（可按链覆盖）**：`max_depth = 16`、`max_fields = 256`、`max_output_bytes = 262144`（同时不得超过 `batch_max_content_size`）。
- **低基数 Prometheus 指标**（沿用 [logs/input/file/metrics.go](../logs/input/file/metrics.go) 注册方式，**严禁将日志内容、文件路径、容器名或 Pod 名放入标签**）：
  - `categraf_logs_processor_events_total{result}`：`kept` | `dropped` | `unmatched`
  - `categraf_logs_processor_errors_total{kind}`：`parse_error` | `convert_error` | `limit_exceeded` | `sensitive_guard` | `config_invalid`
  - `categraf_logs_processor_dropped_total{reason}`：`filtered` | `parse_error` | `convert_error` | `limit_exceeded` | `sensitive_guard`
- **3 组性能基准**（`testing.B` + `b.ReportAllocs()`）：
  1. 无规则基线（验证跳过新处理链零退化）
  2. JSON 解析 + `mutate` + `drop` + `standard` + 扁平导出
  3. Regex 命名捕获 + `mutate` + `drop` + `standard` + 导出

### 4.13 P0 验收与回归测试矩阵

| 用例类别 | 期望结果 |
| --- | --- |
| 验收网关 503 请求 | 保留事件；毫秒精度下 `timestamp = 1798074000000`、`status = "error"`、`message = "upstream timeout"`；默认兼容输出 `http_status = "503"`、`elapsed_ms = "1200"`，内部可按数值比较 |
| 改为 200 `/health` 与 200 `/api/order` | 只丢弃成功的健康检查，普通业务 200 保留 |
| 截断 JSON、类型转换失败、超限 | `sensitive = true` 时测试 `token` 不出现在最终载荷、原文副本、diagnostic、预览及错误日志中，可通过指标区分原因 |
| Nginx 文本、CRI 分片、Docker 外层包裹 JSON | 正则提取状态码和耗时；容器日志先完成外层解码与多行合并，再执行新处理链 |
| 旧普通文本、`logstash`、`spring-boot` 配置 | 固定样本对比变更前后 HTTP/Kafka、TCP、Proto 编码及续读行为，旧配置无需迁移 |
| 位点与生命周期回归 | 文件末尾连续过滤、整文件过滤、下游阻塞、并发批次（`batch_max_concurrence > 0`）、文件轮转、重启续读、热重载在途事件、Pod 注解失效暂停与恢复 |

---

## 五、方案与实施分阶段计划

### 5.1 方案设计：分 2 个阶段

1. **设计阶段 1（本 PR）**：完成 P0 全部定稿设计（配置模型、语法规范、隔离与敏感策略、有序位点 ACK、离线预览与指标基准），并给出 P1/P2 的架构扩展点与演进蓝图。
2. **设计阶段 2（P0 生产稳定后）**：根据真实业务反馈，分别针对 P1 高优项（模板解析器、链复用、采样与路由）和 P2 重量级能力（多目的地、磁盘队列、富化、脚本/聚合）输出独立 RFC。

### 5.2 P0 代码实现：分 4 个阶段（4 个可独立评审、合入的 PR）

| 阶段 | 主要交付内容 | 涉及目录/文件 | 验证重点 |
| --- | --- | --- | --- |
| **M1 · 配置与核心引擎** | 配置结构体、路径预编译、条件树、5 个算子、限额与 `sensitive` 状态机、引擎与基准测试 | `config/logs/`、`logs/processor/pipeline/` | 单元测试覆盖全部算子/条件/含点号键名/二次 JSON/跨格式类型归一化；3 组 `Benchmark` |
| **M2 · 主流水线与有序位点** | 接入 `Processor`、JSON 编码器保留字段与导出模式扩展、Drop Marker、`BatchStrategy` 尾部挂载与 Ordered Commit Queue | `logs/message/`、`logs/processor/`、`logs/sender/` | Issue 5 类验收样例、旧格式对比回归、末尾/整文件过滤、阻塞/并发批次/轮转/重启续读 |
| **M3 · 错误隔离与 K8s 联动** | `config/config.go` 错误透传、按 `pipeline`/`item` 粒度的 `warn & skip` 与重载旧配置保留、`logs/status` 报错记录、Pod/容器级注解及失效暂停 | `config/config.go`、`agent/logs_agent.go`、`logs/input/kubernetes/launcher.go` | `http_provider` 模拟局部坏配置隔离、热重载在途事件不变、Pod 注解失效暂停与恢复 |
| **M4 · 离线预览、指标与文档** | `categraf logs test` 子命令、低基数 Prometheus 指标、`conf/logs.toml` 与 `logs/README.md` 示例及脱敏边界文档 | `main.go`、`logs/processor/pipeline/`、`conf/logs.toml`、`logs/README.md` | CLI `--verbose`/`--format json`/stdin/敏感脱敏/非零退出码测试、指标标签基数核查 |

---

## 六、P1 与 P2 补充设计（架构预留与演进蓝图）

本节不阻塞 P0 关闭，用于保证 P0 接口设计不走弯路，为后续演进留好插槽。

### 6.1 P1 · 格式覆盖、规则复用、采样与路由

1. **更多解析算子**（直接实现 P0 同一 `Operator` 接口，统一复用 `source`/`target`/`when`/`on_error`）：
   - `logfmt` / `kv`（支持自定义字段/键值分隔符与引号转义）
   - `csv`（列名列表、分隔符、trim、列数不匹配策略）
   - `dissect`（零正则定界符模板，适合高性能固定格式如 Nginx/Tomcat）
   - `grok`（按实际需求评估，内置轻量精选模式库并限制编译开销，避免引入臃肿正则集）
2. **链复用与组合**：
   - 支持 `type = "use"` 或 `pipelines = ["base_json", "service_rules"]`；
   - 编译期做有向图环检测（cycle detection），并**展平为不可变一维算子切片**，运行期零额外跳转开销。
3. **静态字典映射（`mutate.translate`）**：
   - 支持本地小表（如状态码/错误码映射为中文或类别标签）及缺省回退值，启动/重载校验表大小上限。
4. **条件采样（`type = "sample"`）**：
   - 支持按百分比随机采样，以及按字段哈希（如 `trace_id` / `request_id`）一致性采样；被采样丢弃的事件同样走 P0 的 Drop Marker 有序推进位点。
5. **受控路由与失败隔离输出（`type = "route"`）**：
   - 按首条匹配规则从显式配置的白名单 `allowed_topics` 中选择 Kafka `topic`，未命中沿用当前优先级（采集项 `topic` → 全局 `topic`），防止日志字段任意篡改投递目的地；
   - 支持脱敏后的失败事件隔离输出（quarantine / DLQ topic）；`sensitive = true` 的处理链默认仍 fail-closed 丢弃，禁止把未完成脱敏的原文路由进 DLQ。

### 6.2 P2 · 多目的地、持久化缓冲与高级计算（需独立 RFC 评估）

1. **多目的地复制与分流**：
   - 引入命名 `outputs` 注册表，支持单条处理链向多个 sink 复制或按条件分流；
   - 必须同步设计**多 sink ACK 协调机制**（例如基于引用计数/最小水位线通知 `auditor`），明确“全部成功才推进”还是“仅主目的地推进”。
2. **磁盘缓冲与失败重放**：
   - 可参考仓库现有指标落盘设计 [writer-persistent-queue.md](writer-persistent-queue.md) 的 WAL/分段磁盘队列方案；
   - 明确接力边界：消息持久化写入本地磁盘队列后即可推进文件 `registry.json` 位点，同时配套队列容量上限、淘汰策略、重启重放与回压指标。
3. **脚本表达式、富化与有状态计算**：
   - **受限脚本表达式**：若未来声明式算子确实无法覆盖，再评估引入无副作用、编译期类型检查、带步数与内存预算的轻量表达式引擎（绝不默认开启）。
   - **GeoIP**：仅限本地 MMDB 文件，支持原子热加载与查不到时的默认策略。
   - **远程富化**：必须具备异步本地缓存、TTL、超时、限流和熔断降级，禁止在 `Processor` 主协程里做无保护同步 HTTP 调用。
   - **跨事件聚合与去重**：必须定义有界 LRU/TTL 状态窗口、内存上限、输出延迟及进程重启时的窗口丢失语义。
