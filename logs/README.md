# 日志采集

日志采集模块源自 Datadog logs-agent。完整配置示例见 [conf/logs.toml](../conf/logs.toml)。

按日志格式选择入口。Spring Boot 或 Logstash 固定格式可用[结构化日志解析](#结构化日志解析)。需要按字段过滤、脱敏或路由时，先试[日志 ETL 快速入门](#日志-etl-快速入门)，再查[处理链配置](#文件和-kubernetes-日志处理链)。

## 结构化日志解析

文件采集项可通过 `log_format` 开启结构化解析。采集器先对整行应用过滤和脱敏规则，再解析处理后的内容。

| `log_format` | 行为 |
| --- | --- |
| 不配置 | 按文本采集，跳过结构化解析 |
| `logstash` | 解析 Logstash JSON 事件，适合 Spring Boot `logging.structured.format.file=logstash` |
| `spring-boot` | 优先解析 Logstash JSON，未匹配时尝试识别下方示例中的两种文本头 |

解析 Logstash JSON 时，两种模式都要求 `@timestamp` 为非空字符串，允许省略 `@version` 和 `logger_name`。`message` 和 `stack_trace` 出现时必须是字符串。可以只提供非空的 `stack_trace`，也可以将 `message` 设为空字符串。

带有 `"ecs.version"` 或 `"ecs": {"version": …}` 的事件、正文类型不符的 JSON 和其他未匹配的行会保留过滤和脱敏后的原文。即使设置了 `keep_raw_content = false`，这些行也会作为 `message` 发送。

匹配到 Logstash JSON 后，采集器按下表生成 JSON 输出。

| 日志字段 | 处理 |
| --- | --- |
| `message` | 作为输出 `message`（日志正文）；有 `stack_trace` 时追加到正文并保留换行 |
| 整行 JSON | 默认将整行文本写入顶层字段 `content`。若配置了脱敏规则，写入的是处理后的文本。可用 `keep_raw_content = false` 关闭 |
| `@timestamp` | 按 RFC 3339 解析事件时间。解析失败时保留已有时间，未设置时间时使用编码时的当前时间 |
| `level` | 映射为 `status`：`TRACE`/`DEBUG` → `debug`，`INFO` → `info`，`WARN`/`WARNING` → `warn`，`ERROR` → `error`，`FATAL`/`CRITICAL` → `critical` |
| `logger_name` | 输出为顶层字段 `logger` |
| `thread_name` | 输出为顶层字段 `thread` |
| `trace_id` / `traceId` | 输出为顶层字段 `trace_id` |
| `span_id` / `spanId` | 输出为顶层字段 `span_id` |
| 其他可提取的顶层字段（MDC） | 数字和布尔值转为字符串。字符串原样保留，包括首尾空白和空字符串。跳过对象、数组、`null` 和输出保留字段 |

`mdc_allow_keys` 和 `mdc_deny_keys` 按原始键名筛选要提取的 MDC 标量，拒绝名单优先。由标准字段映射出的 `level`、`logger`、`thread`、`trace_id`、`span_id` 不受影响。例如，拒绝 `logger` 会过滤同名 MDC，仍可从 `logger_name` 提取日志器名称。

**MDC 过滤只控制提取字段。** 默认的 `content`、正文和未匹配的原始行仍可能包含敏感值。需要脱敏时请使用 `mask_sequences`，该规则在结构化解析之前执行。

要发送 `content`、`logger`、`thread` 和 MDC 等额外字段，请使用 HTTP 或 Kafka 的 JSON 输出。TCP 文本编码和 Proto 编码均不携带这些额外字段。开启结构化解析后，TCP 文本编码将正文和堆栈中的回车、换行分别转义为字面量 `\r` 和 `\n`，保留帧末尾的换行分隔符。

### 文件采集示例

```toml
[[logs.items]]
type = "file"
path = "/opt/logs/spring-boot/spring.log"
source = "spring-boot"
service = "my-app"
log_format = "logstash"
```

每行一个 JSON 事件时无需配置 `multi_line`。请让 `path` 只匹配要采集的未压缩日志文件。文件采集项设置了不支持的 `log_format` 时，该项校验失败。

### 文本回退示例

`spring-boot` 模式可识别以下两种文本头。

```text
2026-01-01T00:00:00.000Z  INFO 123 --- [demo] [group] [main] a.b.App : ready
2026-01-01 00:00:00.000 WARN  [123] [worker] [a.b.Client#?:?] - retry
```

匹配后保留整行正文，提取日志级别、线程和日志器名称，按级别设置 `status`。第一种格式中，线程名之前的应用名和应用组均可省略。线程名之后可带 `[traceId-spanId]` 或 `trace_id=… span_id=…`，其中 trace ID 和 span ID 分别为 32 位和 16 位十六进制数。文本模式不解析行内时间戳。

### Kubernetes Pod 标准输出

启用容器日志采集后，在 Pod 的 `metadata.annotations` 中指定应用日志格式。解码器先处理容器运行时的 Docker JSON 或 CRI 外层格式。

```yaml
metadata:
  annotations:
    categraf/logs.stdout.collect: "true"
    categraf/logs.stdout.log_format: "spring-boot"
```

创建日志源时，采集器读取 `logstash` 或 `spring-boot`。如果格式写错，采集器会记录警告并继续按文本采集。添加、修改或删除格式注解后，当采集器为同一容器和文件重新发现日志源时，后续转发的消息使用新格式。删除格式注解可恢复文本采集，已转发的消息仍使用原来的格式。

不只是格式注解：修改 Pod 的 annotations 或 labels 后，采集器会为同一容器重新发现日志源。重新发现同一容器、同一文件的日志源时，若原采集器（tailer）仍在正常运行，会直接切换到新日志源，无需重新打开文件；后续消息改用新日志源的配置，包括 `log_format`、过滤和脱敏规则（`exclude_at_match`、`include_at_match`、`mask_sequences`）、`topic`、`source`、`service` 和 tags。若原采集器已经停止（例如移除和添加日志源之间恰好发生了一次扫描），则会重新打开文件，从已记录的位置继续读取。多行合并（`multi_line` 规则）在采集器开始读取文件时确定，只修改该规则时，需要等文件轮转或重启 Pod 才会生效。

`categraf/logs.stdout.processing_rules` 必须是合法的 JSON 数组。值为空或为 `[]` 表示不使用规则；若无法解析，采集器会记录错误并暂停该容器的采集，而不是按空规则继续发送，避免原本被脱敏的内容明文上报。修正注解后，采集从上次记录的位置继续，暂停期间写入的日志会被补采。如果暂停期间文件被轮转，采集器会从新文件开头读取，避免跳过新文件开头的日志；旧文件中暂停后才写入、尚未读取的部分不会再补采。

#### 已终止 Pod 的采集时限

Pod 的容器（含 init 容器和原生 sidecar）全部终止超过 `kubernetes_pod_expiration_duration` 秒后，采集器移除该 Pod 的日志源并停止读取，运行中和等待中的 Pod 不受影响。

| 配置 | 采集时限 |
| --- | --- |
| 不配置或 `0` | 900 秒 |
| 正数 | 对应秒数 |
| 负数，如 `-1` | 不限时，直到 Pod 从 kubelet 列表中消失 |

以下情况中，超过时限时尚未读取的日志不会补采：

- 下游较慢或日志量大，采集积压超过时限。
- Categraf 停止期间 Pod 终止，恢复采集时已超过时限。

如果需要采全 Job 等短生命周期 Pod 的日志，请按最长积压或停机时间调大该值。

读取位置超过 23 小时未更新会被清除。时限超过 23 小时或设为 `-1` 时，重启 Categraf 可能从头重复采集早已终止的 Pod。

## 续读与文件轮转

registry 按文件路径记录读取位置，同时记录该位置所属文件的身份（Linux/macOS 为 inode，Windows 为卷序列号和文件索引）。Linux/macOS 不使用设备号，因为 LVM、NFS、btrfs 子卷等的设备号在重启或重新挂载后可能变化，会导致所有文件被误判为已轮转并从头重发。重新开始读取某个路径时（容器日志源暂停后恢复、日志源被移除后重新添加、agent 重启），如果该路径上已经是另一个文件，或文件比记录的位置还短，采集器会从文件开头读取，而不是在新文件上沿用旧位置。

- 旧版本写入的 registry 没有文件身份，此时只能按文件大小判断，新文件已超过旧位置的轮转无法识别；新版本运行后写入的记录会带上文件身份。
- 旧文件被删除后，文件系统可能把同一个 inode 分配给新文件，这种情况下无法识别为轮转，行为和以前一致。

## source、service 与 tags

- `source`：日志来源类型，输出为 `fcsource`，例如 `spring-boot`、`tomcat`、`nginx`。它不是文件路径，也不参与结构化解析。
- `service`：服务名，输出为 `fcservice`。
- `tags`：键值标签，输出到 `fctags`。推荐写成 `key:value` 或 `key=value`；没有分隔符的 tag 不会写入 JSON 的 `fctags`。

`source` / `service` 的取值优先级：

```text
配置字段 source/service > 运行时 source/service > 同名标签 source/service
```

**升级注意**：已有采集项如果没有配置 `source` 或 `service`，运行时也没有提供对应值，但存在同名标签，原先为空的 `fcsource` 或 `fcservice` 将使用标签值。依赖空值筛选的查询需要相应调整。

`[logs]` 下的全局 `tags` 适用于所有日志源。`[[logs.items]]` 下的 `tags` 只适用于对应采集项。输出 JSON 的 `fctags` 时，同名标签按以下顺序取值。

```text
[[logs.items]].tags > 运行时标签（如 filename） > [logs].tags
```

示例：

```toml
[logs]
tags = ["namespace:demo", "env:test"]

[[logs.items]]
type = "file"
path = "/opt/app/logs/spring.log"
source = "spring-boot"
service = "my-app"
tags = ["component:api"]
log_format = "logstash"
```

全局 tags 同样适用于容器日志等非文件采集项。

## 文件停止与轮转宽限时间

`file_close_timeout` 控制单个文件采集器（tailer）停止或轮转时的宽限时间，单位为秒。

| 配置 | 有效宽限时间 |
| --- | --- |
| 不配置 | 60 秒 |
| `file_close_timeout = 0` | 60 秒 |
| `file_close_timeout = 60` | 60 秒 |
| 其他合法正整数 | 对应秒数 |

**升级到包含文件 FD 释放修复的版本后，沿用旧配置、不添加此字段也会启用默认 60 秒宽限。** 不配置或配置为 `0` 均不能保留以前下游堵塞时无限等待的行为；此配置没有“无限等待”或“禁用超时”的特殊值。

## 配置位置与作用范围

该参数放在 `conf/logs.toml` 的 `[logs]` 下，与 `scan_period`、`open_files_limit` 同级。它对日志模块下所有文件采集项生效，不属于 `[[logs.items]]`，不支持为单个 item 覆盖。所有文件使用相同宽限时间，但各文件独立计时。

以下是配置层级片段，需与发送目标等完整配置一起使用：

```toml
[logs]
file_close_timeout = 60

[[logs.items]]
type = "file"
path = "/var/log/app/*.log"
```

## 何时开始计时

计时从已经启动的 tailer **首次收到停止请求或进入轮转流程**开始。常见触发场景：

- Scanner 发现旧文件消失或不再选择该文件，随后请求停止。
- 采集配置移除，或 Scanner/Agent 停止时请求停止文件采集。
- Scanner 检测到文件轮转，让旧 tailer 进入轮转流程。

每个 tailer 的重复停止请求不会重置计时；轮转过程中再收到普通停止请求也不会延长期限。未启动的实例无需等待完整宽限时间。

**Kafka/HTTP 持续写入失败或单纯下游阻塞不会自行启动计时。** 如果文件仍在正常采集、没有进入停止或轮转流程，就不会因为写入失败满 60 秒而关闭它。`scan_period` 决定周期扫描间隔，文件删除至被发现需要时间，之后还需要清理，因此不能把该值理解为“删除后精确 60 秒释放 FD”。

## 到期行为与日志丢失风险

普通停止会停止后续读取，尝试排空当前已读块及 decoder 中的内容；不保证把旧文件剩余内容全部读完。轮转则允许旧文件在宽限期间继续读取，以接收轮转后仍追加到旧文件的日志。

宽限到期后，tailer 取消阻塞的数据交接和转发，丢弃尚未交付的剩余输出，推进读协程关闭文件句柄及 decoder 清理。未读取的旧文件内容、未成功交给 decoder 的块或尚未转发的消息可能丢失。**下游健康或已经恢复，也不代表积压已排空；轮转期限仍可能造成丢日志。** 调小超时会缩短旧文件的读取机会，调大会延长停止中实例可能持有已删除文件 FD 和磁盘空间的时间。

例如：使用默认值时，Kafka 在 12:00 开始持续失败；Scanner 到 12:05 才发现旧文件被删除并请求停止，则约在 12:06 触发超时取消（仍需清理），而不是 12:01。如果期间没有触发停止或轮转，这个超时不会生效。

已经交给共享 pipeline 的消息继续遵循现有发送重试和确认流程，此配置不会清空共享队列，也不是 Kafka 请求超时或端到端投递成功保证。没有新增持久化积压队列、归档回采或自动补回被丢弃日志的能力。

## 校验与关闭边界

负数或换算为 Go `time.Duration` 后溢出的值无效。启用日志采集时，配置初始化会报错并阻止 Agent 启动；`logs.enable = false` 时跳过此项语义校验。TOML 类型错误仍由配置加载器处理。

此宽限用于解除 channel 背压，不能强制打断任意卡在内核中的文件系统 I/O。Agent 外层关闭仍采用原有 30 秒等待及额外 5 秒等待策略，不能据此承诺进程退出前必然等待完整的文件宽限、投递全部日志或完成最终 checkpoint 刷盘。

实现与验证范围见 [FD 释放修复说明](../docs/issue-1531-log-file-fd-release-plan.md)。

## 日志 ETL 快速入门

**开源版从 v0.5.31、企业版从 v0.5.59 开始支持日志 ETL。** 可以在文件采集项或 Kubernetes 容器标准输出上解析日志、清洗字段、过滤事件，再通过 Kafka 或 HTTP 发送 JSON。TCP 文本和 Proto 输出不支持处理链。升级全部采集节点后再启用，旧版本可能忽略新字段并发送原文。

### 过滤成功的健康检查，保留失败请求

假设网关把请求写成单行 JSON。我们希望丢弃成功的 `/health` 请求，保留失败的健康检查和普通业务请求，同时隐藏手机号、删除令牌。先在独立的 `etl-demo` 目录创建 `logs.toml`，仅用于预览。

```toml
[logs]
enable = true
send_type = "kafka"
send_to = "127.0.0.1:9092"
topic = "gateway"
run_path = "/var/lib/categraf"

[logs.pipelines.gateway]
sensitive = true
processors = [
  { type = "json" },
  { type = "mutate", convert = { "http.code" = "int" }, mask = { phone = "***" }, remove = ["token"] },
  { type = "drop", when = { and = [{ field = "http.path", eq = "/health" }, { field = "http.code", gte = 200, lt = 300 }] } },
  { type = "standard", message = "msg", level = "lvl" },
]

[logs.pipelines.gateway.export]
fields = { http_status = "http.code", phone = "phone" }

[[logs.items]]
name = "gateway_file"
type = "file"
path = "/var/log/gateway/*.log"
pipeline = "gateway"
```

运行以下命令。`--item 0` 选中第一个采集项，`--sample -` 从标准输入逐行读取。离线预览不需要 Kafka、源日志文件或可写的位点目录。

```sh
categraf logs test --configs etl-demo --item 0 --sample - --verbose <<'EOF'
{"http":{"path":"/health","code":"200"},"lvl":"INFO","msg":"ok"}
{"http":{"path":"/health","code":"503"},"lvl":"ERROR","msg":"timeout","phone":"13800000000","token":"demo-secret"}
{"http":{"path":"/orders","code":"200"},"lvl":"INFO","msg":"created"}
EOF
```

标准输出应有两条 JSON。第一条输入命中 `drop`，原因可在标准错误中查看。以下仅列出剩余两条的关键字段。

```jsonl
{"message":"timeout","status":"error","http_status":"503","phone":"***"}
{"message":"created","status":"info","http_status":"200"}
```

- `json` 将字段提取到当前事件中。`http.code` 指嵌套字段，`mutate.convert` 将字符串转成整数，后面的 `gte` 和 `lt` 才能做数值比较。
- `standard` 把 `msg` 和 `lvl` 映射到正文和级别。`status` 是日志级别，另用 `http_status` 存 HTTP 状态码。`export.fields` 左边是输出名，右边是取值路径。扩展字段默认输出为字符串。
- `sensitive = true` 要求显式指定安全正文和导出字段。解析失败或安全正文缺失时会丢弃事件。`mask` 只替换指定字段的值，若 `msg` 中也含手机号，要先用整行规则 `mask_sequences` 脱敏。

### 应用到现有配置

将命名链和文件项合入 `conf/logs.toml`，沿用现有的 `[logs]`，按环境配置发送地址、认证和有写权限的 `run_path`。已有文件项只需增加 `pipeline = "gateway"`，避免同一路径被重复采集。`[logs]` 下的整数 `pipeline` 控制并行度，`[[logs.items]]` 下的字符串 `pipeline` 引用处理链。

上线前用 `categraf logs test --configs conf --item 0 --sample sample.log --verbose` 再检查一次，按实际顺序替换索引。预览通过后加载配置，向匹配的文件追加一条新日志并在目标端核对。默认起读位置可能跳过启动前已存在的内容。

## 文件和 Kubernetes 日志处理链

HTTP 和 Kafka 的 JSON 输出支持命名处理链、文件项内联处理链及片段组合。整行过滤与 `mask_sequences` 先执行，再按配置顺序运行处理步骤。每个文件项只能选择 `log_format`、`pipeline`、`pipelines`、内联 `processors` 其中一种。未配置时沿用原有行为。

以下示例相互独立，涉及多目的地和落盘的示例会注明依赖的配置。各例中的 `--item 0` 请按实际采集项顺序调整。

在已有的 `[logs]` 中设置 `send_type = "http"` 或 `"kafka"`，随后增加以下配置。

```toml
[logs.pipelines.safe_json]
sensitive = true

[[logs.pipelines.safe_json.processors]]
type = "json"

[[logs.pipelines.safe_json.processors]]
type = "mutate"
mask = { phone = "***" }
remove = ["token"]

[[logs.pipelines.safe_json.processors]]
type = "standard"
message = "msg"
level = "level"

[logs.pipelines.safe_json.export]
fields = { phone = "phone" }

[[logs.items]]
name = "app"
type = "file"
path = "/var/log/app/*.log"
pipeline = "safe_json"
```

发布前可以从标准输入或样本文件验证配置。`--item` 从 0 开始，包含全局与采集项的整行处理规则。样本一行代表一条已解码事件。标准输出只写保留事件的 JSON，`--verbose` 将步骤结果写入标准错误。配置无效时返回非零退出码。预览不会启动采集、连接下游或读写位点文件。

```sh
echo '{"msg":"ok","level":"INFO","token":"private","phone":"123"}' | categraf logs test --configs conf --pipeline safe_json --sample - --verbose
categraf logs test --configs conf --item 0 --sample sample.log --format json
```

Pod 可使用 `categraf/logs.stdout.pipeline: "safe_json"`，容器级 `categraf/logs.stdout.<容器名>.pipeline` 优先。发现注解变更并移除旧来源后，采集器立即暂停使用旧规则读取和转发新日志。已交给处理链的消息继续使用原配置。引用无效时保持暂停，修复注解后按现有位点规则恢复。先升级所有目标节点的 Agent，再启用处理链。旧版本会忽略新字段。降级前确认相关 tailer 已停采，或已有等价的整行遮盖规则。

`standard.level` 写入的 `@status` 已归一化，例如 `ERROR` 对应 `error`，`WARNING` 对应 `warn`。后续 `when` 条件和字段导出都使用该值。无法识别的级别保留原状态。敏感链中，已执行的 `allow_empty_message = true` 只对当前事件生效。后续只映射级别或时间的 `standard` 步骤会保留该设置，重新指定 `message` 或显式设置 `allow_empty_message` 时按新步骤的策略处理。

`json` 算子拒绝同一对象内的重复键，包括嵌套对象，避免不同解析器对同一字段取值不一致。普通链按 `on_error` 处理 `parse_error`，敏感链丢弃该事件。`overwrite = false` 时，已存在的目标会保留，`rename` 也会保留源字段。父路径为标量时仍会报转换错误。

`categraf_logs_processor_events_total` 和 `categraf_logs_processor_dropped_total` 只统计绑定了处理链的采集项，包含进入链之前被整行规则过滤的事件。计算丢弃率时，分母应包含 `kept`、`unmatched` 和 `dropped`。

敏感链使用显式导出，解析异常、超限或缺失安全正文会丢弃。`mask` 仅替换指定字段，`msg` 内的自由文本要另配 `mask_sequences`。发送层按顺序确认位点，HTTP 不可重试错误会阻塞后续确认。首次确认前，若文件项因处理链配置错误暂停，在同一进程内修复并重载时会保留原起读位置，前提是采集项 ID、路径、起读模式和文件身份不变。移除采集项会清理该内存记录。默认 `end` 模式下，冷重启仍可能跳过首次确认前的内容。详见[处理链设计、样例和重启边界](../docs/issue-1562-log-processors-plan.md)。

### 单行日志解析

以下处理链可放入 `logs.toml`，通过文件项的 `pipeline` 或 Pod 注解引用。每步默认读 `@raw`，也可用 `source` 读取已提取的字符串。`target` 默认写到工作区根，指定路径时写入整个解析对象。`overwrite = false` 保护已存在的目标。解析失败时不发布半条记录，普通链按 `on_error` 处理，敏感链丢弃。`regex`、`kv`、`dissect`、`preset` 和 `grok` 未匹配时默认继续，也可设置 `on_unmatched = "drop"`。`json`、`logfmt` 和 `csv` 的格式错误走 `on_error`，不接受 `on_unmatched`。

```toml
[logs.pipelines.app_logfmt]
sensitive = true
processors = [
  { type = "logfmt" },
  { type = "mutate", remove = ["token"] },
  { type = "standard", message = "msg", level = "lvl" },
]

[logs.pipelines.audit_csv]
sensitive = true
processors = [
  { type = "csv", columns = ["ts", "app", "detail"] },
  { type = "kv", source = "detail", quote = '"', target = "@tmp.kv" },
  { type = "standard", message = "@tmp.kv.action", timestamp = "ts" },
]

[logs.pipelines.access_dissect]
sensitive = true
processors = [
  { type = "dissect", pattern = '%{client_ip} - - [%{ts}] "%{method} %{path} %{proto}" %{status} %{bytes}', on_unmatched = "drop" },
  { type = "standard", message = "path", timestamp = "ts", timestamp_format = "02/Jan/2006:15:04:05 -0700" },
]
[logs.pipelines.access_dissect.export]
fields = { http_status = "status", method = "method" }

[logs.pipelines.app_grok]
sensitive = true
processors = [
  { type = "grok", pattern = '^%{LOGLEVEL:lvl} %{SERVICE:app} %{DATA:msg} token=%{GREEDYDATA}$', patterns = { SERVICE = "api|web" }, on_unmatched = "drop" },
  { type = "standard", message = "msg", level = "lvl" },
]
[logs.pipelines.app_grok.export]
fields = { service = "app" }

[logs.pipelines.web_error]
sensitive = true
processors = [
  { type = "preset", name = "nginx_error", on_unmatched = "drop" },
  { type = "standard", message = "msg", level = "level" },
]
```

```sh
echo 'lvl=ERROR msg="order failed" token=private' | categraf logs test --configs conf --pipeline app_logfmt --verbose
echo '2026-12-24T09:00:00Z,web,"action=""open file"" code=200"' | categraf logs test --configs conf --pipeline audit_csv
echo 'ERROR api request failed token=private' | categraf logs test --configs conf --pipeline app_grok --verbose
```

- `logfmt` 和 `kv` 的键是字面量，值均为字符串。重复键报 `parse_error`，数值比较前请用 `mutate.convert`。`logfmt` 支持双引号及 JSON 转义，双引号内的控制字符必须转义（例如制表符写作 `\t`），裸键和空值都得到空字符串。
- `kv` 默认按空白分段，按第一个 `=` 分隔键值。`field_split` 和 `value_split` 可改为非空且不冲突的字面量。可选 `quote` 为单引号或双引号，反斜杠可转义引号和自身。`trim_key`、`trim_value` 指定两端要去除的字符集。忽略没有分隔符的片段，整行无键值对时记 `unmatched`。
- `csv` 按单条记录处理，拒绝换行，双引号内的 `""` 表示一个引号。`columns` 必填且列名唯一。`separator` 默认逗号，限单个 ASCII 字符。`trim_space = true` 去除字段首尾空白。`on_column_mismatch` 默认 `error`，`truncate` 仅容许多列，`pad_empty` 仅容许缺列并填充空字符串。输入列数和声明列数均受 `max_fields` 限制。
- `dissect` 从左到右匹配字面分隔符。`%{http.code}` 写嵌套字段，`%{["http.code"]}` 写字面量键，`%{@tmp.x}` 直接写临时路径，`%{}` 跳过。`%{a->}` 跳过紧随其后的重复分隔符，`%{+a}` 用空格追加，`%{+a/-}` 用短横线追加。相邻占位符必须由字面量隔开。

`preset` 只提取字段，时间和级别映射仍由 `standard` 完成。内置模板覆盖以下常见行格式，其他变体可用自定义 `regex` 或 `dissect`。

| `name` | 提取字段 |
|---|---|
| `nginx_combined` | `client_ip`、`user`、`ts`、`request`、`status`、`bytes`、`referer`、`user_agent` |
| `nginx_error` | `ts`、`level`、`pid`、可选 `tid` 和 `connection`、`msg` |
| `syslog_rfc3164` | 可选 `priority`、`ts`、`hostname`、`app`、可选 `pid`、`msg` |
| `syslog_rfc5424` | `priority`、`version`、`ts`、`hostname`、`app`、`procid`、`msgid`、`structured_data`、可选 `msg` |

#### 受限 Grok

`grok` 在加载配置时展开模式，使用 Go 标准库 `regexp`（RE2 语法）编译一次。`%{NAME:field}` 提取字符串，`%{NAME}` 只匹配。至少需要一个提取字段。默认搜索子串，整行匹配请加 `^` 和 `$`。可用 `target` 将结果写入嵌套对象或 `@tmp`。像上例一样省略敏感值的字段名，可以只匹配该值，不将其写入工作区。

- 内置 `IP`、`IPV4`、`IPV6`、`PORT`、`WORD`、`DATA`（非贪婪）、`GREEDYDATA`、`URI`、`URIPATH`、`HTTPDATE`、`TIMESTAMP_ISO8601`、`NUMBER`、`INT`、`LOGLEVEL`。时间模式只匹配文本格式，实际时间校验交给 `standard`。
- `patterns` 是当前算子私有的模式表，最多 64 条，值可以组合 RE2 表达式和 Grok 引用。模式名和字段名区分大小写，须符合 `[A-Za-z_][A-Za-z0-9_]*`。禁止覆盖内置模式、循环引用、未知引用、重复字段及原生正则命名捕获。
- 每条引用路径最多 4 层（包含内置模式），展开后最多 8192 字节，包含生成的分组。编译时校验所有自定义定义。此子集不支持 Logstash 全部模式、环视、反向引用或 `%{INT:code:int}` 式转换，类型转换请用 `mutate.convert`。

输出中的 `status` 是保留字段。要保留 HTTP 状态码，请像示例一样映射到 `http_status`。敏感模式仍需选取安全正文，`msg`、`request` 或 URL 本身含有敏感值时应先脱敏。

### 片段复用、字典映射和采样

`[logs.fragments.<name>]` 仅接受 `processors` 和可选的 `sensitive`。命名入口和片段用 `use` 引用片段，文件项也可以用非空 `pipelines` 列表按顺序组合片段。`pipeline`、Pod 注解和 `logs test --pipeline` 只接受命名入口。片段和入口应使用不同名称。

```toml
[logs.fragments.app_fields]
sensitive = true
processors = [
  { type = "logfmt", id = "parse" },
  { type = "mutate", remove = ["token"] },
  { type = "translate", source = "method", target = "action", dictionary = { GET = "read", POST = "write" }, fallback = "other" },
]

[logs.fragments.app_output]
processors = [
  { type = "sample", mode = "hash", key_field = "request", rate = 0.5, when = { field = "lvl", eq = "INFO" } },
  { type = "standard", message = "msg", level = "lvl" },
]

[logs.pipelines.app_requests]
sensitive = true
processors = [
  { type = "use", fragment = "app_fields" },
  { type = "use", fragment = "app_output" },
]
[logs.pipelines.app_requests.export]
fields = { action = "action" }

[[logs.items]]
type = "file"
path = "/var/log/app.log"
pipelines = ["app_fields", "app_output"]
sensitive = true
[logs.items.export]
fields = { action = "action" }
```

```sh
echo 'lvl=INFO request=42 method=GET msg=ok token=private' | categraf logs test --configs conf --pipeline app_requests --verbose
```

文件项也可用 `--item 0` 预览，索引按实际配置调整。`--verbose` 展示片段引用路径和原始步骤编号。编译时按入口规则展开片段，最多嵌套 8 层、展开后最多 64 个步骤。禁止循环引用和带条件的 `use`。含敏感片段的入口必须开启 `sensitive` 并提供安全正文。仅删除字段无法阻止普通入口回填原文。导出、原文保留和字段限额由入口指定。

- `translate` 按标量的字符串形式精确匹配 1 至 1024 条字符串字典项，默认覆盖源字段。未命中且未指定 `fallback` 时不写入。缺失字段默认跳过，`ignore_missing = false` 时按 `on_error` 处理。`overwrite = false` 保护已有目标。
- `sample` 的 `rate` 取值为 `(0, 1]`，1 全量保留。默认 `counter` 按命中条件的事件累积比例，每个采集项、每个采样步骤独立计数，重建来源后重新计数。例如 `rate = 0.5` 保留第 2、4、6 条。
- `mode = "hash"` 使用 `xxhash64` 对 `key_field` 采样。命中相同条件的同键日志在相同采样率下决策一致。上例仅采样 INFO，ERROR 全部保留。键缺失或非标量时 `on_missing_key` 默认 `keep`，也支持 `drop` 和 `fallback_counter`。敏感入口禁止从 `@raw` 读取字典或采样键。
- 采样丢弃计入 `categraf_logs_processor_dropped_total{reason="sampled"}`，不发送正文，仍按发送顺序确认文件位点。

### Topic 路由与死信队列

HTTP 和 Kafka 的 JSON 处理链可以在入口声明 `allowed_topics`。下面的入口将 ERROR 发送到 `app-alerts`，普通记录沿用文件项的 `topic`，未设置时使用全局 `logs.topic`。解析失败的记录只发送一条元数据到 `app-dlq`。

```toml
[logs.pipelines.app_routing]
sensitive = true
allowed_topics = ["app", "app-alerts", "app-dlq"]
processors = [
  { id = "decode", type = "json" },
  { type = "route", rules = [{ when = { field = "lvl", eq = "ERROR" }, topic = "app-alerts" }] },
  { type = "standard", level = "lvl", message = "msg" },
]

[logs.pipelines.app_routing.dead_letter]
enable = true
mode = "metadata_only"
topic = "app-dlq"
include_errors = ["parse_error", "convert_error", "limit_exceeded"]

[[logs.items]]
type = "file"
path = "/var/log/orders.json"
pipeline = "app_routing"
topic = "app"
```

```sh
printf '%s\n' '{"lvl":"ERROR","msg":"timeout"}' 'invalid' | categraf logs test --configs conf --pipeline app_routing --verbose
```

离线预览的标准输出为实际编码的 JSON，诊断中 `dlq=true` 表示死信。预览静态文件项的默认 Topic 时请改用 `--item` 和对应索引。预览不发送请求、不写位点。

- 入口可以是命名链、内联处理链或文件项的片段组合。片段可含 `route`，由入口统一提供白名单和死信策略。展开后最多一个 `route`，按配置顺序采用第一条命中规则，支持外层 `when`。目标为静态名称，无法通过 `@topic` 或导出字段覆盖。
- 使用路由或启用死信必须声明非空白名单。规则和死信目标、非空 `item.topic`（含 Pod 注解）都必须在名单内。全局 `logs.topic` 为可信默认值。HTTP 仅改写 JSON 顶层 `topic`，仍使用原 `send_to` 和批次。Kafka 写入对应物理 Topic。
- `dead_letter` 仅支持 `metadata_only`。默认错误类型如示例所示，需捕获敏感链缺少安全正文的情况可追加 `missing_safe_body`。普通链 `on_error = "keep"` 仍走正常投递，过滤和采样丢弃仅推进位点。
- 死信正文为空，仅包含来源元数据、状态、时间、`dlq_error_kind`、`dlq_step_path` 和传输字段 `topic`，Kafka 另含来源键 `msg_key`。请勿在来源标签或步骤 ID 中配置敏感值。死信不含原始日志、导出业务字段或追踪 ID，不能用于回放原文。
- 业务记录超过 `max_output_bytes` 可转死信。最终编码记录超过 `batch_max_content_size` 时按 `too_large` 在本地丢弃，按顺序确认位点。Broker 权限拒绝、非法 Topic 或 Broker 限长拒绝会暂停位点推进，修复配置后重载恢复。后续确认不会越过失败记录。
- 重载编译失败时，若旧路由、死信或非空静态目标被撤销，或无法确认新白名单，暂停受影响来源。在途记录仍按旧快照排空。先升级全部目标节点再启用新配置。

`categraf_logs_processor_routed_total{outcome}` 统计带路由的正常编码记录（`matched` 或 `default`）。`categraf_logs_processor_dlq_total{reason}` 统计已构造的死信，原业务事件仍计入丢弃数。投递成功以发送确认和位点为准。

### 异步 Kafka 多目的地复制与分流

仅适用于管理员配置的文件项和命名处理链。设置 `send_type = "kafka"`、`batch_max_concurrence > 0`，在命名链中添加 `delivery` 表。以本节前面的 `app_routing` 为例，以下配置将普通事件投主集群，告警同时投主集群和归档集群，死信仅投隔离集群。完整配置与复测方法见 [P2 方案](../docs/issue-1562-log-processors-p2-plan.md)。

```toml
[logs.outputs.archive]
send_to = "archive.example.org:9092"
allowed_topics = ["app-alerts"]

[logs.outputs.quarantine]
send_to = "quarantine.example.org:9092"
allowed_topics = ["app-dlq"]

[logs.pipelines.app_routing.delivery]
app = ["main"]
app-alerts = ["main", "archive"]
app-dlq = ["quarantine"]
```

- `main` 指现有主集群，最多再注册 7 个目标。名称限 `[a-z][a-z0-9_]{0,31}`，不同集群的 Broker 地址不得重复。每个目标独立配置 `send_with_tls`、`tls_ca`、`tls_cert`、`tls_key`、`tls_key_pwd`、`tls_server_name` 和 `sasl_enable`、`sasl_user`、`sasl_password`、`sasl_mechanism`、`sasl_version`、`sasl_handshake`、`sasl_auth_identity`。凭据和证书不继承。支持 PLAIN、SCRAM-SHA-256 和 SCRAM-SHA-512。生产环境请启用 TLS。
- 入口白名单和投递表必须覆盖规则目标、实际默认 Topic（包括回退到全局的值）和死信。每个命名输出还须单独允许对应 Topic。死信使用独占 Topic 和一个目标。业务字段和 Pod 注解不能指定目标。离线 `logs test --item 0 --verbose` 在标准错误输出中显示命中的逻辑名称。
- 默认等待所有选定目标成功才提交该位点。慢目标会阻塞所有声明 `delivery` 的源，普通源使用独立发送池。启动连接失败、绑定失败或永久拒绝时，修复后显式重载。崩溃重读可能产生重复。每个多目标 Sender 最多 256 个槽，按 `batch_max_content_size` 计算的在途编码载荷预算为 64 MiB，客户端和上游缓冲另计。
- `categraf_logs_delivery_total{outcome}` 统计提交的逻辑事件（`committed`）、发送层重试次数（`retry`）和暂停次数（`paused`）。`categraf_logs_delivery_inflight` 记录占用槽数，`categraf_logs_delivery_head_wait_seconds` 记录队首等待时长分布。

### 可选的 Kafka 文件日志磁盘缓冲

适用于 Linux 和 macOS 上声明了 `delivery` 的文件项。省略 `logs.spool` 即关闭。开启后，批次写入文件并完成文件与目录同步，才允许 Auditor 推进位点。Kafka 在后台按目标重放。崩溃可能造成重复，接收端应能去重。本地卷丢失可能导致已提交位点的数据无法找回。

在上例的文件项中增加 `name = "app_file"`，为运行账户预建 `<run_path>/log-spool` 独占目录，权限设为 `0700`。队列载荷未加密，请使用受保护的本地卷。确认所有实例已升级后再追加以下配置。

```toml
[logs.spool]
enable = true
max_bytes = 67108864
batch_records = 256
batch_bytes = 4194304
linger_ms = 100
sources = { app_file = "v1" }
targets = { main = "primary/payments", archive = "backup/payments", quarantine = "isolate/ops" }
```

`sources` 覆盖所有投递表文件项，值为策略版本。`targets` 覆盖所有命名目标和 `main`，值为管理员指定的稳定集群标识和授权域。请按实际环境设置，不要填密钥。示例配额为 64 MiB，满时暂停写入，不清理旧批次。灰度前用 `categraf logs test --item 0 --sample -` 校验。该命令不创建目录或连接集群。

升级、变更身份、迁移或关闭前，先停写源文件，等待队列排空，停机后复查目录。配置或恢复检查失败可能暂停全部静态文件项。详见[配置限制、撤权处置和观测指标](../docs/issue-1562-log-spool-plan.md)及[性能基准、故障验收与灰度回滚清单](../docs/issue-1562-log-acceptance.md)。
