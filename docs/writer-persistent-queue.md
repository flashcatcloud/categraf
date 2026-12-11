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

单个 writer 需要不同的磁盘上限时，在对应的 `[[writers]]` 中设置 `persist_max_disk_usage`，例如 `persist_max_disk_usage = "100MiB"`。

每个数据块最多包含 `writer_opt.batch` 条 series，内容是 snappy 压缩后的 remote write 请求，与发往远端的请求体相同。

## 发送与重试

每个 writer 由一个协程按先进先出的顺序逐块发送。远端返回网络错误、`408`、`429` 或 `5xx` 时，该块保留在队列头部，间隔从 1 秒开始翻倍、最长 30 秒后重试。远端返回其他 `4xx`，例如 `400`、`409`，说明这个块永远不会被接受，categraf 丢弃该块、计数并继续发送后续数据。

补发严格按写入顺序进行，writer 恢复后新采集的数据排在积压数据之后发送，直到积压追平。这样做是为了兼容拒绝乱序样本的接收端，代价是恢复后的一段时间内实时数据有延迟。补发的样本带原始时间戳，远端如果拒绝过旧的样本并返回 `4xx`，按上面的规则丢弃。

## 磁盘占用

每个 writer 子目录中的数据文件按分段存放，单个分段大小为磁盘上限的 1/8，介于 64 KiB 和 64 MiB 之间。写入新数据块前，如果该 writer 的分段文件总大小会超过上限，categraf 先删除最旧的分段，再写入新块。因此每个 writer 目录中分段文件的总大小不超过配置的上限，另外只有几百字节的 `metainfo.json` 和锁文件。

达到上限时被删除的是最旧的未发送数据，同时打印一条 `W!` 日志并累加 `categraf_writer_queue_disk_dropped_bytes_total`。数据没有最长保留时间，只受磁盘上限约束。

writer 可达时，数据只经过内存，不写磁盘。只有内存中的块数达到 `max_inmemory_blocks`，即 writer 发送跟不上时，才开始写盘。积压补发完成后，已发送的分段文件会被删除；当前写入的分段读完且超过 1 MiB 时也会立即删除，所以恢复后目录占用回落到 1 MiB 以内。

## 数据丢失边界

以下情况仍会丢数据：

- 进程被 `kill -9`、OOM 或主机掉电：内存中最多 `max_inmemory_blocks` 个块，加上尚未打包的不足一个 `batch` 的 series，会丢失。正常停止（`SIGTERM`、`SIGINT`、systemd stop）时，这部分数据会先写入磁盘。
- 主机掉电还可能丢失操作系统尚未刷到磁盘的页缓存。categraf 不对每个块执行 `fsync`。
- `kill -9` 后，读位置最多落后 1 秒，重启后这部分数据会重复发送一次。远端对相同时间戳的样本通常按覆盖或去重处理。
- 达到磁盘上限时，最旧的数据被丢弃。
- 远端返回 `400`、`409` 等不可重试的状态码时，对应的块被丢弃。
- 数据文件被截断或损坏时，categraf 跳过该分段中损坏位置之后的数据，打印 `W!` 日志，累加 `categraf_writer_queue_corrupted_bytes_total`，然后继续发送后续分段。
- 写盘失败（例如磁盘满）时，该块被丢弃并计入 `categraf_writer_queue_push_dropped_blocks_total`。

## 运维注意事项

- 子目录名是 writer 完整 URL 的哈希值，修改 URL（包括其中的账号、密码或查询参数）后会使用新的子目录。旧目录中的数据不会再发送，categraf 启动时会打印 `W!` 日志提示该目录对应的 writer，确认不需要后可手动删除。
- 每个子目录由一个进程独占，第二个使用同一目录的 categraf 进程会启动失败。Windows 上不做该检查。
- 落盘目录权限为 `0700`，文件权限为 `0600`，属主为 categraf 运行用户。数据文件包含指标标签的明文，不做静态加密，能以运行用户或 root 登录主机的人可以读取。数据文件和 `metainfo.json` 不包含 `basic_auth_pass`、`headers` 等凭据，日志和自监控标签中的 writer 地址会去掉账号、密码和查询参数。发送失败的日志只记录状态码或去掉请求地址的网络错误，不打印远端响应体，并把配置中的 URL、查询参数值、密码和 header 值替换为 `<redacted>`。
- 关闭落盘后，已有的落盘目录不会被删除，也不会被读取。

## 自监控指标

开启落盘后，`self_metrics` 输入会采集以下指标。标签 `writer` 为去掉凭据和查询参数后的 writer 地址；标签 `queue` 为该 writer 的落盘子目录名，用于区分只有凭据或查询参数不同的 writer。日志中的 writer 也带同样的 `[queue <子目录名>]` 后缀。

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `categraf_writer_queue_disk_pending_bytes` | gauge | 磁盘上待发送的字节数 |
| `categraf_writer_queue_disk_usage_bytes` | gauge | 分段文件占用的字节数，包含已发送但尚未删除的部分（不超过 1 MiB） |
| `categraf_writer_queue_memory_pending_blocks` | gauge | 内存中待发送的块数 |
| `categraf_writer_queue_memory_pending_bytes` | gauge | 内存中待发送的字节数 |
| `categraf_writer_queue_disk_dropped_bytes_total` | counter | 因达到磁盘上限丢弃的未发送字节数 |
| `categraf_writer_queue_corrupted_bytes_total` | counter | 因文件截断或损坏跳过的字节数 |
| `categraf_writer_queue_push_dropped_blocks_total` | counter | 写盘失败或进程退出后到达而丢弃的块数 |
| `categraf_writer_send_blocks_total` | counter | 发送成功的块数 |
| `categraf_writer_send_failures_total` | counter | 发送失败的次数，包含可重试和不可重试的失败 |
| `categraf_writer_send_retries_total` | counter | 重试的次数 |
| `categraf_writer_send_dropped_blocks_total` | counter | 远端返回不可重试状态码而丢弃的块数 |

原有的 `categraf_current_queue_size` 等共享内存队列指标保持不变。开启落盘后共享队列会被持续快速取空，通常接近 0。

## 不在范围内

日志采集（`logs/`）的发送链路和内嵌 Prometheus agent（`[prometheus]`，已有自己的 WAL）不经过本队列。
