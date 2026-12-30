# Issue 1562 日志可配置解析、字段处理与条件过滤：设计与演进方案

**本轮开发与验收已完成。** 截至 2026-12-30，P0、P1、P2 异步 Kafka 多目的地交付和磁盘缓冲均已合入 `main`（`726aacf9`）。[原始需求 #1562](https://github.com/flashcatcloud/categraf/issues/1562) 已关闭。高级计算由 [#1575](https://github.com/flashcatcloud/categraf/issues/1575) 独立跟踪，尚未实施。

| 阶段 | 已交付能力 | 已合入 PR |
| --- | --- | --- |
| P0 | 解析与字段处理、条件过滤、敏感保护、有序位点、热重载和离线预览 | [#1566](https://github.com/flashcatcloud/categraf/pull/1566) |
| [P1](issue-1562-log-processors-p1-plan.md) | 多格式解析与 Go RE2 Grok、片段复用、字典与采样、Topic 路由和元数据死信 | 方案 [#1567](https://github.com/flashcatcloud/categraf/pull/1567)，M1 [#1568](https://github.com/flashcatcloud/categraf/pull/1568)，M2 [#1569](https://github.com/flashcatcloud/categraf/pull/1569)，M3 [#1570](https://github.com/flashcatcloud/categraf/pull/1570) |
| [P2 多目的地](issue-1562-log-processors-p2-plan.md) | 异步 Kafka 复制、分流、全部目标有序确认与停机取消统计修正 | M1 [#1571](https://github.com/flashcatcloud/categraf/pull/1571)，M2/M3 [#1572](https://github.com/flashcatcloud/categraf/pull/1572)，修正 [#1574](https://github.com/flashcatcloud/categraf/pull/1574) |
| [P2 磁盘缓冲](issue-1562-log-spool-plan.md) | 队列与按目标重放、配置与持久化交接、Agent 生命周期与故障恢复 | 第一步 [#1573](https://github.com/flashcatcloud/categraf/pull/1573)，第二步 [#1576](https://github.com/flashcatcloud/categraf/pull/1576)，第三步 [#1577](https://github.com/flashcatcloud/categraf/pull/1577) |

配置示例见[日志采集说明](../logs/README.md)。上线前请核对[性能基准、故障验收与灰度回滚清单](issue-1562-log-acceptance.md)。磁盘缓冲默认关闭，启用会改变文件位点的确认时机。

下文保留 2026-12-29 以 `17b13423` 为基线的调研和 P0 设计，后续实现范围见第五、六节及各阶段方案。

---

## 一、背景与 P0 实施前的代码基线

在 `17b13423` 上，日志链路已经支持全局/采集项整行规则（`exclude_at_match`、`include_at_match`、`mask_sequences`）以及基于 `log_format` 的 Logstash JSON / Spring Boot 文本头解析。当时要支持可配置的通用解析、字段处理、敏感保护和条件过滤，存在以下 **8 个核心技术边界与缺口**：

| 模块 | P0 实施前的实现 | 关键缺口或风险 |
| --- | --- | --- |
| [processor.go](../logs/processor/processor.go)、[batch_strategy.go](../logs/sender/batch_strategy.go)、[auditor.go](../logs/auditor/auditor.go) | `processMessage` 在规则过滤丢弃时直接 `return`，不通知 `auditor`；`BatchStrategy` 在 `batch_max_concurrence > 0` 时并发发送多个 batch 并按完成顺序写入 `auditor`（普通非重试错误也会进入 `auditor`）；`RegistryAuditor.updateRegistry` 直接覆盖记录，无水位线或代次防护 | 文件末尾连续过滤或整文件过滤时位点无法推进，重启会重复读取；丢弃旁路写 `auditor` 或批内先发后丢会越过/倒退位点；同路径重开跨 pipeline 晚到确认可能覆盖新文件位点 |
| [producer.go](../logs/client/kafka/producer.go)、[destination.go](../logs/client/kafka/destination.go) | `batch_max_concurrence > 0` 时选用 `AsyncProducerWrapper`；其 `Send()` 仅将消息写入 Sarama `Input()` 即返回 `nil`，`successWorker` 直接丢弃成功回调，`errorWorker` 仅打印日志 | 异步入队不等于发送确认；若 A 尚未成功回调而 B 被过滤丢弃并推进位点，重启后会跳过 A 导致丢日志 |
| [processor.go](../logs/processor/processor.go)（diagnostic / Flush） | `diagnosticMessageReceiver.HandleMessage(*msg, redactedMsg)` 传入的 `*msg` 副本中，`msg.Content` 仍保留原始未脱敏字节；且 `Processor.run()` 与 `Processor.Flush()` 可并发消费 `inputChan`（处理 A 时未持有 `p.mu`，`Flush` 可抢先取出并发出 B） | 敏感模式仅遮盖 `redactedMsg` 或扩展字段仍可能经由 diagnostic 泄露原文；并发 `Flush` 可能在进入 `Sender` 前颠倒消息顺序（B 先于 A） |
| [structured.go](../logs/parser/structured.go) | `log_format = "logstash"` 将 MDC 数字/布尔强制转成字符串，跳过嵌套对象和数组；默认 `keep_raw_content = true` 将整行写入 `ExtraFields["content"]`；未匹配或解析失败时保留原文进入 `message` | 业务 JSON 字段不固定时无法提取；数字/布尔失真导致数值范围过滤困难；敏感信息可能经由 `content` 或失败回退原文泄露 |
| [cfg.go](../pkg/cfg/cfg.go) | 通过 `multiconfig` 同时支持 TOML、YAML、JSON 配置加载；`BurntSushi/toml` 对强类型字段错（如 `sensitive = "bad"`）直接失败，且默认忽略未知字段 | 强类型字段错误会在逐项校验前让整份 TOML 加载失败；拼写错误（如 `sensitve = true`）会静默退回 `sensitive = false`；混部/回滚期间旧版本会静默忽略新处理链而按明文采集 |
| [config.go](../config/config.go)、[agent.go](../agent/agent.go)、[logs_agent.go](../agent/logs_agent.go)、[http_provider.go](../inputs/http_provider.go) | `config.go` 中 `c.Logs.Validate()` 返回错误后被硬编码改写为 `invalid logs.file_close_timeout`；启动时非法 `item` 仅 warn 跳过，重载 `validateLogs` 拒绝整份配置；`agent.go` 在 `Logs` 变化时重建整个 `LogsAgent`；`http_provider` 当前仅注册指标 `inputs`，尚未接管日志下发 | 吞掉具体错误信息不利排障；逐项隔离需在 `LogsAgent` 内按稳定 ID 实现，并先区分整包解码失败与单项编译失败；敏感配置升级失败绝不能回退旧明文项 |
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
| **6. 敏感开关、导出策略、命名链与预览 CLI** | 声明敏感字段处理时默认关闭原文保留；首期默认扁平标量导出；命名链复用列在 P1；未限定预览 CLI 形态 | 保留**单一链级开关 `sensitive = true/false`**；`sensitive = false` 支持 `export.strategy = "explicit" \| "top_level"` 配合 `exclude` 和 `standard.consume`，**`sensitive = true` 强制只能使用 `explicit` 白名单并要求显式安全正文规则**；P0 落地 `[logs.pipelines.<name>]` 供 Pod 注解及容器级覆盖引用；预览采用子命令 `categraf logs test` | 单一开关无隐式猜测风险；普通链同时覆盖“白名单”与“自动导出顶层标量”高频场景；敏感链禁止 `top_level` 和原始正文回填杜绝新字段/原文意外泄露；Pod 按名称引用本就依赖命名链注册表；子命令模式与现有 `main.go` 服务 flag 解耦清晰 |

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
4. **`multiconfig` 兼容与未知键严格检查**：所有配置结构使用强类型字段；条件中的 `eq`、`in` 及 `mutate.set` 常量值在编译期统一归一化跨 TOML/YAML/JSON 的数字/布尔/字符串表示（如 `int` / `int64` / `uint64` / `float64`）。对**新处理链相关配置块**（`[logs.pipelines.*]`、`processors`、`when`、`export` 以及 `[[logs.items]]` 中新增处理链字段）启用严格未知键检查（如基于 `BurntSushi/toml` 的 `MetaData.Undecoded()`、JSON `DisallowUnknownFields` 或显式键白名单校验），避免拼写错误（如 `sensitve = true`）被静默忽略而退回 `sensitive = false`，同时不误伤旧配置中的历史无关字段。

### 4.3 校验、错误分层与隔离策略

- **错误定位**：所有校验和编译错误必须精确携带来源（`pipeline.<name>` / 稳定采集项 ID / `pod <ns>/<name>/<container>`）及步骤位置（`step[<idx>](id=<id>)`）。
- **透传修复**：修复 [config/config.go](../config/config.go) 吞掉 `c.Logs.Validate()` 具体错误的问题，确保调用方与日志都能拿到完整定位信息。
- **先区分两层错误（如实对齐 `cfg.LoadMain` 与 `agent.go` 现状）**：
  1. **解码层错误（TOML/YAML/JSON 语法或字段类型错）**：如 `sensitive = "bad"`，会在逐项校验前让 [cfg.go](../pkg/cfg/cfg.go) 的 `cfg.LoadMain` 整体失败。启动时报错；重载时保留上一版整体运行配置并报告解码错误。从明文切换为敏感保护时，上线前必须先用 `categraf logs test` 预检（或先停采再切换），避免整包解码失败后误以为新敏感保护已生效。
  2. **语义/编译层错误（未知键、正则错、路径错、引用不存在/无法解析的 `pipeline`、不安全组合等）**：在启动及 `LogsAgent` 重建时按**稳定采集项 ID** 隔离——禁止使用数组下标匹配旧项；稳定 ID 规则为：优先取显式 `item.name`，缺省时文件项取规范化 `type + ":" + path`（`pipeline` 按名称索引）。无法解析的 `pipeline` 引用一律暂停受影响项。
- **采集项复用与敏感变更优先级**：
  - **敏感升级/变更优先暂停（绝不回退旧明文）**：若旧项是明文或 `sensitive = false`，而新配置首次启用 `sensitive = true`（或修改为引用敏感链）但编译/引用失败，**严禁沿用旧版配置继续明文上报，必须暂停该采集项并计入 `config_invalid`**。
  - **允许复用上一版快照的条件**：仅当同时满足：① 稳定 ID 匹配；② 全局输出传输（`send_type` / 兼容模式）未发生破坏性切换；③ 新变更不是失败的敏感升级；④ 旧的不可变 `*CompiledPipeline` 快照本身校验有效。数组重排按稳定 ID 精确匹配；已删除的项正常停止并清理；新增项出错则 `warn` 跳过（暂停不采集）。
  - **全局公共/传输配置错误**（如 `send_to` 非法、TLS 配置错）：启动按原逻辑报错；重载保留上一版整体 `LogsAgent`。
  - **与 `http_provider` 的现状说明**：当前 [agent/agent.go](../agent/agent.go) 在 `Logs` 变化时会重建整个 `LogsAgent`，且 [inputs/http_provider.go](../inputs/http_provider.go) 目前仅注册了指标 `inputs`，尚未接管日志配置下发。P0 在 `LogsAgent` 内部落地上述稳定 ID 语义隔离与 `logs/status` 报错记录，未来日志远程下发接入时直接复用同一套校验与隔离引擎。
- **不可变快照与在途事件**：`CompiledPipeline` 绑定在 `LogSource` 上；已进入管道的 `Message` 持有原 `LogSource` 指针，配置切换期间在途事件沿用原配置；Pod 注解更新通过 [tailer.go](../logs/input/file/tailer.go) 的 `refreshPodSource` 原子切换。

### 4.4 内部事件模型与路径语法

参考 `gogstash` 的 `LogEvent` + OTel `cache` + Alloy `extracted` 思路，处理期内存结构与最终输出协议解耦，并**严格分离“只读输入原文”与“输出正文”**：

- **只读输入与输出槽位**：
  - `@raw`：**只读输入原文**（经过整行过滤/`mask_sequences` 后的原始行，不可覆盖）。`json` / `regex` 的默认 `source` 均为 `@raw`。
  - `@body`：**最终输出正文**（初始为 **Missing/未设置**；只有经过 `standard.message` 或 `mutate` 显式写入后才有值，最终写入 JSON 的 `message` 字段）。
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
| **`json`** | `source`（默认 `@raw`，支持字段内 JSON 字符串二次解析）、`target`（默认根工作区，可指向子路径或 `@tmp.xxx`）、`overwrite`（默认 `true`）、`on_error`（`keep` \| `drop`） | 仅接受 JSON 对象。同一对象内有重复键（包括嵌套对象）时记 `parse_error`，避免同名字段取值歧义。截断 JSON、非对象、超 `max_depth`/`max_fields` 记 `parse_error` 或 `limit_exceeded`；`sensitive = true` 时强制丢弃 |
| **`regex`** | `source`（默认 `@raw`）、`pattern`（Go RE2，至少包含 1 个命名捕获组 `(?P<name>...)`）、`target`（默认根工作区）、`overwrite`（默认 `true`）、`on_unmatched`（`continue` \| `drop`，默认 `continue`） | 启动/重载时预编译；未匹配归类 `unmatched`（非错误）；来源缺失按 `on_unmatched` 处理 |
| **`mutate`** | `set`（常量 map）、`copy`（`{ dst = "src" }`）、`rename`（`{ old = "new" }`）、`convert`（`{ field = "int\|float\|bool\|string" }`）、`mask`（`{ field = "placeholder" }`）、`remove`（路径数组）、`keep`（路径白名单）、`ignore_missing`（默认 `true`）、`overwrite`（默认 `false` 保护 `rename`/`copy` 目标冲突；`set` 默认覆写）、`on_error`（`keep` \| `drop`，默认 `keep`） | 单步内按固定确定顺序执行：`set` → `copy` → `rename` → `convert` → `mask` → `remove` → `keep`；如需自定义顺序，拆成多个 `mutate` 步骤即可。`convert` 失败记 `convert_error`；`mask` 对存在且非缺失的字段整体替换；`keep` 仅裁剪 `Fields`，不影响 `@tmp` 与标准槽位；`@raw` 只读，禁止作为写入目标。**`sensitive = true` 时**：禁止 `mutate`（`set`/`copy`/`rename`）读取 `@raw`，且禁止对包含 `mask` 或 `remove` 的 `mutate` 步骤附带 `when` 条件（`sensitive = false` 不受此限） |
| **`standard`** | `message`、`allow_empty_message`（默认 `false`）、`level`、`timestamp`、`timestamp_format`（单值或数组：`rfc3339` / `unix_s` / `unix_ms` / 自定义 Go layout）、`timezone`（默认 `UTC`）、`on_timestamp_error`（`keep_existing` \| `use_now` \| `drop`，默认 `keep_existing`）、`trace_id`、`span_id`、`consume`（默认 `false`，为 `true` 时移除已映射源字段） | `message` 显式写入 `@body`；`sensitive = true` 时禁止引用 `@raw`，且必须配置 `message` 或 `allow_empty_message = true`。级别归一化复用 [structured.go](../logs/parser/structured.go) 的 `statusFromLevel`；时间按候选格式依次解析，失败记 `convert_error` 并按 `on_timestamp_error` 处理 |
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
  - `"explicit"`（默认）：只导出 `export.fields` 显式声明的字段（支持嵌套提升与改名，如 `http_status = "http.status"`）。**当 `sensitive = true` 时，强制只能使用 `"explicit"`**（配置 `"top_level"` 在校验期直接报错，杜绝业务新增顶层敏感字段意外透传）。
  - `"top_level"`（仅 `sensitive = false` 可用）：自动导出 `Fields` 中全部顶层标量（跳过对象/数组/`null`/保留字段/`@tmp` 及 `export.exclude` 中的字段），同时可叠加 `export.fields` 提升嵌套字段或改名（`fields` 优先）。
- **禁止导出原始输入**：任何模式下均禁止在 `export.fields` 中引用 `@raw`（`@body` 仅通过显式映射生成，且 `sensitive = true` 下若未成功生成安全正文则整条事件已丢弃）。
- **`export.mode`**：
  - `"flat_string"`（默认）：标量按确定性规则转字符串写入顶层，完全兼容现有下游协议，不新增 `attributes` 包装层。
  - `"structured"`（显式开启）：允许输出原生数字/布尔与嵌套对象（仍不新增 `attributes` 包装层）。
- **标准映射输出**：`trace_id`、`span_id` 非空时写入顶层字符串（与现有 `log_format` 一致）；`@status`、`@timestamp` 写入 `status`、`timestamp`；`@body` 写入 `message`（`@body` 未设置时：`sensitive = false` 回退 `@raw`，`sensitive = true` 仅在 `allow_empty_message = true` 且无安全错误时输出 `""`，否则丢弃）。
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
  type = "json"               # 默认 source = "@raw"，解析到工作区根路径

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

  [[logs.pipelines.nested_json.processors]]
  id = "map_std"
  type = "standard"
  # sensitive = true 必须显式生成安全正文（或设 allow_empty_message = true），绝不回填 @raw
  message = "@tmp.inner.msg"
  allow_empty_message = false

  [logs.pipelines.nested_json.export]
  strategy = "explicit"       # sensitive = true 时强制只能使用 explicit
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
  - `sensitive = false`：解析/转换失败按 `on_error` 保留已做整行处理后的 `@raw` 或丢弃；`@body` 未显式设置时回退 `@raw`；允许显式开启 `keep_raw_content` 或使用 `export.strategy = "top_level"`。
  - `sensitive = true`（fail-closed）：
    1. **强制关闭原文保留**：不写入 `content` 副本（显式配置 `keep_raw_content = true` 校验报错）；
    2. **强制 `export.strategy = "explicit"` 且 `@raw` 仅限解析器读取**：校验期拒绝 `export.strategy = "top_level"`；`sensitive = true` 下仅允许 `json` / `regex` 解析算子读取 `@raw`，禁止 `mutate`、`standard`、`export` 直接或间接引用 `@raw`（堵死 `copy = { line = "@raw" }` 再映射到 `message` 的旁路）；
    3. **禁止给敏感脱敏步骤附带 `when`**：校验期直接拒绝在 `sensitive = true` 下给包含 `mask` 或 `remove` 的 `mutate` 步骤配置 `when` 条件，确保脱敏无条件执行（堵死“安全正文生成成功、遮盖被 `when` 跳过、白名单仍导出原值”的旁路）。违反时在校验/编译阶段精确报错：`categraf logs test` 返回非零退出码；启动/新增项 warn 并暂停；明文升敏感重载强制暂停；已有合法敏感链重载保留上一版合法敏感快照；K8s Pod 暂停对应容器采集。`sensitive = false` 时允许附带 `when`；
    4. **强制显式安全正文规则**：校验期必须配置 `standard.message`（且来源不得为 `@raw`）或显式设置 `standard.allow_empty_message = true`。运行期若 `@body` 未成功生成（如缺失 `msg` 字段、正则未命中、映射步骤被 `when` 跳过），仅在 `allow_empty_message = true` 且无安全错误时发出 `message: ""`，否则**一律丢弃并按 `sensitive_guard` 计数**，严禁从 `@raw` 回填；
    5. **异常一律丢弃**：发生 `parse_error`、深度/字段数/输出大小超限、或处理链因错误中止导致脱敏未完成时，**一律丢弃并按 `sensitive_guard` 计数**；
    6. **零旁路泄露**：原始未脱敏行绝不进入 `message`、`content`、`diagnostic`、Agent 日志或 `categraf logs test` 报错输出。其中 [processor.go](../logs/processor/processor.go) 调用 `diagnosticMessageReceiver.HandleMessage` 前必须构造安全副本（用处理后的安全正文覆盖 `msg.Content`），且已丢弃事件绝不送入 diagnostic。
- **两类脱敏边界**：`mutate.remove` / `mutate.mask` 仅作用于结构化提取后的字段；正文中独立出现的敏感文本（如异常栈、自由文本中的 Token/手机号）必须另配整行 `log_processing_rules` 的 `mask_sequences`（在进入处理链之前执行）。

### 4.10 丢弃事件有序推进文件位点（Drop-Safe Offset Ack）

1. **同一文件单管线流转、单协程消费与代次标识**：单个 `Tailer` 打开文件时分配进程内单调递增的 `Generation uint64`，写入 `Origin.Generation`，并固定绑定单一 `Pipeline`。改造 [processor.go](../logs/processor/processor.go) 的 `Flush()`，改为通过触发/完成 channel 交由 `run()` 唯一消费协程同步排空（与 `BatchStrategy.Flush` 一致），彻底消除 `run()` 与 `Flush()` 并发取消息导致进入 `Sender` 前乱序的问题。
2. **丢弃标记（Drop Marker）**：`Processor` 丢弃消息（含旧 `processing_rules` 过滤与新处理链 `drop`/错误丢弃）时，立即清空 `msg.Content = nil`、`msg.ExtraFields = nil`（释放内存并杜绝敏感泄露），置 `msg.Dropped = true`，**继续送入 `senderChan`**。
3. **HTTP (`BatchStrategy`) 有序确认**：
   - **批内载荷与确认记录分离**：网络发送载荷仅包含保留消息，而**确认记录（`ackEntries`）严格保留原始到达顺序**；批发送成功后按 `(Identifier, FileID, Generation)` 合并推进至本批覆盖的连续最大 offset。例如同一批交错读到保留 `A(10)`、丢弃 `B(20)`、保留 `C(30)` 时，最终直接推进至 `30`，不会出现 `10 → 30 → 20` 位点倒退。
   - **空 buffer 的丢弃标记同样受队列排序约束**：只有当**当前 `buffer` 为空且无任何在途未确认批次**时，`Dropped` 标记才可直接推进给 `auditor`（覆盖整文件过滤和文件末尾连续过滤，不发空 HTTP 请求）；只要前序还有未确认批次，即使 `buffer` 为空，新到的 `Dropped` 标记也必须进入 **Ordered Commit Queue** 排在其后，绝不能越过阻塞中的第 1 批。
   - **有界待确认队列与反压**：Ordered Commit Queue 设定明确容量上限（如按批数或消息数上限）；当第 1 批长期阻塞而后续批次先完成时，达到上限即对上游施加背压，避免内存无限增长。
   - **异常边界明确语义**：
     - `context.Canceled`（停机取消）：不推进位点；
     - 可重试错误：持续重试，不推进位点；
     - **单条本地确定超限（`> BatchMaxContentSize`）**：永远无法重试成功，记录错误日志与 `too_large` 丢弃计数后，转为**本地有序 Drop Marker**（排在前序未确认发送之后推进位点，不永久卡死整个文件）；
     - **整批不可重试 HTTP 错误（如 400/401/403 鉴权或配置错）**：**绝不向 `auditor` 提交失败批**（修正基线 `batch_strategy.go` 仍进入 `auditor` 的旧行为）。记录错误日志与 `non_retryable` 错误计数，将失败批 A 保持为未确认状态并阻塞后续 `B`（丢弃）和 `C`（已成功）的位点推进，配合有界队列反压暂停前进。暂停期间 `Flush` 结束等待，位点保持不变。停机或重载时在停止输入前唤醒已暂停的发送器，排空上游且不确认失败批和后续记录。健康管线继续正常发送和确认。**重启恢复保证边界（P0 不新增首次确认前起读点落盘）**：
       - 同一文件在非强制模式且启动模式不变时，有有效的已落盘 ACK 就从该位点续读；没有有效位点时，`beginning` 从头读，默认 `end` 从文件末尾读。冷启动时 `forceEnd` 始终从末尾读（即使已有 ACK），`forceBeginning` 始终从头读。
       - 文件**首次打开且尚无任何历史 ACK** 且使用默认 `end`（或 `forceEnd`），以及文件已轮转或位点超过 23 小时 TTL 过期时，冷重启沿用现有 `start_position` 语义（`end` 会 seek 到文件末尾，存在首次确认前的未确认丢失窗口）；进程内热重载仍通过 `Scanner.Resume` 保留内存进度。如需彻底消除首次确认前冷重启窗口，后续另行设计初始起读点与 `FileID` 的独立持久化记录。
4. **Kafka (`StreamStrategy` / `NewAsyncStrategy` + `logs/client/kafka`) 真实回调有序确认（纳入 M2）**：
   - **`SyncProducer`（`batch_max_concurrence == 0`）**：保持同步 `SendMessage` 确认成功后再推进 `auditor`；`Dropped` 标记跳过发送并按序推进。
   - **`AsyncProducer`（`batch_max_concurrence > 0`）**：改造 [producer.go](../logs/client/kafka/producer.go)，不再把入队等同于确认，也不再静默丢弃 `Successes()` / 仅打印 `Errors()`：
     - 每条发送消息分配递增序号并挂载至 `sarama.ProducerMessage.Metadata`；`Dropped` 标记共享同一序号序列，**不进入 Sarama broker，分配序号后立即在有序提交器中标为本地已完成**（无需等待不存在的 broker 回调），仅跟随更小序号的在途发送一起推进；
     - 独立确认器消费 `Successes()` 与 `Errors()`，**仅推进连续成功确认的前缀**（回调乱序完成时等待缺失序号；失败消息按重试策略重试且在成功前不推进后续位点）；
     - 限制在途未确认队列大小并提供背压；停机关闭时尝试排空已入队消息，未收到成功回调的条目绝不写入 `auditor`。
5. **Auditor 代次与单调防护**：[auditor.go](../logs/auditor/auditor.go) 的 `updateRegistry` 校验同一路径的 `(Generation, FileID)`：拒绝更旧 `Generation` 的晚到确认覆盖新打开的 tailer，并在相同 `(Generation, FileID)` 下拒绝更小 offset 倒退（防止同路径重开跨 pipeline 乱序覆写）。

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
- `--verbose` 输出每步状态（命中/跳过/字段变化/错误分类）；`sensitive = true` 下报错和预览默认**隐藏 `@raw` 及未脱敏中间值**，绝不回显原始敏感行；
- 配置校验失败返回非零退出码并输出定位到 `item`/`pipeline`/`step` 的错误，供 Web 后台或 CI 发布前预检。

### 4.12 安全限额、低基数指标与性能基准

- **默认限额（可按链覆盖）**：`max_depth = 16`、`max_fields = 256`、`max_output_bytes = 262144`（同时不得超过 `batch_max_content_size`）。
- **低基数 Prometheus 指标**（沿用 [logs/input/file/metrics.go](../logs/input/file/metrics.go) 注册方式，**严禁将日志内容、文件路径、容器名或 Pod 名放入标签**）：
  - 处理链层（事件和丢弃计数仅统计绑定了处理链的采集项，包括在整行规则阶段被过滤的事件）
    - `categraf_logs_processor_events_total{result}`：`kept` | `dropped` | `unmatched`
    - `categraf_logs_processor_errors_total{kind}`：`parse_error` | `convert_error` | `limit_exceeded` | `sensitive_guard` | `config_invalid`
    - `categraf_logs_processor_dropped_total{reason}`：`filtered` | `parse_error` | `convert_error` | `limit_exceeded` | `sensitive_guard`
  - 发送层（对应 §4.10 异常语义）：
    - `categraf_logs_sender_dropped_total{reason}`：`too_large`
    - `categraf_logs_sender_errors_total{kind}`：`non_retryable`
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
| 敏感模式安全正文与无条件脱敏边界（示例 C 成功、缺 `msg`、正则未命中、`when` 跳过、`@raw` 间接引用） | 仅输出显式生成的安全正文（或显式 `allow_empty_message = true` 时输出 `""`）；禁止从 `@raw` 回填；`sensitive = true` 下 `top_level`、`mutate.copy` 引用 `@raw`、以及给 `mutate(mask/remove)` 配 `when` 均在校验期拒绝；无条件遮盖在最终 JSON、diagnostic 与 `--verbose` 预览均无原值泄露 |
| Nginx 文本、CRI 分片、Docker 外层包裹 JSON | 正则提取状态码和耗时；容器日志先完成外层解码与多行合并，再执行新处理链 |
| 旧普通文本、`logstash`、`spring-boot` 配置 | 固定样本对比变更前后 HTTP/Kafka、TCP、Proto 编码及续读行为，旧配置无需迁移 |
| HTTP 批内交错、并发有序位点与异常语义 | 覆盖 `A(10)` 保留、`B(20)` 丢弃、`C(30)` 保留同批（只推进至 `30` 不倒退）；第 1 批阻塞、第 2 批先完成且空 `buffer` 收到丢弃标记 `D(40)`（`D` 必须排在第 1 批之后且队列有上限背压）；取消不提交；单条超限转有序 Drop Marker 推进并计 `categraf_logs_sender_dropped_total{reason="too_large"}`；A 批 400/403 不可重试错计 `categraf_logs_sender_errors_total{kind="non_retryable"}`、B 丢弃、C 成功时位点停在 A 前（**同一文件非强制模式不变且有有效 ACK 或 `beginning` 时冷重启从 A 前重读；有 ACK 的 `forceEnd` 从末尾、`forceBeginning` 从头读；无历史 ACK 的默认 `end` 模式验证热重载保留内存进度，并明示冷重启存在首次确认前窗口**） |
| Kafka `AsyncProducer` 回调有序确认 | 模拟 `Successes()` 乱序返回、`Errors()` 失败、发送与 `Dropped` 交错（`Dropped` 本地标记完成，不等待不存在的 broker 回调）、停机与重启；未确认成功前位点绝不前移，仅推进连续成功前缀 |
| `Processor.run` 与并发 `Flush` 顺序回归 | 阻塞消息 A 编码，放入消息 B 并并发调用 `Flush()`，输出顺序必须始终为 A、B |
| 同路径重开跨 pipeline 晚到确认 | 旧 tailer 代次（`Generation`）晚到的确认不覆盖新打开文件的位点 |
| 错误分层、未知键与敏感升级回退 | TOML 类型错（如 `sensitive = "bad"`）走整包解码失败并保留上一版；未知键拼写错误（如 `sensitve = true`）校验报错拦截，绝不静默变 `false`；明文旧项升级敏感链但引用无效时强制暂停该项（绝不回退旧明文）；重排/删除/新增坏项按稳定 ID 隔离 |
| K8s 撤回/降级停采模式回归 | 分别在 `collect_container_all = true` 与 `collect_container_all = false` 下验证停采/切换：确认存量 tailer 已实际停止或已切换至等价 `mask_sequences` 规则；验证全量采集模式下仅设 `categraf/logs.stdout.collect = "false"` 不能停采 |
| 其他生命周期回归 | 文件末尾连续过滤、整文件过滤、下游阻塞、文件轮转、重启续读、热重载在途事件、Pod 注解失效暂停与恢复 |

### 4.14 上线、K8s 调度与回滚门禁

由于 `BurntSushi/toml` 默认忽略未知字段，**旧版 Agent（以及仅合入 M1/M2 的中间构建）读到含 `processors` / `pipeline` 的配置或 Pod 注解时会静默忽略新处理链并按明文采集**。上线必须遵守以下门禁：

1. **完整就绪再开放**：M1–M4 在同一 PR 中提交。对外开放新配置能力前，必须同时具备处理链执行、敏感 fail-closed 校验（含安全正文、`explicit` 限制、未知键检查、`@raw` 与 `when` 限制）、HTTP/Kafka 有序位点确认和 `categraf logs test` 离线预览。
2. **下发端能力校验**：任何配置下发平台在推送包含 `processors` / `pipeline` 的配置前，必须先校验目标 Agent 版本能力，禁止下发给不支持该能力的旧版本。
3. **K8s Pod 调度范围控制**：Pod 注解不经由 Agent 配置下发平台；启用 `categraf/logs.stdout.pipeline`（及容器级覆盖）前，必须确保**所有可调度节点**的 DaemonSet 均已升级至支持版本，灰度期间须通过 `nodeSelector` / `affinity` / taint 将带敏感注解的 Pod 严格限制在已升级节点上。
4. **降级与回滚纪律**：回滚 Categraf 版本或撤回 `pipeline` 前，必须**先确认受影响日志源已实际停采**（例如：停用对应文件采集项、将容器加入 `container_exclude`、或在 `collect_container_all = false` 模式下关闭 `categraf/logs.stdout.collect`），**或确认等价整行 `mask_sequences` 脱敏规则已生效**；**严禁只删除 `pipeline` 引用却保持采集开启**。注意：[launcher.go](../logs/input/kubernetes/launcher.go) 仅在 `collect_container_all = false` 时检查 `categraf/logs.stdout.collect`（[conf/logs.toml](../conf/logs.toml) 示例默认为 `true`），全量采集模式下将 `collect` 设为 `"false"` **不能**停采。共享过滤器可能缓存旧的 `container_exclude`，不能仅凭配置热重载成功判定已停采。须核实目标文件的 tailer 已退出，必要时在保留原脱敏规则的前提下重启并复核。

---

## 五、方案与实施记录

P0 的四个阶段随 [#1566](https://github.com/flashcatcloud/categraf/pull/1566) 一并合入。后续的解析与路由、多目的地交付、磁盘缓冲分别按独立方案验收，合入记录见文首。

### P0 交付与验证

| 阶段 | 主要交付内容 | 涉及目录/文件 | 验证重点 |
| --- | --- | --- | --- |
| **M1 · 配置与核心引擎** | 配置结构体、新配置块未知键严格校验、路径预编译（`@raw`/`@body`/`@tmp`）、条件树、5 个算子、`sensitive = true`（强制 `explicit` + 安全正文规则 + `@raw` 仅限解析器 + 禁止 `mutate(mask/remove)` 带 `when`）与限额状态机、引擎与基准测试 | `config/logs/`、`logs/processor/pipeline/` | 单元测试覆盖全部算子/条件/含点号键名/二次 JSON/跨格式类型归一化/未知键拦截/安全正文与 `@raw` 旁路阻断；3 组 `Benchmark` |
| **M2 · 主流水线与有序位点** | 接入 `Processor`（含 `HandleMessage` 安全副本与 **`Flush` 单消费协程串行化**）、JSON 编码器保留字段与导出模式扩展、Drop Marker、`BatchStrategy` 批内合并/有界 Ordered Commit Queue/400·403 不提交/超限有序 Drop、**Kafka `AsyncProducer` 真实回调有序确认（Drop 本地完成）**、`Auditor` 代次与单调防护 | `logs/message/`、`logs/processor/`、`logs/sender/`、`logs/client/kafka/`、`logs/auditor/` | Issue 5 类验收样例、旧格式对比回归、`run`/`Flush` 并发顺序、HTTP 交错/并发/阻塞/取消/超限/400·403、Kafka 异步乱序/失败/Drop 本地完成/停机重启、跨代次晚到确认 |
| **M3 · 错误隔离与 K8s 联动** | `config/config.go` 错误透传、解码层 vs 语义层错误划分、未知键与非法引用拦截、按稳定 ID 的 `warn & skip` 与敏感升级强制暂停、`logs/status` 报错记录、Pod/容器级注解及失效暂停 | `config/config.go`、`agent/logs_agent.go`、`logs/input/kubernetes/launcher.go` | TOML 解码错 vs 未知键 vs 单项语义错、明文升敏感失效暂停、重排/删除/局部坏项隔离、热重载在途事件不变、Pod 注解失效暂停与恢复 |
| **M4 · 离线预览、指标与文档** | `categraf logs test` 子命令（敏感模式默认隐藏 `@raw` 与未脱敏中间值）、低基数 Prometheus 指标、`conf/logs.toml` 与 `logs/README.md` 示例、脱敏边界、升级前预检与 K8s 灰度/回滚门禁文档 | `main.go`、`logs/processor/pipeline/`、`conf/logs.toml`、`logs/README.md` | CLI `--verbose`/`--format json`/stdin/敏感脱敏/非零退出码测试、指标标签基数核查 |

---

## 六、P1 与 P2 交付边界

### 6.1 P1 · 格式覆盖、规则复用、采样与路由

- [P1 方案](issue-1562-log-processors-p1-plan.md)覆盖 `logfmt`、`kv`、`csv`、`dissect`、`preset` 和受限 Go RE2 `grok`。`use` 和 `pipelines` 在编译期检查循环并展开片段。
- `translate` 是独立的静态字典算子。`sample` 支持按来源计数的 `counter` 和按字段一致性采样的 `hash`。采样丢弃仍按顺序推进位点。
- `route` 从白名单中选择 Topic。Kafka 使用物理 Topic，HTTP 只更新 JSON 载荷中的 `topic`，不改变 URL。死信队列只接受 `metadata_only` 替代件。

### 6.2 P2 · 多目的地、持久化缓冲与高级计算

对启用了 `delivery` 的命名 Kafka 文件链，文件侧的确认条件取决于是否开启 `logs.spool`。

| 模式 | 允许向 Auditor 交接位点的条件 | 下游中断时的行为 |
| --- | --- | --- |
| [默认远端确认](issue-1562-log-processors-p2-plan.md) | 当前事件的全部选定目标成功，且前序事件已完成 | 失败目标阻塞后续位点，窗口满后向读取端回压 |
| [可选磁盘缓冲](issue-1562-log-spool-plan.md) | 对应批次的文件与目录同步完成，且前序交接已完成 | 后台按目标重放，临时故障时可继续落盘至容量上限，永久拒绝暂停交接 |

两种模式下，丢弃标记都不能越过未确认的前序记录。Auditor 接收位点后还需把 `registry.json` 刷盘。进程异常退出可能产生重复，首次确认前的冷重启仍受起读策略和源文件留存限制。

[高级计算 #1575](https://github.com/flashcatcloud/categraf/issues/1575) 跟踪本地 GeoIP、远程富化、受限表达式、跨事件聚合与去重。HTTP 批量复制、HTTP 与 Kafka 混投、带原文的失败回放属于独立扩展，本轮没有开放。

高级计算的设计约束仍需在独立 RFC 中验证。

- **受限脚本表达式**：若未来声明式算子确实无法覆盖，再评估引入无副作用、编译期类型检查、带步数与内存预算的轻量表达式引擎（绝不默认开启）。
- **GeoIP**：仅限本地 MMDB 文件，支持原子热加载与查不到时的默认策略。
- **远程富化**：必须具备异步本地缓存、TTL、超时、限流和熔断降级，禁止在 `Processor` 主协程里做无保护同步 HTTP 调用。
- **跨事件聚合与去重**：必须定义有界 LRU/TTL 状态窗口、内存上限、输出延迟及进程重启时的窗口丢失语义。
