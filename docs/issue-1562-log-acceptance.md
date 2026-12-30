# 日志采集增强验收记录与上线清单

截至 2026-12-30，[Issue #1562](https://github.com/flashcatcloud/categraf/issues/1562) 已关闭。[总体方案](issue-1562-log-processors-plan.md)中的 P0、P1、异步 Kafka 多目的地交付和磁盘缓冲已合入 `main`。[#1577](https://github.com/flashcatcloud/categraf/pull/1577) 的 6 项 CI 全部通过，合入提交为 `726aacf9`。[高级计算 #1575](https://github.com/flashcatcloud/categraf/issues/1575) 仍在需求评估阶段。

**默认模式在所有选定目标确认后才推进文件位点。** 下游中断时，未确认日志的恢复依赖源文件留存和轮转策略。启用 `logs.spool` 后，批次在本地持久化成功即可推进位点，尚未送达的日志依赖本地卷。两种模式都可能重复投递。以下结果来自开发和测试环境，生产灰度需在目标节点单独验证。

## 双集群故障验收

两次测试均使用 Linux amd64、两个独立的 Kafka 3.9.1 单节点 KRaft 集群、回环网络、单分区单副本。每个 Broker 限 2 CPU、1.5 GiB。客户端设置 `GOMAXPROCS=4`、`batch_max_concurrence=4`、`chan_size=256`。每行合成 JSON 为 128 字节。

| 场景 | 观察到的位点与投递行为 |
| --- | --- |
| [默认远端确认，#1572](https://github.com/flashcatcloud/categraf/pull/1572#issuecomment-8207390494) | 预热后暂停归档端 4 秒。第 2 秒和第 4 秒的 `registry.json` 位点均停在 128 字节。恢复后整批在追加后 4.459 秒完成确认，重启续读后两端各新增 50,002 条。 |
| [启用磁盘缓冲，#1577](https://github.com/flashcatcloud/categraf/pull/1577#issuecomment-8209466110) | 主端暂停时启动纯落盘 Agent，首条位点已持久化到 128 字节。主端恢复后两端各收到 1 条。完成 3 轮正常写入后，暂停归档端并追加 10,000 条，约 0.837 秒后位点到达文件末尾，队列仍有 40 批、3,313,880 字节。 |
| 强杀恢复 | 主端已确认首批 256 条，队首仅剩归档端待确认。向 Agent 发送 `SIGKILL`，恢复归档端后重启 Agent，约 289 ms 排空积压。再追加一条，两端均收到。 |

落盘测试使用 #1577 变基前的 `30f92cba`，配额 64 MiB，每批最多 256 条、4 MiB，最长等待 100 ms。全程包含 1 条预热、3 轮各 50,000 条、故障期间 10,000 条和重启后 1 条。按每个分区的起止位点读取消息，逐条核对唯一序号。

| 目标 | 输入唯一序号数 | 实收 | 缺失 | 重复 |
| --- | ---: | ---: | ---: | ---: |
| 主端 | 160,002 | 160,002 | 0 | 0 |
| 归档端 | 160,002 | 160,003 | 0 | 1 |

归档端的序号 `150001` 出现两次。远端接收成功到本地确认持久化之间存在重复窗口。仅比较消息总数无法排除缺失与重复相互抵消，灰度时也应核对业务标识。测试未模拟整机断电或卷丢失。

## 性能基准

### 文件采集与 Kafka 交付

[默认模式实测](https://github.com/flashcatcloud/categraf/pull/1572#issuecomment-8207390494)每轮追加 50,000 条，取 5 轮中位数。活跃速率从首次观察到位点前移后开始计量，按剩余输入行数计算。追加至确认的耗时包含文件轮询，以 Auditor 内存位点为终点。

| 投递路径 | 活跃输入速率（条/秒） | 追加至确认 |
| --- | ---: | ---: |
| 普通 Kafka | 297,969 | 1.165 s |
| 投递表选择主端 | 193,067 | 1.256 s |
| 投递表选择主端和归档端 | 166,748 | 1.297 s |

[磁盘缓冲双目标实测](https://github.com/flashcatcloud/categraf/pull/1577#issuecomment-8209466110)每轮追加 50,000 条，3 轮分别耗时 2.028、1.172、0.716 秒。这里从开始写源文件计到 `registry.json` 刷盘且队列排空，终点与上表不同，不宜据此计算开启落盘后的吞吐降幅。

### 处理链与发送层

以下为 Apple M5、darwin/arm64、Go 1.27.5 上的 3 轮中位数，计时不包含文件读取和真实 Kafka 网络。基础处理链在 `726aacf9` 上复测，其他行沿用相应 PR 的记录。只在同一组的相同输入下比较实现。

| 来源 | 场景 | 耗时 |
| --- | --- | ---: |
| [基础处理链](../logs/processor/pipeline/pipeline_test.go) | 敏感 JSON 网关样本，含字段转换、过滤判断与标准映射 | 1,803 ns/条 |
| [基础处理链](../logs/processor/pipeline/pipeline_test.go) | `503 bad` 正则样本，含类型转换、过滤判断与标准映射 | 678.1 ns/条 |
| [P1-M1 #1568](https://github.com/flashcatcloud/categraf/pull/1568#issuecomment-8181368413) | 同一条 75 字节 Nginx 日志，依次为 `dissect`、`regex`、Go RE2 `grok` | 667 / 1,241 / 1,319 ns/条 |
| [P1-M2 #1569](https://github.com/flashcatcloud/categraf/pull/1569) | `logfmt` 与 `translate`，依次为内联、片段复用 | 626.6 / 621.6 ns/条 |
| [P1-M3 #1570](https://github.com/flashcatcloud/categraf/pull/1570) | 同一条 20 字节输入，依次为 `logfmt`、增加一条命中路由 | 472.3 / 524.4 ns/条 |
| [P2-M1 #1571](https://github.com/flashcatcloud/categraf/pull/1571) | 即时模拟回执，投递表依次选择 1、2、8 个目标 | 550.4 / 728 / 1,560 ns/条 |
| [有序交接 #1576](https://github.com/flashcatcloud/categraf/pull/1576) | 每批 256 条，每条 512 字节，发布回调立即成功，不含写盘 | 140.8 µs/批 |

### 持久化与恢复

[本地队列往返 #1573](https://github.com/flashcatcloud/categraf/pull/1573#issuecomment-8207952513) 在 Linux amd64、i7-14700K、ext4 上使用 `GOMAXPROCS=2`。每条 512 字节，计入文件与目录同步、两次读取校验、按目标确认和回收。目标回调立即成功，吞吐量按单份输入计算。

| 每批记录数 | 每批中位耗时 | 输入吞吐量 |
| ---: | ---: | ---: |
| 1 | 0.579 ms | 0.88 MB/s |
| 128 | 0.815 ms | 80.41 MB/s |
| 1,024 | 2.040 ms | 257.03 MB/s |

[恢复扫描](https://github.com/flashcatcloud/categraf/pull/1573#issuecomment-8208725505)只测队列打开、用量检查和关闭。同样积压 64 MiB，128 个文件耗时 10.34 ms，16,384 个文件耗时 96.98 ms。两者均为热缓存结果。容量评估要同时考虑总字节数、文件数、冷启动和磁盘竞争。

## 升级、灰度与回滚

| 阶段 | 执行与检查 |
| --- | --- |
| 升级前 | 核对目标版本已包含所需能力。旧版可能静默忽略新配置。启用敏感 Pod 注解前，确认所有可调度节点已升级，或将 Pod 限定在已升级节点。 |
| 离线预检 | 参照[配置示例](../logs/README.md)，用 `categraf logs test --configs conf --item 0 --sample sample.log --verbose` 检查正常、过滤、解析失败及 DLQ 样本。按实际配置调整索引，核对脱敏字段和逻辑目标。预览不会连接 Broker 或校验目录权限。 |
| 准备落盘 | 仅对 Linux 或 macOS 上有 `delivery` 的命名 Kafka 文件项启用。固定 `run_path`，为运行账户预建权限为 `0700` 的私有 `log-spool` 子目录。确认卷受保护、容量与 inode 充足。混合输入仍要求普通发送池可用。 |
| 小流量灰度 | 先验证目标计数、重试、重载和重启续读。默认模式观察 `categraf_logs_delivery_inflight` 与 `categraf_logs_delivery_head_wait_seconds`。落盘时观察 `categraf_logs_spool_bytes`、`categraf_logs_spool_batches` 和 `categraf_logs_spool_oldest_seconds`，确认恢复后积压下降。 |
| 暂停灰度 | 出现未授权投递、敏感字段泄露、无法解释的缺失或持续积压时停止扩大范围。检查 Agent 状态、目录与授权。启动检查失败时全部静态文件项可能暂停，指标为零也要检查磁盘。紧急撤权时先在 Broker 侧收回权限。 |
| 回滚或迁移 | 先停写源文件，保持 Agent 运行到源位点追平、队列排空。停机后复查目录，保留文件位点。确认没有未交付批次后再移除落盘配置、迁移或降级。无法排空时按[撤权和离线隔离流程](issue-1562-log-spool-plan.md)处理。撤回敏感链前确认已停采或等价整行脱敏已生效。 |

## 复测入口

在仓库根目录运行以下离线测试。真实 Broker 故障演练只在隔离环境执行。双集群准备与复测命令见 [P2 方案](issue-1562-log-processors-p2-plan.md)，目标卷测试见[磁盘缓冲方案](issue-1562-log-spool-plan.md)。

```sh
go test -mod=readonly -race -count=1 ./logs/... ./config/... ./pkg/cfg
go test -mod=readonly -race -count=1 -run '^TestLogs' ./agent
go test -mod=readonly -run '^$' -bench '^BenchmarkPipeline$' -benchmem -benchtime=1s -count=3 ./logs/processor/pipeline
```
