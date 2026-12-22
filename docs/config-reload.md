# 重载主配置

## 升级前检查

启动和重载都会检查以下配置。请在升级前修正，否则进程无法启动。

- 每个 writer 的 `url` 和启用的心跳 `url` 必须包含 `http://` 或 `https://` 及主机名，`headers` 中的键和值必须成对。
- `global.providers` 包含 `http` 时，必须设置有效的 `http_provider.remote_url` 和成对的 `headers`，即使已经启用日志采集也一样。
- `global.interval` 不能为负数。
- `[http]` 设置 `enable = true` 时，`address` 不能为空。
- `[log]` 的 `level` 只能是 `debug`、`info`、`warn`、`error` 或不填。

## 触发方式

| 方式 | 适用场景 | 操作 | 日志中的 `source` |
| --- | --- | --- | --- |
| `SIGHUP` | Linux 及其他类 Unix 系统 | `systemctl reload categraf`，直接启动的进程执行 `kill -HUP <PID>` | `SIGHUP` |
| 服务控制 | Windows 服务 | 在管理员命令行执行 `sc control categraf paramchange` | `paramchange` |
| 文件监听 | 已开启 `global.watch_configs` | 保存配置文件 | `file_watch` |

重载期间进程号保持不变。`SIGHUP` 和 `paramchange` 触发完整重载。发送前请写完所有配置文件。启动或重载期间收到多次 `SIGHUP`，agent 只保留一次待处理请求。退出信号优先于待处理的重载。

### Windows 服务

安装时用 `-win-service-name` 指定过服务名的，将命令中的 `categraf` 换成实际服务名。`paramchange` 需要服务的“暂停和继续”权限，系统默认只授予管理员和 SYSTEM，普通用户执行会返回错误 5（拒绝访问）。服务本身不再接受暂停和继续控制，`sc pause` 会返回错误。停止服务时如有重载正在进行，服务会持续向服务控制管理器上报停止进度。在交互式控制台中运行时没有服务控制，可开启文件监听或以服务方式运行。

### 文件监听

在 `[global]` 中设置 `watch_configs = true` 并显式重载一次（或重启）后，agent 监听 `--configs` 目录顶层和各 `input.*` 目录中的 `.toml`、`.json`、`.yaml`、`.yml` 文件。新增、修改、删除或重命名这些文件，新增或删除 `input.*` 目录，都会触发重载。最后一次变更后静默 2 秒触发一次；持续写入时，最迟在第一次变更后 10 秒触发。

以 `.` 开头的隐藏文件不触发，例如编辑器交换文件和先写入再改名的临时文件，改名后的正式文件会触发。注意不触发不等于不加载：目录顶层以 `.toml` 等后缀结尾的隐藏文件仍会在下一次重载时被读取。Kubernetes 更新 ConfigMap 时替换的 `..data` 链接会触发。`input.*` 的子目录和其他目录不在监听范围内。

同一时间窗口内，只改动 `input.*` 时，agent 只处理相应的本地插件，遵守 `--inputs` 过滤条件。内容校验和相同就保留原实例。新建目录会注册插件，删除目录会注销插件。插件配置读取、解析或地址族检查失败时，保留原实例，其他插件可独立更新。如果同时修改了主配置，执行完整重载。

文件监听读不到配置文件时，agent 依次等待 200 毫秒、5 秒和 30 秒后重试。等待期间仍能处理其他变更。最后一次读取仍失败才计入失败次数。`config.toml` 为空或文件解码失败时，agent 记录错误，等待下次保存。建议先写临时文件再改名。加载器会读取目录顶层所有以 `.toml`、`.json`、`.yaml`、`.yml` 结尾的文件，包括以 `.` 开头的隐藏文件，因此临时文件名不能以这些后缀结尾，例如使用 `config.toml.tmp`，不要使用 `.config.toml`。NFS 和 SMB 网络盘可能丢失文件事件，请使用显式重载。

开关只在启动和显式触发（`SIGHUP`、`paramchange`）时切换，文件监听触发的重载不会开启或关闭监听，以免写到一半的文件关掉监听。开启和关闭时，日志各输出一行 `config file watch enabled` 或 `config file watch disabled`。监听无法启动时（例如 inotify 实例数达到上限），日志输出 `config file watch unavailable`，其他触发方式不受影响，下一次重载会重试。

