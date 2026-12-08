# Issue 1531 日志采集文件 FD 释放修复方案

- 日期：2026-12-08
- 状态：代码及回归测试已实现并完成本地复审，Linux/Windows 实机场景验证待完成
- 方案评审：2026-12-08 已结合代码逐项评估 Neon 的 12 条意见，结论见文末；该阶段仅修订文档
- 方案二次评审：已采纳 1 处示意代码修正和 3 项实施提示，并补充并发检查及统计边界
- 关联问题：[Issue 1531：categraf 日志采集 fd 未释放](https://github.com/flashcatcloud/categraf/issues/1531)
- 报告环境：Categraf v0.5.21，CentOS 7，OSW 日志按小时归档

## 实施状态

已实现可配置的停止宽限时间、读入和转发取消、不可逆丢弃、Scanner 停止实例跟踪、轮转失败重试及清理指标，并添加生命周期、配置校验和并发回归测试。实现复审发现的 decoder 未换行残留误判与 32 位测试常量溢出均已修复：轮转时残留数据会报告证据不足，32 位平台跳过无法由 int 配置字段表示的 duration 溢出用例。

本地复审已通过文件采集与配置包的 race 测试、独立的未换行尾部复现用例、Linux 386 配置测试包交叉编译及 Windows amd64 文件采集测试包交叉编译。相关 Linux amd64 包构建和 no_logs 配置/Agent 构建已通过；全仓库 no_logs 在 macOS 上遇到 node_exporter BSD 文件及 go-dcgm 的既有构建问题，已在修改前基线复现。交叉编译不代表目标平台实机运行验证。

[PR #1532](https://github.com/flashcatcloud/categraf/pull/1532) 后续评审已修复延迟启动丢失读取模式、归档测试提前通过、失败启动实例可被重新启动以及 Windows 截断测试的时序和 decoder 初始化问题。Windows 测试读取 decodedOffset 时遵循与生产代码相同的互斥锁约定。文件采集与配置包的 race 测试、Linux 386/Windows amd64 文件采集测试包交叉编译及 golangci-lint 2.12.2 对生产文件采集代码的增量检查已通过。Windows 截断测试通过临时 overlay 在 macOS 上执行了 Windows 读取逻辑及 decoder 流程；文件打开与轮转检测仍使用宿主平台实现，不能替代 Windows 原生验证。

后续章节保留设计阶段的方案和评审记录，不代表当前实现状态；当前进度以本节为准。整体 LogsAgent 关闭期限和跨 pipeline 路径 offset 的边界仍然保留，不扩大为端到端不丢失保证。

## 问题和根因

用户使用 `/usr/local/oswbb/archive/oswtop/*.dat` 采集日志。OSW 按小时生成不同名字的 `.dat` 文件，归档时压缩并删除旧文件。问题触发顺序如下：

1. 下游不能持续消费日志，重试或等待使发送链路堵塞，背压传递至文件采集端。
2. OSW 按自己的归档计划压缩、删除旧 `.dat`，该文件不再匹配扫描结果。
3. Scanner 请求停止旧 tailer，但读协程卡在向 decoder 发送数据的位置，不能响应外层停止信号。
4. 读协程无法退出，关闭文件的清理逻辑无法执行。Linux 上表现为 `lsof` 中的 `(deleted)` 文件仍占用磁盘空间。
5. 如果下游恢复，阻塞解除，停止流程可以继续，FD 和磁盘空间才得到释放。下游恢复不是触发问题的必要条件。

Kafka 写入失败并持续重试、HTTP 接收端持续不可用，以及消费速度长期低于日志产生速度，都可能形成这类背压。写入失败本身不等于堵塞：发送端若丢弃失败批次并继续消费，不一定触发此问题。

涉及的源码：

| 位置 | 当前行为 | 缺口 |
| --- | --- | --- |
| [scanner.go](../logs/input/file/scanner.go) 的 `scan`、`stopTailer` | 未选中的文件调用普通 `Stop()`，随后从活跃 map 删除 | 停止尚未完成，就失去对其清理进度的跟踪 |
| [tailer.go](../logs/input/file/tailer.go) 的 `Stop` | 发送停止信号，等待 `done` | 没有超时取消转发 |
| [tailer_nix.go](../logs/input/file/tailer_nix.go) 的 `read` | 直接向 `decoder.InputChan` 发送数据 | 阻塞时无法响应停止通知 |
| [tailer_windows.go](../logs/input/file/tailer_windows.go) 的 `readFromFile` | 循环读取并直接向 decoder 发送 | 同样需要取消检查，循环内部也要能停止 |
| `StopAfterFileRotation`、`startStopTimer` | 同名路径文件轮转时，60 秒后取消转发并请求停止 | 没有覆盖旧路径消失后的普通停止 |

分析阶段已在 macOS 上对共用的 Unix 实现做最小复现：下游不消费时，删除文件后调用 `Stop()` 仍阻塞，文件 FD 的 `nlink=0`；恢复消费后，停止完成、FD 关闭。该结果不是 CentOS 7 实机验证，也不是修复后的测试结果。分析时上述关键 tailer/scanner 实现与本地 `v0.5.21` 标签一致。

## 目标和数据取舍

目标是让已请求停止的 tailer 在下游持续堵塞时仍能完成资源清理，避免已删除文件长期占用磁盘，并保证未触发超时的正常路径保持原有行为。

文件已删除、下游长期不可用、没有额外持久化副本时，无法同时保证“不丢日志”和“限时释放磁盘”。本方案选择：先给正常排空留出宽限时间，超时后优先释放资源，明确记录可能的数据丢失。

边界如下：

- 仅对已请求停止或已进入轮转退出流程的 tailer 启动超时，不因网络故障直接关闭仍在正常采集的文件。
- 排空是将数据交给共享 pipeline，不代表 Kafka 或其他下游已经持久化成功。
- 已进入共享 pipeline 的消息继续遵循现有发送和 offset 处理流程，本方案不主动清空共享队列，也不修改发送重试策略。
- 不新增磁盘缓冲、归档回采或端到端不丢失保证。这些能力需独立设计。
- 时间保证针对本问题中的 channel 背压。取消 channel 不能中断任意文件系统中卡住的内核 I/O；本方案不宣称解决异常 NFS、设备故障等所有阻塞类型。

## 停止策略和配置

统一停止生命周期，保留普通停止与轮转停止的读取差异：

| 场景 | 宽限时间内 | 超时后 |
| --- | --- | --- |
| 旧文件消失、配置移除、扫描不再选择文件 | 请求停止后续读取，允许当前已读块交给 decoder，尝试转发已接收内容 | 取消阻塞读入和转发，丢弃 tailer 内剩余内容，关闭 FD |
| 同名文件轮转 | 保留当前继续读取旧文件一段时间的行为 | 停止读取，取消阻塞转发，关闭旧 FD |
| 直接调用 Scanner.Stop | 请求停止读取，尝试排空已接收内容 | 对每个 tailer 执行同样的强制清理，并等待完成 |
| LogsAgent/进程关闭 | Scanner 发起上述停止；同时受 LogsAgent 外层 30+5 秒等待期限约束 | 本次不承诺外层 Stop 返回前所有 tailer 已清理、auditor 已最终落盘，详见下节 |

普通停止不新增“读完整个旧文件”的保证。轮转也不能简单以一次 EOF 判定旧文件永远不会再有写入，继续保留现有宽限窗口语义。

拟新增配置：

```toml
[logs]
# 文件采集停止宽限时间，单位：秒；未设置或为 0 时使用 60 秒。
file_close_timeout = 60
```

该字段目前不存在，需实现后才生效。普通停止与轮转共用该默认值，替换现有硬编码的 60 秒。测试通过构造参数注入短时长，不需要等待真实 60 秒。

配置接入决策：

- 在 `config.InitConfig` 的 `cfg.LoadConfigByDir` 成功后调用 `Config.Logs.Validate()`。标准构建中仅当 `logs.enable=true` 时校验：负数及转换为 `time.Duration` 会溢出的值返回错误，缺省/0 使用 60 秒，正数使用配置值；不提供隐式无限等待值。
- `logs.enable=false` 时跳过该字段语义校验，避免未启用模块的无效参数阻断其他采集。TOML 解析类型错误仍由加载器处理。
- `config/logs_none.go` 提供相同签名的无操作 `Validate()`，使 `no_logs` 构建不引用被裁掉的字段和日志实现。
- `InitConfig` 错误通过现有 `main.go` 的 `log.Fatalln` 路径阻止启动；不放在只记录错误、返回 nil 的 `NewLogsAgent` 分支中静默禁用日志模块。
- `agent/logs_agent.go` 构造 Scanner 时传入已解析时长，Scanner 再传给 Tailer，避免每个 tailer 临时读取或修改全局配置。默认值 getter 不修改全局配置。

计时从首次停止请求开始，不从首次下游写入失败开始。重复请求不重置截止时间；从轮转停止升级为普通关闭时，可以提前停止继续读取，但不得延长原截止时间。Scanner 的扫描周期影响发现文件消失的时间，因此释放延迟还包括发现延迟和清理耗时，不能承诺从文件删除起精确 60 秒释放。

### 与 LogsAgent 外层关闭期限的边界

`agent/logs_agent.go` 的 `LogsAgent.Stop()` 当前在后台串行停止 `inputs -> pipelineProvider -> auditor -> destinationsCtx`；外层等待 30 秒后取消 destinations context，再等 5 秒便返回。这里是方法返回，不是直接执行 `os.Exit`，后台 stopper 也没有因此被取消；最终进程是否退出由调用方决定。

默认 60 秒的 tailer 宽限确实可能晚于外层 35 秒返回。Kafka/TCP 使用的 `StreamStrategy` 遇到 `context.Canceled` 直接结束消费；`Pipeline.Stop()` 却先等待 processor，再停止 sender。存在 processor 堵在无人消费的 sender channel、最终执行不到 `auditor.Stop()` 的路径。因此不能假设取消 destinations 就一定疏通整条流水线。Auditor 本身每秒周期落盘，缺少最后一次 Stop 刷盘不等于此前从未落盘。

本次范围选择：保持 LogsAgent 原有 30+5 秒策略，修复运行中归档删除及 Scanner 自身的停止清理，不把完整进程优雅退出纳入本次完成承诺。验收分别记录 Scanner 清理完成与 LogsAgent 方法返回，不混为同一事件。LogsAgent 返回后若进程仍在运行，tailer 的清理仍可继续；若进程退出，操作系统释放 FD，但尚未发送数据和最后一段 offset 的持久化没有保证。

后续若要求退出前完成全部清理，应另行统一 inputs、processor、sender、auditor 的截止时间与取消协议，并为 tailer 分配更短的关闭预算。仅把文件超时从 60 秒减到 20 秒，或只延长外层超时，都不能解决上述 stream sender 停止消费的问题。

## Tailer 生命周期实现

### 取消机制

保留“停止后续读取”和“超时强制取消”两个含义：前者允许当前已读块及 decoder 内容正常排空，后者必须解除 channel 发送阻塞。

推荐复用现有 context 取消模式，将其扩展为读入端和转发端共同监听的强制取消信号；也可以使用专用 `forceStopCh`，由 `sync.Once` 保护关闭。无需同时维护两套等价的强制取消机制。

读取端发送改为可取消操作，以下是 Unix 单块读取的逻辑示意，不是完整补丁：

```go
select {
case t.decoder.InputChan <- input:
    t.incrementReadOffset(n)
    return n, nil
case <-t.forceStopContext.Done():
    // 本块 n 字节未交给 decoder，单独计入未交接字节统计。
    return 0, errTailerStopped
}
```

每次读取新块之前也检查停止状态，避免取消已经发生却反复选中可写分支、继续读取。正常停止在当前块交接后停止后续读取；强制取消可以放弃当前未交接块。仅在成功交给 decoder 后推进对应 read offset，明确区分实际读取字节和已交接字节的统计含义。正常取消不应被记录为文件读取故障。

上面的取消返回值为 0，是因为当前 Unix 单次 `read()` 只交接一个块。Windows 单次调用可能已经交接多个块，取消时应返回本次累计已交接字节，不能机械改成 0；当前被取消块的 n 字节单独统计。

Unix 和 Windows 路径同步适配。Windows 的内部读取循环必须检查停止，临时打开的文件仍通过原有清理路径关闭。等待新数据时的固定 sleep 改为可响应停止的等待，轮转模式下仍允许在宽限窗口继续轮询。

Windows 具体约束：每次 `f.Read` 前检查 `stopRead` 和 `forceStop`，普通停止不能继续读取整个大文件。`read` 返回的计数字段统一表示成功交给 decoder 的字节数，`readForever` 先记录本次已交接字节，再处理错误或停止；即使前 k 块成功、第 k+1 块被取消，前 k 块仍计入 `bytesRead`，被取消块不推进 `readOffset`。被放弃的实际读取块单独统计，不能混入已交接计数。`errTailerStopped` 在平台包装层显式识别，不调用 `Source.Status.Error`。对 `n>0` 同时返回错误的读取，先处理有效字节，再处理错误。

另有现存竞态：Windows `SetDecodedOffset` 使用 atomic 写，而 `forwardMessages` 普通读写同一字段。本次触及该路径时应统一同步方式；优先用同一锁串行化重置和“计算新 offset 并更新”的整个操作，锁内不做 channel 发送。仅把普通读写机械换成 Load/Store 仍可能丢失并发重置。此处保证状态访问和重置顺序，不宣称解决旧文件消息跨轮转迟到的端到端身份问题。

### 资源清理顺序

```text
首次停止请求：设置模式、启动唯一的截止计时
    ├─ 正常排空完成：取消定时器，结束
    └─ 超时：触发强制取消
              ├─ 读取端解除阻塞，停止继续读取
              │    └─ 读协程关闭文件 FD，再关闭 decoder 输入
              └─ 转发端停止发送，持续消费并丢弃 decoder 剩余输出
                   └─ decoder 输出关闭，转发端退出
最终：确认读入、decoder/转发清理完成，发布停止完成通知
```

文件和 decoder 输入仍由读协程的清理路径负责关闭，不在 Scanner 或定时器协程中与发送操作并发关闭。强制取消后，转发端不能直接退出而留下堵塞的 decoder；必须继续消费其输出，直至 decoder 自行关闭输出 channel。

使用独立的 `readDone` 与 `forwardDone` 汇合后发布最终 `done`。`readDone` 在读函数完成关闭 FD、关闭 decoder 输入、日志及其他清理后发出；`forwardDone` 在输出消费结束和丢弃统计结束后发出。将 `Closed` 日志提前到 `decoder.Stop()` 前，只能缩小竞争窗口，不能代替汇合。完成信号语义是相关业务和资源清理已结束、后续不再访问这些资源；不以运行时是否已销毁 goroutine 的调度瞬间为契约。

当前 decoder 的 `Stop()` 只关闭输入，不是等待退出。复用其关闭链路时逐层核对输出关闭后不再访问资源；如需新增关闭后的清理，应增加相应完成信号，不再仅凭输出 channel 关闭推断清理完成。正常完成应停止定时器并释放 context 资源。启动失败的对象不得等待一个永远不会产生的完成信号。

`readForever` 也可能因 I/O 错误提前退出，此时 FD 和 decoder 输入已关闭，而转发/decoder 仍可能堵塞。后续 `Stop()` 仍需启动或升级完整停止流程及超时取消，不能因为 `readDone` 已完成就直接返回。对于未被 Scanner 移除且仍堵塞的错误退出对象，由读退出通知推动进入停止流程，不能只依赖当前由转发端结束才设置的 `shouldStop`。

`rotate_nix.go` 的 `DidRotate` 在路径仍可打开、旧句柄 `Stat()` 失败时会返回 true。读端必须在关闭 FD 前发布“读端退出中”状态；`scan()` 在调用 `DidRotate` 前检查该状态，将对象直接转入停止流程。不能仅依赖可能尚未处理的异步通知或最后才关闭的 `readDone`。还需处理“检查后读端恰好退出”的竞争：发起轮转前再次验证状态，并让最终状态判定/转换与读端发布退出状态遵循同一生命周期同步规则，避免将已关闭句柄误判为新的文件轮转。

### 并发和幂等

- 首次停止请求只建立一个停止流程和定时器；重复 `Stop()` 等待同一个完成信号。
- 强制取消、完成通知、关闭资源分别保证只执行一次。
- 轮转标志一旦设置，不因后续普通 `Stop()` 被清零，以免旧文件重新携带新文件路径的 offset 标识。
- 停止模式只允许升级，不允许从强制清理返回正常发送，也不允许延长已建立的截止时间。
- 停止状态、模式、计时和轮转标志的并发更新需要明确同步，不依赖多个独立原子操作偶然保持一致。
- `source.RemoveInput(path)` 仅在首次进入停止流程时执行一次，并且在允许同路径新 tailer `AddInput` 前完成；重复 Stop、模式升级及 `onStop()` 不再次移除。当前 `source.inputs` 是路径集合，没有引用计数。

## 主动关闭 channel 的使用规则

主动关闭专用停止通知 channel 可作为广播取消机制；直接关闭数据 channel 不能安全解除发送阻塞。

| Channel | 关闭责任和时机 |
| --- | --- |
| 专用 `stopCh` / `forceStopCh` | 停止控制逻辑关闭一次；所有监听者被唤醒 |
| `decoder.InputChan` | 读协程已结束发送之后，由其清理逻辑关闭 |
| `decoder.OutputChan` | 由 decoder 自身的处理链关闭，tailer 只消费 |
| 共享 `tailer.outputChan` | 由 pipeline 生命周期管理，单个 tailer 不能关闭 |

向已关闭 channel 发送会 panic，正在等待的发送也不会正常返回。因此不能通过关闭 `decoder.InputChan` 或共享 `outputChan` 来唤醒发送者，也不能用 recover 掩盖这类生命周期错误。

仅将现有 `t.stop <- struct{}{}` 改成 `close(t.stop)` 不足以修复：卡在另一个 channel 上的直接发送并没有监听该停止通知。必须在实际阻塞位置使用可取消的 `select`。

## 丢弃状态和 offset 正确性

转发端进入强制清理后使用不可逆的丢弃状态。取消分支首次被选中，或循环开始检查到取消时，立即锁定该状态；后续只消费、统计并丢弃 decoder 输出，不再尝试向 pipeline 发送。

这是必要约束：Go 的 `select` 在取消信号与输出可写同时成立时可能选中发送分支。若每条消息都重新 select，就可能先丢弃某条，再发送更靠后的消息，导致后续 offset 越过丢弃的数据。允许取消竞争发生时已经完成交接的消息保留，但一旦开始丢弃，不能再发送该 tailer 后续消息。

offset 处理要求：

1. 区分内存中的读取/解码位置和 auditor 持久化位置，不能把前者当作下游成功处理进度。
2. 丢弃的数据不构造成功确认、不发给 auditor、不主动把 registry 推进到文件末尾。
3. 已进入共享 pipeline 的消息继续使用现有确认路径。本修复不扩大现有发送端的投递保证。
4. 轮转旧 tailer 保持现有不跟踪路径 offset 的语义，普通停止不能撤销该状态。
5. 如果原文件仍存在，后续重启沿用原有 tailing mode 和 registry 恢复策略，可能重读未确认数据；如果文件已删除，本方案不自动从压缩归档恢复。

需要保留的既有边界：等待旧 tailer 的 `done` 只代表它不再向 pipeline 产生消息，不代表旧消息已经经过 sender 和 auditor。`NextPipelineChan()` 会为新实例分配其他 pipeline，`auditor.updateRegistry` 又按 `file:<path>` 直接覆盖 offset，因此即使没有同时活跃的 tailer，旧消息仍可能迟到并覆盖新实例 offset。仅设置 `didFileRotate` 也不能撤回已经构造并排队的旧消息。

本次的“不可逆丢弃”和“同 key 等待”分别防止丢弃后继续提交更大位置、停止中实例与新实例同时生产消息，不承担跨 pipeline 的代际隔离保证。普通停止后路径删除重建仍沿用现有按路径恢复位置的局限，不宣称完全消除同路径新旧文件 offset 污染。若要提供该保证，需独立扩展文件身份/代际、消息确认及 registry 语义，或引入能被 auditor 确认的有序屏障；普通 `Flush()`、等待 tailer done 或禁止旧实例后续提交都不足以替代。测试需刻意延迟已进入 pipeline 的旧消息，显式记录这一边界。

## Scanner 跟踪和退出

将活跃 tailer 与正在停止的 tailer 分开管理，替代“启动异步 Stop 后立即失去跟踪”的方式。

- 发起停止时从活跃集合移出，并按 tailer 实例登记到停止中集合；轮转替换的旧实例也要登记。
- 通过 Scanner 自己的事件循环处理完成通知，避免后台协程并发修改 map。
- 完成事件携带实例标识，不能仅凭路径删除对象，防止旧实例结束时误删同路径的新实例。
- 同一实例不得重复进入停止集合。`scan()` 与 `launchTailers()` 的新建入口统一检查：同一 `scanKey` 存在非轮转停止中实例时，本次跳过创建，等待其完成后重试；不依赖路径是否已经指向新 inode 来绕过该限制。明确的轮转替换允许新旧并存，旧实例后续不再提交路径 offset。跨 pipeline 迟到确认的剩余局限见上一节。
- 轮转时先将旧实例从活跃集合移入停止集合、同步发起轮转停止，再创建新实例。新实例启动失败不能把旧对象恢复到活跃集合，也不能在同一次 scan 尾部再次对它发起普通停止。为该 key 保留待重试的轮转状态，成功启动前保持 `StartFromBeginning()` 语义，避免下一轮误走 `Position(registry, Beginning)` 并复用旧 offset；源移除时清理该重试状态。
- 待重试记录必须包含 `scanKey` 和对应的 source 实例身份，并保留旧 tailer 的 detectedPattern（若有），不能只存一个按路径索引的布尔值。`removeSource` 按 source 身份精确清理重试记录；重试前再次确认该 source 仍活跃。同路径重新添加的新 source 不继承已移除 source 的重试状态；重试成功后删除对应记录，启动仍使用 `StartFromBeginning()` 和保存的模式。

### 与 SafeGoWithRestart 的生命周期协同

选择“先停止并等待扫描循环，再独占清理”的结构，替代把全部清理仅放进 `run()` 的停止分支：

1. `Start()` 启动 `SafeGoWithRestart`，使用其 `onDone` 回调发布 `runDone`。该回调覆盖正常返回，以及 panic 后处于 5 秒 backoff 时收到停止信号、中止重启的路径。
2. `Stop()` 只关闭一次 scanner stop 信号，等待 `runDone`，之后独占读取/修改活跃、停止中和重试集合，合并去重并行停止全部实例，等待各自最终 done，再发布 scanner stopDone。
3. 运行阶段后台完成事件通过 `select { case events <- t: case <-s.stop: }` 投递。停止后可以放弃投递，cleanup 直接依据实例 done 收尾，不能依赖已停止的事件循环消费通知。
4. 用受锁保护的生命周期状态协调 Start/Stop：未 Start 就 Stop 时直接完成空清理，不等待不存在的 runDone；并发或重复 Stop 等待同一 stopDone，不能重复 cleanup。停止开始后不得意外启动新的扫描协程；同一生命周期中重复 Start 不重复启动。
5. 活跃/停止中集合只由运行循环修改；确认 runDone 后，所有权移交给 cleanup。转移旧实例、发出停止通知和启动新实例的步骤必须可幂等重试，避免 panic 重启后遗漏已经持有资源的实例。

这不改变 `SafeGoWithRestart` 无法中断当前正在执行的同步文件系统调用的事实；相关系统 I/O 阻塞不在本方案的 channel 背压保证内。

停止中实例仍可能持有 FD，不能把活跃 map 长度当作实际打开文件数。至少提供停止中实例的可观测计数并验证其能回落；是否将其计入 `open_files_limit` 的调度规则应保留现有轮转兼容性，不在本修复中未经验证改变。

对于单 Scanner、每个 Unix tailer 一个长期文件句柄、稳定切换速率 R、清理时长近似 T 的场景，可用 `活跃文件 FD + R × T` 估算规模。它不是硬上限：突发归档、扫描延迟、清理耗时、多个 Scanner 以及 Windows 临时句柄都会影响峰值。更直接的描述是“活跃实例持有的 FD + 当前停止中实例仍持有的 FD + 临时句柄”，不能把 `open_files_limit + R × file_close_timeout` 当成进程总 FD 上限。

## 日志和可观测性

区分轮转宽限窗口自然到期与普通停止排空超时。正常轮转即使完全健康也通常会到达 60 秒；“定时器触发”或“调用了 cancel”不能直接视为故障。

- 普通停止截止时尚未完成，记录一次停止超时及原因；只有有丢弃/未读证据时才写确定的数据丢失数量，其余只报告可能存在未发送数据。
- 轮转截止时停止读取并完成清理；最终确认已读至截止时观测的 EOF、没有放弃输入块、没有丢弃应发送消息且没有未完成数据交接时，作为正常轮转关闭，不记录强制停止告警/计数。
- 轮转截止中断了携带数据的交接、丢弃了 decoder 消息，或观察到未读字节时，记录一次强制清理告警和计数。仅“正处在某个 select 中”不能证明发生了异常背压。统计在读入与转发清理汇合后分类；无法确认 EOF/未读量时报告证据不足，不伪造精确丢失量。
- 当前 `n != 0 && didFileRotate == 1` 告警只能作为线索，不能当作剩余未读字节的精确判断。即使下游健康，截止瞬间确实有消息被丢弃也应如实报告。

告警包含路径、停止原因和宽限时间。正常轮转窗口自然到期的测试必须明确没有待交接或待发送数据，不能只用“下游连接正常”代替该前提。

轮转结束时，由读协程在 `onStop()` 关闭旧 `osFile` 之前获取 `osFile.Stat()` 和最终 `readOffset` 快照，比较 `st.Size() > readOffset`，作为旧文件仍有未交接字节的证据。必须检查旧句柄而不是重新打开当前路径；该路径可能已指向新文件。此时 `readOffset` 表示已交给 decoder 的位置，因此差值可能包含“已从文件读出、但取消后未交接”的当前块，不能将两者直接相加统计丢失字节。

该比较只反映关闭前的文件大小快照，不证明此后外部写入方不会追加，也不覆盖 decoder 内待发数据。`Stat()` 失败按证据不足处理；`st.Size() < readOffset` 可能是截断等变化，不能据此直接判断为干净 EOF。需结合轮转类型、已取消输入块及 decoder 丢弃结果分类，不退回仅凭最后一次 `n == 0` 判断。

未读取的数据、尚未交给 decoder 的块、decoder 中被丢弃的数据属于不同阶段，统计不能重复计数。无法准确统计的未读日志应标为可能丢失，不估算成精确行数。

丢弃消息数仅统计 `len(output.Content) > 0`、正常路径本来会发送的消息；其字节数采用这些消息的 `output.RawDataLen`，表示原始输入字节而非编码后 payload 大小。正常路径本就过滤的空内容不计为新增丢失。已从文件读出但未交给 decoder 的块单独统计原始字节，不计消息条数，不与 decoder 输出重复计数。进入丢弃态后先判断并统计，再跳过 `Origin`/`Message` 构造。decoder 内部无法准确归属的残留内容只报告未知，不强行并入精确计数。

指标沿用 `categraf_logs_file_*` 前缀及现有 Prometheus 默认注册表，供 `inputs/self_metrics` 的 `DefaultGatherer` 采集。使用包级共享 collector 或在 `AlreadyRegisteredError` 时复用类型匹配的 `ExistingCollector`，不能忽略错误后继续更新未注册的新实例。停止中实例 Gauge 以成功进入集合/实际移出集合为边界成对 Inc/Dec，完成事件和退出 cleanup 只能有一个执行减计数，避免多 Scanner 的 Set 相互覆盖及重复扣减。路径放日志，不作为指标 label。强制停止计数按上述结果分类，不将正常轮转全部算作故障。

## 修改范围

| 文件或模块 | 计划变更 |
| --- | --- |
| `logs/input/file/tailer.go` | 统一停止生命周期、截止计时、取消、幂等和不可逆丢弃状态 |
| `logs/input/file/tailer_nix.go` | 数据发送可取消，正确处理取消后的 offset 和清理 |
| `logs/input/file/tailer_windows.go` | 内部读取循环和数据发送可停止，释放临时及保留句柄 |
| `logs/input/file/scanner.go` | 跟踪停止中的实例，协调完成事件及 Scanner 退出 |
| `config/logs.go`、`config/config.go`、`config/logs_none.go`、`conf/logs.toml` | 新增配置、默认值、启用时校验与 no_logs 无操作校验入口 |
| `agent/logs_agent.go` | 向 Scanner 透传解析后的时长；本次不修改外层 30+5 秒关闭策略 |
| `logs/input/file` 的指标定义 | 统一注册、丢弃口径、正常轮转与强制停止分类及停止中 Gauge |
| `logs/input/file`、配置及相关集成测试 | 阻塞、轮转失败重试、取消、并发生命周期、校验和 no_logs 构建兼容 |

优先复用 decoder 的现有正常关闭链路，不通过外部强关其输出 channel 来缩短退出。本方案的 tailer 停止保证不等于整个发送 pipeline 或进程关闭都已具备同样的截止时间。

## 验收计划

### 自动化测试

通过不消费或受控消费的输出 channel 模拟下游背压，使用可注入短超时和同步屏障控制时序，避免依赖长时间 sleep。核心测试不要求启动 Kafka。

| 场景 | 验收结果 |
| --- | --- |
| 正常下游，普通停止 | 已接收内容正常排空，无超时丢弃，FD 关闭 |
| 下游堵塞，文件删除，超时前恢复 | 当前已读块和 decoder 内容排空，正常完成停止 |
| 下游始终堵塞，文件删除 | 截止时间到达后清理完成，FD 关闭，读入、decoder 和转发协程退出 |
| 强制取消时下游同时恢复 | 已开始丢弃后不再发送后续消息，丢弃内容不推进 registry |
| 单行、多行及末尾未换行内容 | decoder flush 不因输出无人消费而留下阻塞协程 |
| 同名文件替换、截断轮转 | 保留旧文件宽限读取语义，新 tailer 正常启动；旧实例标记轮转后生成的消息不再携带路径 offset |
| 重复 Stop、轮转后 Stop、Scanner 同时关闭 | 没有重复关闭、重复计时、panic、死锁和数据竞争 |
| 多文件共用 pipeline | 停止其中一个不会关闭共享 channel，不影响其他发送者 |
| 连续多次归档及同路径重建 | 停止中实例和 FD 在清理后回落，不累积；旧完成事件不误删新实例 |
| 文件打开失败、配置缺省和非法值 | 无悬挂等待；缺省/0 为 60 秒，启用时负数及 duration 溢出值报错；禁用日志时跳过该字段语义校验 |
| 下游健康且无待交接数据，轮转窗口自然到期 | 不触发强制停止告警或计数；有真实未发送数据时按实际结果报告 |
| 读协程因 I/O 错误先退出、下游仍堵塞 | 进入停止流程并超时释放 forward/decoder，不能把 readDone 当作最终 done |
| Scanner 未 Start 即 Stop、重复 Stop、Start/Stop 并发 | 不等待不存在的协程，无重复启动、重复清理或死锁 |
| Scanner panic 后处于 restart backoff 时 Stop | onDone 发布 runDone，随后 cleanup 仍覆盖活跃和停止中对象 |
| 轮转旧实例已停止、新实例首次打开失败 | 旧实例保持轮转宽限；后续重试仍从头启动，不使用旧路径 registry offset |
| 同 scanKey 普通停止中重新出现文件 | scan 和 launch 两个入口都暂缓新建；RemoveInput 只执行一次，旧完成事件不删除新输入状态 |
| 旧消息已经排队，tailer done 后新实例启动 | 延迟旧 pipeline，验证并记录当前路径 registry 的迟到确认局限；不将其标记为本次已解决 |
| Windows 前 k 块成功、第 k+1 块交接时取消 | 已交接字节准确入账，被取消块不推进 readOffset；正常停止不设置文件错误状态 |
| Unix 单块交接取消 | read 返回 0 和停止错误，已交接统计不增加；当前块仅计入未交接字节 |
| 读端退出状态与 DidRotate 并发 | 路径仍可打开但旧 FD 已关闭时不误启动轮转；覆盖扫描前检查后恰好退出的竞争 |
| 轮转重试期间 source 移除并同路径重新添加 | 只清理对应 source 的记录，新 source 不继承旧重试状态；合法重试保留检测模式并从头读取 |
| 关闭前 Stat 存在未交接差值、失败或文件截断 | 按旧句柄快照分类；与未交接块不重复计数，失败和截断不误报干净 EOF |
| Windows 截断重置与转发并发 | decodedOffset 全部访问受同一同步规则约束，race 检查通过，并检查重置不被旧的读改写覆盖 |
| 多 Scanner、完成事件与退出 cleanup 竞争 | Gauge 累计准确，停止对象只减一次，重复注册后仍更新被采集的 collector |
| 空行、非空行、读取但未交接的块 | 消息数和原始字节口径一致，无重复丢弃计数 |
| LogsAgent 外层超时先于 file_close_timeout | 分别记录外层返回、Scanner 完成及 auditor 最后刷盘；不以方法返回宣称清理已完成 |

执行相关包测试和 race 检查；Unix 与 Windows 均做相应平台验证，无法运行 Windows 时明确区分交叉编译检查与真实运行测试。分析时默认 Go 构建遇到已有 vendor 与 go.mod 不一致，使用 `-mod=readonly` 完成复现；实施时根据当时仓库依赖状态选择构建方式，不为本修复顺带更新依赖。

实施后的构建验证至少包含标准构建与 `go build -tags no_logs ./...`。`no_logs` 构建与测试是不同检查：当前部分测试文件没有相同 build tag，若扩展为 `go test -tags no_logs`，需单独识别现存测试兼容问题。设计评审阶段尚未执行这些检查；实施后已完成的检查及全仓库构建限制见开头“实施状态”。

### Linux 场景验证

在隔离的 Linux 测试环境持续产生足量、多块日志，阻断测试下游消费，待背压传递后归档删除旧 `.dat`。验证普通扫描能发现旧路径消失，超时后对应 `/proc/<pid>/fd` 引用和 `lsof` 的 deleted 条目消失。隔离其他文件活动后检查空间释放，避免将文件系统缓存、其他进程持有 FD 等因素误判为修复结果。

分别验证超时前恢复、超时后恢复和持续不可用，再连续执行多轮归档，确认 FD 与相关协程不持续增长。Kafka/HTTP 真实故障场景作为集成验证补充，不能仅以发送报错推断背压已经发生。

## 实施顺序

1. 固化最小失败用例及正常排空用例，确认阻塞位置和 FD 状态。
2. 实现 tailer 取消、幂等停止、不可逆丢弃及跨平台读取适配。
3. 接入 Scanner 的停止实例跟踪、配置和告警。
4. 完成 offset、轮转、多文件共享 pipeline、并发退出及平台回归。
5. 在 Linux 上完成删除文件和连续归档验证，再更新实施状态与发布说明，明确超时的数据取舍。

## Neon 评审意见逐项结论

以下为设计阶段基于当时源码的评审结论，保留用于说明方案取舍；当前实现与验证进度见开头“实施状态”。

| 编号 | 结论 | 代码依据与修订决策 |
| --- | --- | --- |
| 1：正常轮转误报警 | 采纳，补充证据口径 | `startStopTimer` 无条件等待窗口；正常 EOF 也会到期。按实际丢弃、未交接和未读数据分类，不能只凭 cancel 调用或某次 `n != 0` 判定丢数。 |
| 2：配置校验、透传、no_logs | 采纳并明确选择 | `InitConfig` 当前没有此项校验，`NewLogsAgent` 失败仅返回 nil。选择 InitConfig 中启用时 fail-fast，禁用时跳过；补齐 agent 透传与 no_logs 方法桩。 |
| 3：60 秒与 30+5 秒冲突 | 风险成立，修正“强退”表述 | `LogsAgent.Stop` 到期返回而非直接终止进程；`StreamStrategy` 取消后退出可留下上游堵塞，最终 auditor.Stop 不保证执行。本次明确保留外层策略，端到端关闭另项治理，不能只缩短文件超时就宣称解决。 |
| 4：同 key 重建、RemoveInput | 采纳，但不足以保证端到端 offset 隔离 | `scanKey` 按路径/容器标识，`Identifier` 按文件路径；`source.inputs` 无引用计数。暂缓同 key 非轮转重建、首次停止仅 RemoveInput 一次。旧 pipeline 消息迟到仍可能覆盖 registry，已单列边界。 |
| 5：SafeGoWithRestart 与 cleanup | 采纳 | `recover.go` 的 onDone 覆盖 backoff 中止；采用 runDone 后移交集合所有权再 cleanup，并覆盖未启动和重复停止。 |
| 6：轮转新实例启动失败 | 采纳并补齐重试语义 | 当前失败后旧实例仍在活跃 map，会被扫描尾部 Stop。先移入停止集合，并保存“待轮转重试”状态；只移动 map 而丢掉从头读取语义仍不完整。 |
| 7：Windows 停止与统计 | 采纳 | 内部循环、错误包装及计数遗漏均有源码依据；decodedOffset 确有 atomic/普通访问混用风险。统一整个重置/更新操作的同步，不只替换单次读写。 |
| 8：完成通知与提前 I/O 退出 | 采纳汇合方案，不采纳仅挪日志作为完成保证 | `decoder.Stop` 仅 close 输入，现有 done 由 forward 发布。使用 readDone/forwardDone 汇合，并覆盖读端先结束、转发仍堵塞的路径。 |
| 9：指标注册、Gauge | 方向采纳，修正重复注册处理 | 沿用默认 registry 与 self_metrics 采集；Inc/Dec 与实例集合转移配对。AlreadyRegisteredError 应复用已注册 collector 或使用包级单例，不能盲目忽略后更新新对象。 |
| 10：丢弃统计口径 | 采纳并明确口径 | 正常转发跳过空内容；只计本应发送的非空消息，以 RawDataLen 计其原始字节，未交接块另计，丢弃态不构造 Origin/Message。 |
| 11：FD 上限估算 | 仅作为容量估算采纳 | `open_files_limit + R × T` 不是硬上限或进程总 FD 数；需注明突发、多 Scanner、清理延迟及 Windows 临时句柄等假设。 |
| 12：追加验收 | 采纳 | 增加健康轮转自然到期、I/O 提前退出、未启动/重复停止、backoff 期间停止及 no_logs 构建；补充旧消息迟到、轮转重试和计数一致性检查。 |

本次评审暴露的两项独立限制是完整 LogsAgent 关闭协议、按路径 registry 的跨 pipeline 代际隔离。它们不应被本次 FD 修复的验收措辞掩盖；如要求同时解决，应扩展方案范围和 sender/auditor 接口后单独评审。

### Neon 二次评审结论

整体 LGTM，四项意见均采纳到设计和验收约束中：

| 编号 | 核对结果与修订 |
| --- | --- |
| 1：取消返回值矛盾 | 确认是文档错误。Unix 单块交接取消改为 `return 0, errTailerStopped`，未交接 n 单独统计；Windows 返回此前累计交接量。 |
| 2：关闭 FD 被误判为轮转 | 代码依据成立。读端关闭前发布退出状态，Scanner 优先进入停止流程，并补充检查到轮转转换之间的并发状态复核。 |
| 3：轮转重试关联 source | 采纳。记录 source 实例身份及可选 detectedPattern，源移除时精确清理，重试仍从头读取。 |
| 4：关闭前 Stat 检查 | 采纳为更准确的快照证据。使用旧句柄、失败视为未知；补充已读未交接块重复统计、截断及关闭后追加的边界。 |

以上为设计阶段的二次评审记录。当时仅修订文档；目前代码及回归测试已实现并完成本地复审，Linux/Windows 实机场景验证仍待完成，具体范围见开头“实施状态”。
