# 进程日志

categraf 的所有进程日志由 `config.toml` 的 `[log]` 统一控制格式、级别和输出位置，包括内置模块、各采集插件、内嵌 prometheus，以及插件依赖的 `logrus`、`go-kit/log`、`log/slog` 和标准库 `log`。

## 格式

每行是一条 `log/slog` 文本格式（key=value）的记录：

```text
time=2026-12-18T17:47:00.123+08:00 level=ERROR msg="failed to gather: connection refused" plugin=mysql
time=2026-12-18T17:47:01.002+08:00 level=INFO msg="config reload" source=SIGHUP result=success reason=- changed=[log.level] deferred=[] degraded=0
```

- `time`、`level`、`msg` 每行都有。`level` 取值为 `DEBUG`、`INFO`、`WARN`、`ERROR`。
- 插件输出的记录带 `plugin=<插件目录名>`。
- 值含空格、等号或引号时加双引号，换行写成 `\n`，一条记录始终占一行。

不提供 JSON 格式和格式切换配置。

## 级别

```toml
[log]
level = "info"
```

| 取值 | 输出 |
| --- | --- |
| `debug` | 全部记录 |
| `info` | `INFO`、`WARN`、`ERROR`，默认值 |
| `warn` | `WARN`、`ERROR` |
| `error` | `ERROR` |

- 取值不区分大小写，其他值在启动时报错退出，例如 `invalid log.level "verbose", valid values are debug, info, warn, error`。
- `--debug` 等价于 `level = "debug"`，优先于配置文件。配置文件中的非法值在带 `--debug` 时仍会报错。
- 修改 `level` 后执行 `SIGHUP`、Windows 服务 `paramchange` 或文件监听重载，新级别不重启进程即生效。值非法时重载失败，保留原级别。
- `--debug-level` 保留，只控制 `snmp` 和 `node_exporter` 的 buddyinfo 是否输出额外的调试记录，这些记录仍需 `debug` 级别才会写出。

### 插件自带的 log_level

`kafka`、`apache`、`mongodb` 和 `[prometheus]` 的 `log_level` 继续生效。实际输出级别取该配置与 `[log] level` 中更严格的一个。例如 `[log] level = "debug"`、`kafka` 的 `log_level = "error"` 时，kafka 只输出 `ERROR`。不配置 `log_level` 时只受 `[log] level` 控制；示例配置中 `[prometheus]` 写了 `log_level = "info"`，要看内嵌 prometheus 的 `DEBUG` 记录，请删除该项或改为 `debug`。

## 输出位置

`[log]` 的 `file_name`、`max_size`、`max_age`、`max_backups`、`local_time`、`compress` 含义不变，对所有日志生效。原先直接写标准输出或标准错误的 `kafka`、`apache`、`keepalived`、`dcgm`、`mongodb`、`huatuo` 子进程输出和 AWS SDK 调试日志，也写入 `file_name`。

`--test` 模式向标准输出打印指标的行为不变。`--debug` 不再把每个上报的指标打印到标准输出，改为按 `DEBUG` 级别写入进程日志。

## 开发约定

- 使用 `flashcat.cloud/categraf/pkg/logx`，例如 `logx.Errorf("failed to gather: %v", err)` 或 `logx.Warn("slow gather", "duration", d)`。不 import 标准库 `log`，不在正文写 `E!` 等前缀，不用 debug 开关包裹日志语句。
- 参数构造开销大时，用 `logx.Enabled(slog.LevelDebug)` 判断后再构造。
- `inputs/<插件>/` 下的代码自动带 `plugin` 字段。需要把 logger 交给依赖库时，用 `logx.Plugin(name)`（slog）、`logx.GoKit`、`logx.Logrus`、`logx.NewPrinter`（Print/Printf 接口）或 `logx.NewWriter`（子进程输出），插件自带级别用 `logx.WithMinLevel`。不要自建 slog handler。
- 合并上游后运行 `go test ./pkg/logx/`。`TestNoStandardLogInOwnCode` 会列出仍 import 标准库 `log` 或带 `E!` 等前缀的文件，按下表迁移。

## 升级说明

日志格式不向后兼容。按 `E!`、`W!` 等关键字或旧行格式做采集解析、告警的规则会失效，升级前请盘点并调整。

| 旧格式 | 新格式 |
| --- | --- |
| `2026/12/18 17:47:00 E! failed to ...` | `time=... level=ERROR msg="failed to ..."` |
| `W! ...` | `level=WARN` |
| `I! ...` | `level=INFO` |
| `D! ...` | `level=DEBUG` |
| `F! ...`（随后退出） | `level=ERROR`，随后退出 |
| 无前缀 | 按语义归入四个级别之一 |
| 原先只在 `--debug` 下输出，任意前缀 | `level=DEBUG` |

其他变化：

- `--debug` 原先打开的调试内容，包括 http_response 的请求和响应、snmp_zabbix 报文追踪、心跳请求体，现在 `level = "debug"` 时对所有插件输出，生产环境开启前请评估日志量。http_response 的调试输出按以下规则脱敏：名称含 `auth`、`token`、`secret`、`passw`、`key`、`session`、`cookie`、`credential`、`signature` 的请求头和响应头（不区分大小写，含 `Authorization`、`Set-Cookie`、`X-Api-Key`）只记为 `<redacted>`；目标地址的 userinfo 和查询参数值记为 `xxxxx`；请求体只记录字节数。响应体仍会输出。
- 原先只在 `--debug` 下输出的日志改为 `DEBUG` 级别，原前缀为 `E!`、`W!`、`I!` 的也一样，例如“no instances for input”、x509_cert 的证书校验明细、procstat 的 md5 失败。`level = "debug"` 时同样输出，不再需要 `--inputs` 中包含 `heartbeat`、`logs-agent` 或 `prometheus`。日志采集不再逐条输出采集到的日志内容和 Kafka 发送计数，避免采集 categraf 自身日志时循环写出。
- 日志行解析失败改为 `WARN`，每个采集文件或连接每分钟最多一条，带来源 `source`、自上一条记录以来的失败行数 `failed` 和错误原因，不含日志原文。
- `/api/push/opentsdb` 和 `/api/push/openfalcon` 丢弃样本时按 `WARN` 写出丢弃条数和首个错误，请求体按 `DEBUG` 写出。
- 依赖库通过标准库 `log` 输出的内容没有级别，按当前 `level` 写出，最低为 `INFO`，因此 `level` 为 `warn` 或 `error` 时也不会被过滤。例如 `net/http` 捕获的 panic，在 `level = "error"` 时记为 `ERROR`。
- 配置重载审计日志改为 `msg="config reload"`，`source`、`result`、`reason`、`changed`、`deferred`、`degraded` 为独立字段。按 `level=ERROR msg="config reload"` 过滤可找到失败的重载。成功的审计行为 `INFO`，`level` 为 `warn` 或 `error` 时不写出，请用 `categraf_config_reload_success_total` 指标确认，见 [重载主配置](config-reload.md)。
- `cloudwatch` 的 `debug_mode` 追踪在进程级别为 `debug` 时开启，按 `DEBUG` 写出。`snmp_zabbix` 的 SNMP 报文追踪和 `modbus` 的连接追踪按 `DEBUG` 写出，重载切换级别后对已有连接立即生效。`modbus` 的 `debug_connection` 不再起作用。