开关默认关闭，存量主机升级后行为不变。开启后，能写配置目录的用户无需发送信号的权限，保存文件即可修改上报地址和凭据、启用 ibex 远程执行或 exec 类插件。开启前请确认配置目录只允许 categraf 运行用户和管理员写入。

## 重载规则

修改主配置后，执行 `systemctl reload categraf`。直接启动的进程可执行 `kill -HUP <PID>`。两种方式都发送 `SIGHUP`，进程号保持不变。每次触发会重新读取磁盘文件。发送信号前请写完所有配置文件。

启动和重载都使用 `--configs` 指向的目录。加载器沿用原有的默认值、环境变量和多文件加载顺序。目录顶层的 TOML 文件会拼接解码，重复定义同一张表会报错。命令行指定的 `--interval`、`--debug`、`--debug-level`、`--test`、`--inputs` 继续生效。

agent 串行处理重载。主配置读取或校验失败时，原有采集和上报继续运行，本地插件保持原状。校验通过后，agent 整体切换配置快照。每次采集和推送请求沿用各自开始时读取的快照。已经进入队列的指标保留原标签和时间戳。

切换到 `http` 配置源时，agent 先用新主机名和标签请求远端配置。等待响应期间，采集、推送和心跳沿用原配置。首次请求超时、返回非 2xx 状态码或响应解析失败时，重载失败，原采集任务继续运行。请求成功后，agent 直接使用这次返回的配置。

完整重载会重新扫描本地 `input.*` 目录，按启动参数筛选插件。配置源不变时，agent 复用文件和初始化参数均未变化的实例。插件初始化时展开的 `$ip` 随主机 IP 更新。清空全部目标会停止该插件。

配置源不变时，单个插件的读取、解码或初始化失败不影响主配置和其他插件。请查看插件名对应的错误日志。普通插件先初始化新实例，成功后再停旧实例。如果同时调整地址族，agent 会用上次成功加载的配置校验新策略。

重建的插件沿用旧实例的采集节奏：新实例在旧实例上次开始采集后满一个采集间隔时首次采集，不会在重载后立即多采一次；`interval_times` 的计数也继续累加。因此修改插件配置后，新配置的第一个点最多延后一个采集间隔。

`snmp_trap`、`dcgm`，以及日志来源含 `udp://`、`tcp://`、`unix://` 的 `mtail`，需要独占端口、套接字或共享库。替换时先停旧实例，启动失败则尝试用上次成功加载的配置恢复，日志记录 `level=ERROR msg="input <插件名>: new configuration not applied (...)"`。切换期间可能漏采。只改全局主机名或地址族时，`snmp_trap` 保持监听。

这类插件的同一份失败配置不会在之后的重载中反复尝试，避免每次重载都中断监听。请修改配置内容后再重载，或重启进程；把配置改回正在运行的版本也会清除这一记录。`http_provider` 下发的这类插件同样先停旧实例，失败时恢复原配置，直到远端配置再次变化才重新尝试。

如果模块应用失败，agent 会恢复上一份有效配置。恢复也失败时，进程继续运行，日志显示“当前配置未完全生效”。请修正配置并再次重载，确认降级指标恢复为 `0`。

### 查看结果

在进程日志中查找 `msg="config reload" source=SIGHUP`。成功时 `level=INFO`，失败时 `level=ERROR`，按 `level=ERROR msg="config reload"` 过滤即可找到失败的重载。`[log] level` 为 `warn` 或 `error` 时不写成功的审计行，包括把级别改为 `warn` 的那次重载，请用下表的 `categraf_config_reload_success_total` 和 `categraf_config_reload_last_success_timestamp_seconds` 确认重载成功。`result` 表示成功或失败，`reason` 说明原因，`changed` 列出变更项，`deferred` 列出已变更但需重启才生效的配置项，目前只可能是 `writer_opt.persist.enable` 和 `writer_opt.persist.data_dir`。`changed` 和 `deferred` 只记录配置项名称。`reason` 不包含凭据、URL、请求头的值和文件内容，但可能包含本地文件路径和监听地址，例如 `cannot load http.cert_file or http.key_file: open <路径>: ...`、`cannot open log.file_name: ...`。即使开启 `print_configs`，重载也不会重新打印完整配置。

启用 `input.self_metrics` 后，可查看以下进程级指标。

| 指标 | 含义 |
| --- | --- |
| `categraf_config_reload_success_total` | 成功次数 |
| `categraf_config_reload_failure_total` | 失败次数，包含应用失败后成功恢复的情况 |
| `categraf_config_reload_last_success_timestamp_seconds` | 最近一次成功的 Unix 时间戳，单位为秒，首次成功前为 `0` |
| `categraf_config_reload_degraded` | 恢复失败时为 `1`，下一次完整重载成功后清零 |

