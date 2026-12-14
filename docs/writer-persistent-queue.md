# 指标 writer 落盘队列

本文面向在主机上运行 categraf 的运维人员，说明如何开启指标 writer 的落盘队列、磁盘会占用多少、哪些情况下仍会丢数据，以及如何通过自监控指标观察队列。

## 解决的问题

未开启落盘时，所有 `[[writers]]` 共用一个内存队列，上限为 `writer_opt.chan_size` 条 series。某个 writer 以连接超时的方式不可达时，发送协程每批都要等满超时才返回，队列很快涨到上限，进程内存随之升高，此后新样本被丢弃。发送失败的批次不会重试。`api` 的 remote write、falcon、opentsdb 接收入口直接同步发送，writer 不可达时请求会一直等待。

开启落盘后：

- 每个 writer 有独立的队列和发送协程，一个 writer 不可达，不影响其他 writer。
- 内存只保留每个 writer 最新的少量数据块，其余数据写入本地磁盘，内存不随故障时长增长。
- 发送失败的数据块会重试。writer 恢复后，积压数据按写入顺序补发；进程重启后，磁盘上的未发送数据继续补发。
- `agent` 采集、pushgateway 以及 `api` 的 remote write、falcon、opentsdb 接收入口都只把数据放入队列，不再等待 writer 响应。

未开启落盘时，行为与之前的版本一致，不创建落盘目录。

## 开启方式

在 `conf/config.toml` 中增加以下配置并重启 categraf：

```toml
[writer_opt]
batch = 1000
chan_size = 1000000

[writer_opt.persist]
enable = true
# data_dir = "./data/writer-queue"
# max_disk_usage_per_writer = "5GiB"
# max_inmemory_blocks = 100
# flush_interval = "1s"
```

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `enable` | `false` | 是否开启落盘队列 |
| `data_dir` | `./data/writer-queue` | 落盘根目录，相对路径基于 categraf 二进制所在目录。每个 writer 在其下有一个子目录 |
| `max_disk_usage_per_writer` | `5GiB` | 每个 writer 的磁盘上限，支持 `KiB`、`MiB`、`GiB` 或字节数 |
| `max_inmemory_blocks` | `100` | 每个 writer 在内存中保留的最新数据块数。设为 `0` 时每个块都直接写盘 |
| `flush_interval` | `1s` | 不足 `batch` 条 series 时，最长等待多久打包成一个数据块 |

单个 writer 可以在对应的 `[[writers]]` 中覆盖以下两项：

