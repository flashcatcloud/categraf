# 日志采集

日志采集模块源自 Datadog logs-agent。完整配置示例见 [conf/logs.toml](../conf/logs.toml)。

## 结构化日志解析

文件采集项可通过 `log_format` 开启结构化解析；不配置时保持原始日志行。

| `log_format` | 行为 |
| --- | --- |
| 不配置 | 按原始文本采集，不解析 |
| `logstash` | 解析 Logstash JSON 事件，适合 Spring Boot `logging.structured.format.file=logstash` |
| `spring-boot` | 优先解析 Logstash JSON；不是 JSON 时兼容 Spring Boot 默认文本格式和 client 文本格式 |

`logstash` 的字段映射：

| 日志字段 | 处理 |
| --- | --- |
| `message` | 作为输出 `message`（日志正文）；有 `stack_trace` 时追加到正文并保留换行 |
| `content` | 原始 JSON 行输出为顶层字段 `content`，兼容按 `_msg` 文本检索 |
| `@timestamp` | 作为事件时间；无法解析时使用采集时间 |
| `level` | 映射为 `status`：`TRACE`/`DEBUG` → `debug`，`INFO` → `info`，`WARN`/`WARNING` → `warn`，`ERROR` → `error`，`FATAL`/`CRITICAL` → `critical` |
| `logger_name` | 输出为顶层字段 `logger` |
| `thread_name` | 输出为顶层字段 `thread` |
| `trace_id` / `traceId` | 输出为顶层字段 `trace_id` |
| `span_id` / `spanId` | 输出为顶层字段 `span_id` |
| 其他顶层字段（MDC） | 字符串、数字、布尔值统一以字符串输出为同名顶层字段；对象和数组忽略 |

解析成功后，空 `message` 在没有堆栈时仍为空。原始 JSON 默认保留在 `content`，可用 `keep_raw_content = false` 关闭。两种格式共用 Logstash JSON 识别逻辑，`@version` 和 `logger_name` 均可省略。

`mdc_allow_keys` 和 `mdc_deny_keys` 按原始键名筛选要提取的 MDC 标量，拒绝名单优先。由标准字段映射出的 `level`、`logger`、`thread`、`trace_id`、`span_id` 不受影响。例如，拒绝 `logger` 会过滤同名 MDC，仍可从 `logger_name` 提取日志器名称。

**MDC 过滤只控制提取字段。** 默认的 `content`、正文和未匹配的原始行仍可能包含敏感值。需要脱敏时请使用 `mask_sequences`，该规则在结构化解析之前执行。

说明：
- `spring-boot` 的纯文本回退模式支持 Micrometer 的 `[traceId-spanId]` 和 `trace_id=… span_id=…`，只提取 level/thread/logger/trace_id/span_id，不解析行内时间戳，事件时间使用采集时间。
- JSON、TCP 和 Proto 编码均优先使用解析到的事件时间。
- 结构化字段（`content`、`logger`、`thread`、MDC 等）通过 JSON 编码输出；`send_type=tcp`（RawEncoder）或 `use_proto=true`（ProtoEncoder）不会携带这些 extra fields，建议配合 HTTP/Kafka JSON 发送使用。
- 未匹配的文本行和缺少 `@timestamp` 的 JSON 行保持原样；不支持的 `log_format` 会导致配置校验失败。

```toml
[[logs.items]]
type = "file"
path = "/opt/logs/spring-boot/spring.log"
source = "spring-boot"
service = "my-app"
log_format = "logstash"
```

Spring Boot structured 日志是单行 JSON，不需要配置 `multi_line`。默认滚动归档文件以 `.gz` 结尾，categraf 不解压，`path` 不要匹配到 `.gz` 文件。

### Kubernetes Pod 标准输出

在 Pod 的 `metadata.annotations` 中指定应用日志格式。容器运行时的 Docker JSON 或 CRI 外层格式由解码器单独处理。

```yaml
metadata:
  annotations:
    categraf/logs.stdout.collect: "true"
    categraf/logs.stdout.log_format: "spring-boot"
```

支持 `logstash` 和 `spring-boot`。如果格式写错，采集器会记录警告并继续按原始文本采集该 Pod 的日志。

## source、service 与 tags

- `source`：日志来源类型，输出为 `fcsource`，例如 `spring-boot`、`tomcat`、`nginx`。它不是文件路径，也不参与结构化解析。
- `service`：服务名，输出为 `fcservice`。
- `tags`：键值标签，输出到 `fctags`。推荐写成 `key:value` 或 `key=value`；没有分隔符的 tag 不会写入 JSON 的 `fctags`。

`source` / `service` 的取值优先级：

```text
配置字段 source/service > 运行时 source/service > 同名标签 source/service
```

**升级注意**：已有采集项如果没有配置 `source` 或 `service`，运行时也没有提供对应值，但存在同名标签，原先为空的 `fcsource` 或 `fcservice` 将使用标签值。依赖空值筛选的查询需要相应调整。

`[logs]` 下可以配置对所有日志源生效的全局 `tags`；`[[logs.items]]` 下的 `tags` 会追加到对应采集项。同名 key 的优先级为：

```text
[[logs.items]].tags > 运行时标签（如 filename） > [logs].tags
```

示例：

```toml
[logs]
tags = ["namespace:spring-boot", "profile:pre"]

[[logs.items]]
type = "file"
path = "/opt/app/logs/spring.log"
source = "spring-boot"
service = "my-app"
tags = ["component:api"]
log_format = "logstash"
```

全局 tags 同样适用于容器日志等非文件采集项。

### 重命名字段和标签

在对应的 `[[logs.items]]` 下添加规则，例如去掉 `mdc_` 前缀。

```toml
[[logs.items.log_processing_rules]]
name = "strip-mdc-prefix"
type = "replace_key"
pattern = "^mdc_(.+)$"
replace_placeholder = "$1"
```

规则作用于提取后的字段和全局、运行时、采集项三类标签。字段重名时优先保留未改名的目标字段。多个字段改为同一新键时，取原键字典序最靠前的值。同一层标签改名冲突时采用相同规则。不同层的 JSON 标签重名时沿用上述标签优先级，`source` 和 `service` 按改名后的标签回退。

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