## 配置项生效类别

| 类别 | 配置项 | 影响 |
| --- | --- | --- |
| 直接生效 | `global.labels`、`global.hostname`、`global.omit_hostname` | 标签键区分大小写。主机名变更影响后续采集和心跳。省略主机名只影响采集指标上的默认主机标签 |
| 直接生效 | `global.interval`、`global.precision`、`global.concurrency` | 影响默认采集间隔、时间戳精度和实例并发数。插件单独指定的间隔优先 |
| 重建模块后生效 | `global.providers` | 按新的配置来源集合重建采集模块。切换到 `http` 前，须已配置可用的 `http_provider` |
| 直接生效 | `writer_opt.batch`、`writer_opt.chan_size`、磁盘队列容量和刷新间隔 | 已接收的数据保留，后续入队和分批使用新值 |
| 按变化切换 | `writers`、`heartbeat`、`logs` | 见下文“上报链路” |
| 重建组件后生效 | `http`、`log`、`prometheus`、`global.ip_family`、`global.ip_family_strict`、`global.network_overrides` | 见“服务入口与内嵌组件” |
| 运行中生效 | `ibex`、`http_provider` | 执行中的任务和已下发的插件不中断，见“服务入口与内嵌组件” |
| 仅重启生效 | `writer_opt.persist.enable`、`writer_opt.persist.data_dir` | 运行中保留启动值，记录“需重启生效”警告，并列入审计日志的 `deferred`。其他有效变更继续应用 |

省略 `providers` 时默认使用 `local`。为兼容旧配置，启动时已显式配置空列表的进程继续把空列表视为 `local`。其他进程将 `providers` 改为空列表会关闭指标采集。如果没有任何可运行的 agent 模块，重载失败。

## 升级说明

### 行为变化

- `SIGHUP` 不再重启所有模块。配置源不变时，文件和初始化参数均未变化的插件实例会被复用。日志采集和内嵌 prometheus 只在各自配置段或地址族变化时重建，ibex 在运行中更新，只在 `enable` 切换时启停。过去依赖 `SIGHUP` 让插件重新读取证书或其他外部文件的做法不再有效，请改为重启进程。
- 以下配置在旧版本中可以启动，新版本启动失败，见“升级前检查”：`global.interval` 为负数；`[http]` 启用但 `address` 为空；writer、心跳或 `http_provider` 的 URL 不是带主机名的 `http://`、`https://` 地址，或 `headers` 不成对。
- 内嵌 prometheus 无法监听 `web_address` 时不再退出进程，而是记录 `level=ERROR` 日志，其他模块继续运行。
- `dcgm` 插件初始化失败时不再调用 `log.Fatal` 退出进程，而是按插件初始化失败处理。
- 过去每次 `SIGHUP` 都会让所有插件立即采集一次；现在重建的插件沿用原有采集节奏，不再立即采集。

### 启动时的兼容处理

- 未知的 `global.precision` 会告警并沿用毫秒精度。启动和重载使用同一规则，每次读取配置都会告警，`changed` 不会因此报告 `global.precision`。
- 未开启磁盘队列时，`writer_opt.persist.max_disk_usage_per_writer` 和 `writers.persist_max_disk_usage` 格式错误只告警，启动和重载都不会失败。配置文件中开启了磁盘队列时，这些格式错误会使启动和重载失败。
- 仅配置 `http.cert_file` 或 `http.key_file` 时沿用明文 HTTP。需要 TLS 时请同时配置证书和私钥。
- 未启用磁盘队列时，原来的共享内存队列改为每个 writer 独立排队。队列总容量上限随目的地数量增加。每次入队时，任一队列拒绝该批次，`FailCount`（`metrics_enqueue_failed_count`）就增加一次，其他队列仍可接收。`current_queue_size` 表示最近一次入队时最长队列的长度。

## 上报链路

新增 writer 后，新指标同时发往原有和新增的目的地。只改超时或连接参数时，保留原队列，后续请求使用新参数。重载不会重新分配已经发出的请求。地址为空、容量格式错误、队列目录冲突或客户端初始化失败时，整次重载失败，原配置继续工作。

### 未开启磁盘队列

