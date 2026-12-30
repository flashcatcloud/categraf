# Issue 1562 P2 实施方案 · 多目的地复制、分流与有序确认

基线为 [#1570](https://github.com/flashcatcloud/categraf/pull/1570)（`f5d20dd9`）。承接 [总体方案第 6.2 节](issue-1562-log-processors-plan.md) 和 [P1 受控路由与失败隔离](issue-1562-log-processors-p1-plan.md)。

**已完成。** M1 [#1571](https://github.com/flashcatcloud/categraf/pull/1571) 和 M2/M3 [#1572](https://github.com/flashcatcloud/categraf/pull/1572) 实现异步 Kafka 复制、分流与有序确认。[#1574](https://github.com/flashcatcloud/categraf/pull/1574) 修正了停机取消的暂停指标统计。[磁盘缓冲与失败重放](issue-1562-log-spool-plan.md) 的三个步骤也已合入，最终接入见 [#1577](https://github.com/flashcatcloud/categraf/pull/1577)。

下文说明**未启用磁盘缓冲**时的远端确认语义。两种模式的测试条件和故障表现见[验收记录](issue-1562-log-acceptance.md)。

## 1. 交付约定

例子是把普通业务日志送到主集群，错误日志同时送到主集群和归档集群，解析失败时只向隔离集群发送元数据。一次采集、一次脱敏、一次采样，每个输入位点只生成一个交付决定。

| 输入的最终结果 | 投递 | 允许向 Auditor 提交的条件 |
| --- | --- | --- |
| 正常事件 | 静态选定的一个或多个目的地 | 所有选中目的地确认成功 |
| 命中 DLQ 的失败事件 | 仅向指定的一个目的地发送 P1 元数据替代件 | 隔离目的地确认成功 |
| 丢弃、采样未保留、编码后超过本地发送上限 | 仅保留位点标记 | 排到队首即完成，不产生请求 |
| 空选择、越界、回执缺失或明确拒绝 | 停止提交 | 修复配置或故障后从可恢复位点重读 |

上表所有行都受前序位点约束。**先完成的后续事件不能越过未确认的队首**。本地超限在复制前按公共上限判断，远端拒绝超大记录则按永久失败处理。

现有 [Sender.send](../logs/sender/sender.go) 确认主目的地后调用 `Additionals.SendAsync`，无法判断副本最终是否写入。沿用它会让归档故障静默丢数据。默认模式等待所有选中目标确认，慢目标会阻塞该组 Sender。未启用时保留旧行为，禁止给同一条记录叠加两套复制机制。

## 2. 配置与绑定

首个生产入口限定为管理员配置的文件项、命名处理链和同协议的异步 Kafka 集群。沿用 P1 的 `route` 条件树和首条命中规则。以最终 Topic 查静态投递表，避免重复执行条件或从 JSON 正文获取地址。

```toml
[logs]
enable = true
send_type = "kafka"
send_to = "primary.example.org:9092"
topic = "app"
batch_max_concurrence = 2

[logs.outputs.archive]
send_to = "archive.example.org:9092"
allowed_topics = ["alerts"]

[logs.outputs.quarantine]
send_to = "quarantine.example.org:9092"
allowed_topics = ["dead"]

[logs.pipelines.app]
allowed_topics = ["app", "alerts", "dead"]

[[logs.pipelines.app.processors]]
type = "json"
on_error = "drop"

[[logs.pipelines.app.processors]]
type = "route"
rules = [{ when = { field = "level", eq = "error" }, topic = "alerts" }]

[logs.pipelines.app.dead_letter]
enable = true
topic = "dead"

[logs.pipelines.app.delivery]
app = ["main"]
alerts = ["main", "archive"]
dead = ["quarantine"]

[[logs.items]]
type = "file"
path = "/var/log/app.log"
pipeline = "app"
```

- `main` 固定为现有主目的地。扩展注册表最多 7 项，名称采用 `[a-z][a-z0-9_]{0,31}`，保留 `main`，按名称排序后分配内部编号。拒绝重复名称、未知键、空地址、同一规范化地址的重复注册。名称只在配置中引用。
- 沿用集群级 Kafka 版本和投递参数。每个命名目的地独立解析 TLS、SASL 和凭据，禁止把主集群的密钥带给其他集群。[Kafka 构造函数](../logs/client/kafka/destination.go) 使用各目标的配置快照创建独立客户端。连接失败须关闭已创建的客户端，不能静默缩减目标集合。
- `delivery` 一旦出现，入口必须声明 `allowed_topics`。绑定时校验规则、静态默认值（`item.topic` 优先于 `logs.topic`）和启用的 DLQ。所有可达 Topic 都须非空、在入口白名单内，且有显式映射。每个映射键也必须在白名单内，含点号的键须按 TOML 引号规则书写。拒绝不存在的目的地、空列表、重复引用及超出目标自身白名单的 Topic。DLQ 独占一个 Topic，映射长度必须为 1。
- 输出只能由入口声明。禁止片段、业务字段、模板和 Pod 注解定义或覆盖目标。首版拒绝 Pod 绑定带 `delivery` 的链，包括间接选择已配置入口。拒绝同步 Kafka、TCP、Proto、HTTP 与该入口组合。其他入口无 `delivery` 时只走现有路径。
- 输出表与路由规则一起编译。使用处理器内部的 `TargetTopic` 或绑定时冻结的默认值选择位图，严禁反解析载荷中的 `topic`。`DLQ` 按替代件重新选目标，清除正常事件的选择。固定同一条消息所有副本的 Topic、Key 和编码内容，线路上不增加配置名或位图。

## 3. ACK 协调与资源上限

[NewMultiOutputStrategy](../logs/sender/multi_output.go) 复用 [有序提交队列](../logs/sender/batch_strategy.go)。注册表在构造时复制。目的地须支持异步提交、带退避的同步重试和相同的取消信号。

1. 单一发送协程按输入顺序分配序号。每条记录占一个槽，标记也占槽。验证非空位图与注册表边界，再把只读载荷交给每个选中目标。每次提交返回独占的单结果缓冲通道，回调只写通道，不接触位点。
2. 队首按注册表顺序消费各副本结果。后到的副本可以先成功，结果保存在自己的通道中。每次只移除已确认的副本。窗口未满时可继续接收新事件。没有为每条记录或副本创建协程。
3. 瞬时错误仅通过该目的地的 `Send` 退避重试，等待真实结果。禁止调用全局 `Sender.send`。按序等待意味着前一个副本持续重试时，会延迟发现另一个副本的永久失败。超时和退避都必须可取消。
4. 永久失败、无结果关闭、单个客户端意外取消都暂停提交并唤醒 `Flush`。正常停机先排空健康记录，强制取消时不补造成功结果。待发送协程退出后由持有者关闭所有客户端并排空回调。旧回执不能复用到新一代 Sender。
5. 所有副本完成后只向 Auditor 提交一次原始位点。上限为每个 Sender 的 `limit` 个逻辑槽、`8 × limit` 个回执，保留的编码内容长度之和至多 `limit × maxBytes`。上游通道、消息元数据、客户端缓冲与网络副本需另计。生产绑定设置每个多目标 Sender 编码内容预算 64 MiB，窗口取 `min(256, floor(预算 / maxBytes))`，不能容纳一条时拒绝配置。窗口满时停止分发，压力传回文件读取端。

例如 10 同投 A/B，20 为丢弃标记，30 只投 B。B30 与 A10 成功时不能提交任何一条。B10 失败只重试 B10，成功后依次释放 10、20、30。B10 永久拒绝则三条都不提交。这只约束位点顺序，不能保证两个集群的可见顺序一致。

### 恢复边界

- [Auditor](../logs/auditor/auditor.go) 的内存确认与 `registry.json` 刷盘存在时间差。进程崩溃后，从已保存的位置重读可能重复投给部分或全部已成功目标。接收端需要自行处理重复。没有跨集群事务、持久化副本进度或精确一次保证。
- 恢复依赖源文件仍可读、首次 ACK 前的起读策略及轮转宽限期。文件删除、首次启动从末尾读取、重启后规则或采样状态变化都可能导致无法复现原交付决定。该阶段不承诺磁盘级可靠重放。
- 生产重载按源停止新读取，排空旧代或取消，完成交接后才启用新代。新配置无法绑定时，涉及多目标的源一律暂停，不沿用旧快照或退回主目的地。覆盖删除、改址、凭据轮换、撤销路由或默认 Topic、DLQ、从多目标退回单目标的失败变更。已提交给客户端的请求无法撤回，紧急撤权需同时在服务端执行。

### 运行时隔离与重试

普通源使用原有发送池。所有声明 `delivery` 的文件源共用一个[独立 Pipeline](../logs/pipeline/delivery.go)，含独立主集群 Producer 和各命名 Producer。注册表整体建立，任何命名客户端创建失败都会释放已创建的客户端并暂停这组文件源。归档端持续失败会阻塞同组源，不占用普通源的 Sender。两组共用 Auditor，文件初读、轮转和重试都按绑定选择通道。

仅在处理链绑定或命名客户端创建阶段按源隔离。整份配置无法解码、主端点无效或模块级重载被拒绝时，沿用 Agent 事务回滚语义，原配置仍可能运行。要立即撤销权限，应在 Broker 侧执行。修复客户端初始化或永久拒绝后，显式重载会重建失败的投递链路，即使文件内容未变。健康实例在配置无变化时保持运行。

## 4. 交付与验收

| 步骤 | 范围 | 验收 |
| --- | --- | --- |
| [P2-M1 #1571](https://github.com/flashcatcloud/categraf/pull/1571) | 发送层策略与回归基准 | 乱序、缺失回执、部分失败、定向重试、标记、超限、窗口回压、刷新和停机。双 Kafka 模拟回调检查实际 Topic、Key、Value 与重试目标 |
| [P2-M2 #1572](https://github.com/flashcatcloud/categraf/pull/1572) | 配置编译、按源绑定与离线预览 | 严格校验未知键、白名单与权限撤销。`logs test --verbose` 仅展示允许的逻辑名称，不连接目标、不打印地址及认证信息。普通源和投递源分别绑定，非法投递配置只暂停相关源 |
| [P2-M3 #1572](https://github.com/flashcatcloud/categraf/pull/1572) | 异步 Kafka 接入、生命周期与观测 | 同进程混合普通和多目标源、配置切换、真实集群故障恢复、文件位点及重启回归。按固定结果枚举统计投递、重试、暂停，观测在途槽数和队首等待时间。禁止目标名、地址、Topic、文件路径作为指标标签 |

[双集群验收](https://github.com/flashcatcloud/categraf/pull/1572#issuecomment-8207390494)覆盖归档端暂停和恢复、重启续读及两端计数。启用磁盘缓冲后，源位点可以先于远端确认前移，见[中断与强杀恢复实测](https://github.com/flashcatcloud/categraf/pull/1577#issuecomment-8209466110)。

### 如何复测

- 本地执行 `go test -mod=readonly -race ./logs/... ./config/...` 和 `go test -mod=readonly -race -run TestLogsKafkaDeliveryIsolationAndReload ./agent`，检查白名单、授权失败隔离、重载、位点与恢复。发送层基准为 `go test -mod=readonly -run '^$' -bench OrderedOutputs -benchmem ./logs/sender`。
- 真实 Kafka 验收需两个独立的临时集群，分别预建一个单分区、无其他写入者的 `cg1562` Topic。将 `CATEGRAF_TEST_KAFKA_MAIN` 与 `CATEGRAF_TEST_KAFKA_ARCHIVE` 设置为各自的 `host:port`，执行 `go test -mod=readonly -v -count=5 -run '^TestLogsKafkaDeliveryLive$' ./agent`。每组写入一条预热记录、50,000 条 128 字节记录和一条用于验证重启续读的记录。按两端分区末尾位点增量检查数量，分别记录追加至确认用时和扣除文件空闲轮询后的处理速率。测试默认跳过，勿指向生产集群。

### 后续范围

- HTTP 批量复制和 HTTP 与 Kafka 混投未开放。后续评估需处理批内逐条回执、`msg_key` 与协议编码差异。
- 死信维持 `metadata_only`。带原文的失败回放需单独评估授权和隐私风险。
- GeoIP、远程富化、受限表达式、跨事件聚合与去重由 [#1575](https://github.com/flashcatcloud/categraf/issues/1575) 独立跟踪。