| 配置项 | 说明 |
| --- | --- |
| `persist_max_disk_usage` | 该 writer 的磁盘上限，例如 `"100MiB"` |
| `persist_queue_id` | 显式指定该 writer 的落盘子目录名，只能包含字母、数字、`.`、`_`、`-`，长度 1 到 64，各 writer 之间不能重复。不设置时按 URL、basic auth、headers 和 TLS 客户端身份计算，见[队列目录与租户](#队列目录与租户) |

使用 `--test` 运行时只打印采集结果，不打开、不加锁、不补发落盘队列，可以在正式进程运行时执行。

每个数据块最多包含 `writer_opt.batch` 条 series，内容是 snappy 压缩后的 remote write 请求，与发往远端的请求体相同。

## 发送与重试

每个 writer 由一个协程按先进先出的顺序逐块发送。远端返回网络错误、`408`、`429` 或 `5xx` 时，该块保留在队列头部，间隔从 1 秒开始翻倍、最长 30 秒后重试。远端返回其他 `4xx`，例如 `400`、`409`，说明这个块永远不会被接受，categraf 丢弃该块、计数并继续发送后续数据。远端已返回状态码但响应体没读完（例如响应体短于 `Content-Length`）时，同样按状态码判断，`400` 不会被无限重试。

某个块单独持续失败（例如只有这个块一直触发远端 `500` 或 `429`）时，它会一直留在队列头部重试，后续数据持续进入磁盘。磁盘达到上限后，这个块随最旧的分段被淘汰，sender 在下一次重试前发现它已不在队列中，改为发送剩余数据中最旧的块，不需要重启进程。

补发严格按写入顺序进行，writer 恢复后新采集的数据排在积压数据之后发送，直到积压追平。这样做是为了兼容拒绝乱序样本的接收端，代价是恢复后的一段时间内实时数据有延迟。补发的样本带原始时间戳，远端如果拒绝过旧的样本并返回 `4xx`，按上面的规则丢弃。

## 磁盘占用

每个 writer 子目录中的数据文件按分段存放，单个分段大小为磁盘上限的 1/8，介于 64 KiB 和 64 MiB 之间。写入新数据块前，如果该 writer 的分段文件总大小会超过上限，categraf 先删除最旧的分段，再写入新块。因此每个 writer 目录中分段文件的总大小不超过配置的上限，另外只有几百字节的 `metainfo.json` 和锁文件。

达到上限时被删除的是最旧的未发送数据，同时打印一条 `W!` 日志并累加 `categraf_writer_queue_disk_dropped_bytes_total`。数据没有最长保留时间，只受磁盘上限约束。

分段文件删除失败（例如目录失去写权限）时，它占用的空间仍计入上限，`categraf_writer_queue_disk_usage_bytes` 与磁盘上的实际大小一致。已读完的分段会在下次需要腾出空间时重试删除，并且先于未发送的数据删除。为腾出空间需要删除最旧的未发送分段却删除失败时，categraf 放弃写入当前这个块，它计入 `categraf_writer_queue_push_dropped_blocks_total` 并打印日志，原有积压保持不变，重启后仍会补发。

writer 可达时，数据只经过内存，不写磁盘。只有内存中的块数达到 `max_inmemory_blocks`，即 writer 发送跟不上时，才开始写盘。积压补发完成后，已发送的分段文件会被删除；当前写入的分段读完且超过 1 MiB 时也会立即删除，所以恢复后目录占用回落到 1 MiB 以内。

## 数据丢失边界

数据从产生到写入磁盘要经过以下几处内存缓冲：

1. 共享内存队列：`agent` 采集和 pushgateway 的样本先进入这个队列，上限为 `writer_opt.chan_size` 条 series，默认 1000000。后台协程每次取走最多 `batch` 条，平时接近 0，采集突增或写盘变慢时会堆积。remote write、falcon、opentsdb 接收入口不经过这个队列。
2. 已从共享队列取出、尚未交给落盘队列的一批，最多 `batch` 条 series。
3. 待打包的 series，不足 `batch` 条，最长等待 `flush_interval`。
4. 每个 writer 内存中最新的数据块，最多 `max_inmemory_blocks` 个，每块最多 `batch` 条 series。

以下情况仍会丢数据：

- 进程被 `kill -9` 或 OOM 终止：上面 4 处缓冲中的数据全部丢失，上限约为 `chan_size + 2 × batch + max_inmemory_blocks × batch` 条 series。默认配置下约为 1000000 + 2000 + 100000 条，其中共享队列平时接近 0。`max_inmemory_blocks = 0` 时第 4 项为 0，前 3 项仍然存在，上限约为 `chan_size + 2 × batch`。已经写入磁盘的块不受 `kill -9` 影响。
- 主机掉电：除上述数据外，还可能丢失操作系统尚未刷到磁盘的页缓存。categraf 不对每个块执行 `fsync`。
- `kill -9` 后，读位置最多落后 1 秒，重启后这部分数据会重复发送一次。远端对相同时间戳的样本通常按覆盖或去重处理。
- 达到磁盘上限时，最旧的数据被丢弃。
- 远端返回 `400`、`409` 等不可重试的状态码时，对应的块被丢弃。
- 数据文件被截断、块长度非法或校验和不一致时，categraf 跳过该分段中损坏位置之后的数据，打印 `W!` 日志，累加 `categraf_writer_queue_corrupted_bytes_total`，然后继续发送后续分段。分段文件不存在时同样跳过。权限不足、I/O 错误、文件句柄耗尽等读失败不会跳过数据：categraf 保留读位置，打印 `W!` 日志，累加 `categraf_writer_queue_disk_read_errors_total`，间隔从 1 秒开始翻倍、最长 30 秒后重读，问题修复后从原位置继续发送。
- 写盘失败（例如磁盘满）时，该块被丢弃并计入 `categraf_writer_queue_push_dropped_blocks_total`。

正常停止（`SIGTERM`、`SIGINT`、systemd stop）时，categraf 按以下顺序退出，上面 4 处缓冲中的数据都会写入磁盘：

1. 依次执行各采集模块的停止流程：通知指标采集插件停止，并停止日志采集（`[logs]`）、内嵌 Prometheus agent 以及其他已开启的模块。这一步不受下面两个超时限制，耗时取决于开启了哪些模块。例如日志采集的停止流程最长约 35 秒（等待 30 秒后强制停止，再等待 5 秒）。执行这一步时，HTTP 服务仍在接收请求，收到的数据照常进入队列。
2. HTTP 服务停止接收新请求，处理中的请求最多再给 5 秒完成。已返回 `2xx` 的请求，数据都已进入队列。
3. 等待指标采集插件结束当前这一轮采集并交出数据，最多 10 秒，从这一步开始计时。
4. 取空共享内存队列，打包剩余 series，把内存中的块写入磁盘，然后关闭队列。这一步没有超时，耗时取决于积压量和磁盘速度。

5 秒和 10 秒只分别限制第 2 步和第 3 步，不是整个退出过程的上限。第 3 步超时后仍未结束的采集，categraf 打印 `W!` 日志列出这些插件，它们之后产生的数据被丢弃，并打印 `writer queues are closed, dropped series written too late` 日志。

使用 systemd 等进程管理工具时，停止超时（systemd 的 `TimeoutStopSec`）应大于以下各项之和，否则进程会在写盘完成前被强制终止，内存中的数据丢失：

- 第 1 步各模块停止的耗时。未开启日志采集时通常在 1 秒以内；开启日志采集时按 35 秒计。
- 第 2 步和第 3 步的上限，共 15 秒。
- 第 4 步的写盘耗时。可以用日志中 `http server stopped` 到 `closed, pending on disk` 两行的时间差估算，这个差值还包含第 3 步的等待，估算结果偏大。

例如开启日志采集时，停止超时至少取 35 + 15 + 写盘耗时，建议不低于 60 秒。categraf `--install` 生成的 systemd unit 未设置 `TimeoutStopSec`，使用 systemd 的默认值，通常为 90 秒。

## 队列目录与租户

不设置 `persist_queue_id` 时，子目录名是以下配置的哈希值：

- writer 的完整 URL，包括其中的账号、密码和查询参数
- `basic_auth_user` 和 `basic_auth_pass`
- 全部 `headers`
- TLS 客户端身份：实际加载的客户端证书（`tls_cert`）的主题、签发者、签发密钥和 SAN，以及 `tls_server_name`

header 名不区分大小写和顺序，发送时 `Host`、`host` 等写法也都会设置请求的目标主机，与目录计算一致。客户端证书按文件内容计算，同一路径下替换成另一个身份的证书，同样会切换目录。SAN 按类型（DNS、email、IP、URI）分别计入，文本相同但类型不同的 SAN 视为不同身份。同一类 SAN 的排列顺序不影响目录。

签发者名称相同的两个独立 CA 也会得到不同的目录。categraf 按以下顺序确定签发密钥：

1. 证书文件中附带的签发 CA 证书的公钥
2. 自签名证书自身的公钥
3. 证书的 Authority Key Identifier

同一 CA 为同一身份续期时不会切换目录，续期指主题和各类 SAN 不变，只换密钥和序列号。三者都没有时，categraf 无法可靠判断签发者，每张新证书都使用新目录。续期后的旧积压按孤儿目录处理，可用 `persist_queue_id` 收养。

在证书文件中补齐或移除签发 CA 证书，即使叶证书和私钥都不变，签发密钥的来源也会在第 1 种和第 3 种之间切换，默认目录随之改变，原积压不会自动补发。categraf 不会自动关联这两个目录，因为仅凭 Authority Key Identifier 无法确认新附带的 CA 就是原来的签发者。确认是同一身份后，按以下步骤接回积压：

1. 在启动日志的孤儿目录 `W!` 中找到旧目录名，日志中写明了它上次由哪个 writer 使用。
2. 核实叶证书和私钥没有变化，并核实附带的 CA 证书确实签发了该叶证书，例如 `openssl verify -partial_chain -CAfile <CA 证书> <叶证书>`。
3. 在该 writer 中设置 `persist_queue_id = "<旧目录名>"` 并重启。

只配置了 URL 的 writer，以及按 URL、basic auth 和 headers 计算的目录，目录名与之前的版本相同。

很多接收端按 header（例如 `X-Scope-OrgID`）、认证信息或客户端证书区分租户。上述任一配置变化后，writer 使用新的子目录，旧目录中的积压不会发往新的租户或地址。轮换 token 或密码同样会切换目录。

旧目录中的数据保留在原处，不会发送。categraf 启动时对每个这样的目录打印一条 `W!` 日志，包含目录路径、数据大小、写入它的 writer 和处理方法：

- 确认积压属于该 writer 当前的租户，例如只是轮换了 token 或更换了证书签发者：在该 writer 中设置 `persist_queue_id = "<旧目录名>"` 并重启，积压会按顺序补发。补发完成后可以保留这项配置。
- 积压不属于当前租户，或不再需要：删除该目录。

设置了 `persist_queue_id` 后，目录名固定，修改 URL、认证信息、header 或客户端证书都不会切换目录，积压会发往修改后的目标。只在确认积压应该发往新目标时这样做。URL 变化时，categraf 启动日志会提示该目录上次由哪个 writer 使用。

多个 `[[writers]]` 可以使用相同的 URL，例如每个租户一个 writer、用 `X-Scope-OrgID` 区分。开启落盘时，每个 writer 有自己的目录和发送协程。URL、basic auth、headers 和 TLS 身份完全相同的 writer 视为同一个目标，只保留一个队列并打印 `W!` 日志。两个 writer 显式设置了相同的 `persist_queue_id` 时，categraf 启动失败。

## 运维注意事项

- 每个子目录由一个进程独占，第二个使用同一目录的 categraf 进程会启动失败。Windows 等不支持 `flock` 的平台不做该检查。
- 落盘目录权限为 `0700`，文件权限为 `0600`，属主为 categraf 运行用户。数据文件包含指标标签的明文，不做静态加密，能以运行用户或 root 登录主机的人可以读取。数据文件和 `metainfo.json` 不包含 `basic_auth_pass`、`headers` 等凭据，日志和自监控标签中的 writer 地址会去掉账号、密码和查询参数。发送失败的日志只记录状态码或去掉请求地址的网络错误，不打印远端响应体，并把配置中的 URL、查询参数值、密码和 header 值替换为 `<redacted>`。
- 关闭落盘后，已有的落盘目录不会被删除，也不会被读取。

## 自监控指标

开启落盘后，`self_metrics` 输入会采集以下指标。标签 `writer` 为去掉凭据和查询参数后的 writer 地址；标签 `queue` 为该 writer 的落盘子目录名，用于区分地址相同、只有凭据、header、TLS 身份或查询参数不同的 writer。日志中的 writer 也带同样的 `[queue <子目录名>]` 后缀。

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `categraf_writer_queue_disk_pending_bytes` | gauge | 磁盘上待发送的字节数 |
| `categraf_writer_queue_disk_usage_bytes` | gauge | 分段文件占用的字节数，包含已发送但尚未删除的部分（不超过 1 MiB） |
| `categraf_writer_queue_memory_pending_blocks` | gauge | 内存中待发送的块数 |
| `categraf_writer_queue_memory_pending_bytes` | gauge | 内存中待发送的字节数 |
| `categraf_writer_queue_disk_dropped_bytes_total` | counter | 因达到磁盘上限丢弃的未发送字节数 |
| `categraf_writer_queue_corrupted_bytes_total` | counter | 因文件截断或损坏跳过的字节数 |
| `categraf_writer_queue_disk_read_errors_total` | counter | 读磁盘失败、保留读位置等待重试的次数，持续增长说明需要检查目录权限或磁盘 |
| `categraf_writer_queue_push_dropped_blocks_total` | counter | 写盘失败或进程退出后到达而丢弃的块数 |
| `categraf_writer_send_blocks_total` | counter | 发送成功的块数 |
| `categraf_writer_send_failures_total` | counter | 发送失败的次数，包含可重试和不可重试的失败 |
| `categraf_writer_send_retries_total` | counter | 重试的次数 |
| `categraf_writer_send_dropped_blocks_total` | counter | 远端返回不可重试状态码而丢弃的块数 |

原有的 `categraf_current_queue_size` 等共享内存队列指标保持不变。开启落盘后共享队列会被持续快速取空，通常接近 0。

## 不在范围内

日志采集（`logs/`）的发送链路和内嵌 Prometheus agent（`[prometheus]`，已有自己的 WAL）不经过本队列。