每个目的地独立排队。相同 URL 仍以最后一个 writer 为准。`writer_opt.batch` 决定每批序列数，`chan_size` 限制每个队列的长度。缩容时不裁剪积压。剩余空间不足时，新批次仍按队列已满处理。多个目的地同时积压时，内存占用可能增加。

移除 writer 后立即停止向它入队。旧队列继续发送，同一次重载中移除的所有 writer 共用 5 秒 等待上限。到期取消未完成的请求并丢弃剩余数据。修改地址、鉴权信息、请求头或 TLS 客户端身份时，旧目的地按移除处理，避免把积压发给其他租户。

查看每个移除记录的 `dropped_series`。启用 `input.self_metrics` 后，`categraf_writer_removed_dropped_series_total` 累计这些数量，单位为时间序列。计数包含排空期间发送失败的序列和超时后仍未确认的序列。若接收端已写入但响应丢失，发送端仍会计为未确认。

### 已开启磁盘队列

移除 writer 后，agent 把待发数据留在原目录，按无主队列报告。重新添加使用该目录的 writer 后，agent 继续发送积压。重载时未确认的请求可能重发。

| 配置项 | 生效方式 | 对积压的影响 |
| --- | --- | --- |
| `writer_opt.persist.enable`、`writer_opt.persist.data_dir` | 仅重启 | 重载保留启动值，并提示“需重启生效” |
| `writer_opt.persist.max_disk_usage_per_writer`、`writers.persist_max_disk_usage` | 重载 | 单个 writer 的上限优先。缩容后继续写入时，超限仍按原规则淘汰旧数据 |
| `writer_opt.persist.max_inmemory_blocks`、`writer_opt.persist.flush_interval` | 重载 | 后续入队按新上限转存磁盘，未满批次按新间隔刷新 |
| `writers.persist_queue_id` | 重载 | 指定目录名。更换标识后，原目录失去归属，直到有 writer 再次使用它 |

省略 `persist_queue_id` 时，地址、基本认证信息、请求头和 TLS 客户端身份共同决定目录名。改变其中任一项可能切换目录。固定 `persist_queue_id` 时，新目的地会接收原目录的积压。轮换凭据前请确认新旧目的地属于同一租户。

### 心跳和日志采集

修改 `heartbeat` 的地址、间隔、凭据、代理或 TLS 设置后，agent 停止原心跳，下一次使用新配置。`enable = false` 停止心跳，改回 `true` 后恢复。writer 和心跳地址变更会分别记录 `high impact` 日志，只显示字段名。

停止或重建心跳时，进行中的自升级继续执行，心跳退出无需等待升级结束。升级完成前新心跳不会重复启动升级。

修改 `[logs]` 后，agent 先建立新发送管道。等待 Kafka 连接期间或建连失败后，旧管道仍使用原主机名，向原集群的原主题发送日志。采集项单独指定的 `topic` 和 `accuracy` 优先于管道默认值。

建立成功后，agent 停止旧采集并刷新已确认的读取位置，再启动新采集。旧管道超时未退出时，重载失败，避免两套采集同时读写同一份文件和进度记录。旧管道退出后，agent 会按已生效的配置尝试恢复一次。请再次完整重载并检查降级指标。未变化的文件从上次确认的位置继续读取，切换 `run_path` 也会继承位置。如果还没有确认记录，agent 会从旧采集器打开文件时的位置续读，避免跳过切换期间写入的首行。新文件按 `start_position` 读取。

如果 TCP 或 UDP 端口绑定失败，或所有日志发送管道都启动失败，重载会报错。agent 会尝试恢复旧监听，并按上述位置恢复文件采集。只修改其他配置段时，日志采集继续运行。

## 服务入口与内嵌组件

| 配置段 | 生效方式 | 对运行中业务的影响 |
| --- | --- | --- |
| `http` | 地址、证书、超时、`print_access`、`run_mode` 变化时重建 HTTP 推送入口。`enable` 切换时启动或停止 | 先在新地址完成监听再切换。旧入口停止接收后，已接入的请求处理完再关闭，最长等待 5 秒。地址不变时沿用原端口，切换期间不拒绝连接 |
| `log` | 输出目标、轮转参数和 `level` 立即生效，见 [进程日志](logging.md) | 切换前在原输出写一行 `process log continues in <目标>` |
| `ibex` | `enable` 切换时启动或停止，重新启用时按当时的 `servers` 建立连接。`servers`、`interval`、`drain_grace`、`meta_dir` 在运行中生效 | 修改 `servers` 会断开当前连接，下一次上报连接新地址。执行中的任务不中断，继续使用开始时的 `meta_dir`。关闭 ibex 时，执行中的任务按 `drain_grace` 处理 |
| `prometheus` | 任一项变化时重启内嵌 prometheus | 重启期间暂停抓取，WAL 数据保留在原目录。`scrape_config_file` 的文件内容只在内嵌 prometheus 收到 `SIGHUP` 时重读。`paramchange` 和文件监听不会重读该文件，除非 `[prometheus]` 配置段本身变化导致重启 |
| `http_provider` | 地址、凭据、headers、TLS、超时和轮询间隔在下一轮拉取时生效 | 保留已下发的插件和版本号。`SIGHUP` 或 `paramchange` 成功后立即异步拉取一次，文件监听按轮询间隔拉取 |

使用 `no_ibex` 或 `no_prometheus` 构建标签的精简构建不包含对应模块。重载时新启用这类模块会在任何模块变更前被拒绝，原因为 `<模块>: not included in this build, cannot enable it`，其他配置也不生效。启动时已启用的这类模块与启动时一样被忽略，不影响重载。`no_logs` 构建不解析 `[logs]` 配置段，启用或修改它都不生效，也不影响重载。

### Prometheus 就绪检查

内嵌 Prometheus 的 `retention_size` 格式错误时，配置校验失败。若无法监听 `web_address` 或预检 `scrape_config_file` 失败，agent 会尝试按原配置恢复。

启动和重载都异步回放 WAL，不限制回放时间。重载成功后，请检查 `/-/ready` 是否返回 HTTP 200。WAL 打开失败或异步启动失败时，请查看 Prometheus 日志，修正问题并再次重载。

停止旧实例最多等待 90 秒。超时后重载报错。旧实例退出并释放 WAL 和指标注册前，agent 会拒绝再启动实例。请在清理完成后重新触发重载。

WAL 回放期间无法中断。回放未完成时，需要重启或停用内嵌 prometheus 的重载会直接失败，原因为 `prometheus: embedded instance is still replaying its WAL`，请等就绪后再重载。进程退出时最多等待回放 5 秒，然后继续关闭其他模块并刷写磁盘队列。

内嵌 prometheus 已经不在运行（例如启动时端口被占用）且 `[prometheus]` 配置段未变化时，每次重载会尽力重新启动它。失败只记录日志，不影响本次重载的结果。

### HTTP 监听地址冲突

切换 `http.address` 时，新旧地址必须能同时绑定。例如从 `:9100` 或 `127.0.0.1:9100` 切到 `0.0.0.0:9100` 可能因端口冲突而失败，旧地址继续提供服务。请先切到空闲端口，再切到目标地址，或在维护窗口重启进程。

新地址已被占用、证书加载失败或日志文件无法创建时，重载失败，原入口和组件继续运行。`run_mode` 可选 `debug`、`release` 和 `test`。

### 地址族

`global.ip_family`、`ip_family_strict` 和 `network_overrides` 重载即生效。

- 取值非法或模块名未知时，重载失败。
- `ip_family_strict` 生效时，如果新设置会让正在运行的插件被拒绝，整次重载失败，`reason` 列出这些插件。
- 生效后，受影响的本地插件和远端下发的插件按新设置重新启动。远端插件使用已缓存的配置，不额外请求配置中心。
- writer 和心跳的后续请求改用按新地址族建立的连接，旧连接空闲后关闭。http_provider 和 ibex 重新建立连接。内嵌 prometheus 和日志采集在各自模块的地址族变化时重启。
- 未设置 `HOSTIP` 时，地址族或 `writers` 变化后重新探测主机 IP，`$ip` 生成的主机名和标签随之变化。设置了 `HOSTIP` 时始终以环境变量为准。
- `PREFER_IPV4_STACK` 仍只在启动时读取。

### 审计日志

以下变更各写一行独立日志。日志只包含监听地址和服务端地址，不包含凭据、路径和查询参数。

| 变更 | 日志 |
| --- | --- |
| HTTP 推送入口启停或改地址 | `http server listening on`、`http server listen address changed from <旧> to <新>`、`http server stopped listening on` |
| 启用 ibex 或修改服务端地址 | `ibex servers: [...]`、`ibex servers changed to [...]` |
| 修改配置中心地址 | `http provider: remote endpoint changed from <scheme://host> to <scheme://host>` |

这些配置项在重载结果之前还有一行 `config reload high impact field=<配置项>` 告警，用于检索尝试过的变更。
