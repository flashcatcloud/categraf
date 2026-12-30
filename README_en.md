## Categraf

<a href="https://github.com/flashcatcloud/categraf">
  <img src="https://cdn.jsdelivr.net/gh/flashcatcloud/categraf@main/doc/categraf.png" alt="categraf, one-stop telemetry collector" width="80" />
</a>

[![Powered By Flashcat](https://img.shields.io/badge/Powered%20By-Flashcat-blueviolet)](https://flashcat.cloud/)
[![Release](https://img.shields.io/github/v/release/flashcatcloud/categraf)](https://github.com/flashcatcloud/categraf/releases/latest)
[![Docker pulls](https://img.shields.io/docker/pulls/flashcatcloud/categraf)](https://hub.docker.com/r/flashcatcloud/categraf/)
[![Starts](https://img.shields.io/github/stars/flashcatcloud/categraf)](https://github.com/flashcatcloud/categraf/stargazers)
[![Forks](https://img.shields.io/github/forks/flashcatcloud/categraf)](https://github.com/flashcatcloud/categraf/fork)
[![Contributors](https://img.shields.io/github/contributors-anon/flashcatcloud/categraf)](https://github.com/flashcatcloud/categraf/graphs/contributors)
[!["License"](https://img.shields.io/badge/license-MIT-blue)](https://github.com/flashcatcloud/categraf/blob/main/LICENSE)

Categraf is one-stop telemetry collector for Nightingale / Prometheus / M3DB / VictoriaMetrics / Thanos / Influxdb / TDengine.

## From collection to on-call

Categraf writes metrics to [Nightingale](https://github.com/ccfos/nightingale) or a compatible time-series backend via Prometheus Remote Write. Nightingale evaluates alert rules and can send events to Flashduty On-call for scheduling, acknowledgment and escalation.

[Send a CPU test alert from Categraf through Nightingale to Flashduty](https://n9e.io/docs/notifications/flashduty?from=categraf-readme#categraf-example).

## Links

- [QuickStart](https://flashcat.cloud/blog/monitor-agent-categraf-introduction/)
- [Video tutorial](https://mp.weixin.qq.com/s/T69kkBzToHVh31D87xsrIg)
- [FAQ](https://www.gitlink.org.cn/flashcat/categraf/wiki/FAQ)
- [Github Releases](https://github.com/flashcatcloud/categraf/releases)

## Log ETL

Log ETL is available starting with v0.5.31 in the open source edition and v0.5.59 in Enterprise. The [quick start (Chinese)](logs/README.md#日志-etl-快速入门) shows how to parse JSON, mask fields and filter health checks offline. See the [rollout and rollback checklist (Chinese)](docs/issue-1562-log-acceptance.md#升级灰度与回滚) before enabling Kafka replication or disk buffering.

## File collection stop and rotation timeout

`file_close_timeout` in `conf/logs.toml` is measured in seconds. **Omitting it, setting it to `0`, or setting it to `60` each selects a 60-second grace period.** After upgrading to a version containing this fix, existing configurations also use this default; omission does not preserve indefinite waiting under backpressure, and `0` does not disable the timeout.

This is a `[logs]` setting shared by all file collection items, not a `[[logs.items]]` setting. Each file tailer has its own timer.

The timer starts when a file tailer first receives a stop request or enters rotation, for example after a scan detects a missing file, a source is removed, or the Agent stops. Kafka/HTTP write failures alone do not start it. Rotation allows continued reads from the old file during the grace period. On expiry, blocked handoffs and forwarding are cancelled so file cleanup can proceed; unread or undelivered logs may be lost, even if downstream is healthy or has recovered. Scan detection and cleanup add latency, so this is not a promise to close the file exactly 60 seconds after deletion.

See the [log collection guide (Chinese)](logs/README.md) and [configuration example](conf/logs.toml) for placement, examples and limitations.

## Build

```shell
# export GO111MODULE=on
# export GOPROXY=https://goproxy.cn
go build
```

## Pack

```shell
tar zcvf categraf.tar.gz categraf conf
```

for mac user, use gnu-tar instead

use system tar tool will cause err ` F! failed to init config: failed to load configs of dir: ./conf err:toml: line 1: files cannot contain NULL bytes; probably using UTF-16; TOML files must be UTF-8`

```shell
brew install gnu-tar
gtar zcvf categraf.tar.gz categraf conf
```

## Run

```shell
# test mode: just print metrics to stdout
./categraf --test

# test system and mem plugins
./categraf --test --inputs system:mem

# print usage message
./categraf --help

# run
./categraf

# run with specified config directory
./categraf --configs /path/to/conf-directory

# only enable system and mem plugins
./categraf --inputs system:mem

# use nohup to start categraf
nohup ./categraf &> stdout.log &
```


## Deploy categraf as daemonset, deployment or sidecar

edit k8s/daemonset.yaml, replace NSERVER_SERVICE_WITH_PORT with service ip:port of nserver in your cluster, replace CATEGRAF_NAMESPACE with namespace value, then run:

```shell
kubectl apply -n monitoring -f k8s/daemonset.yaml # collect metrics, metrics/cadvisor of node
kubectl apply -n monitoring -f k8s/sidecar.yaml # collect service metrics
kubectl apply -n monitoring -f k8s/deployment.yaml #collect apiserver coredns etc
```
Notice: k8s/sidecar.yaml is a demo, replace mock with your own image of service.

## Scrape like prometheus
see detail [here](https://github.com/flashcatcloud/categraf/blob/main/prometheus/README.md)

## Plugin

plugin list and document: [https://github.com/flashcatcloud/categraf/tree/main/inputs](https://github.com/flashcatcloud/categraf/tree/main/inputs) 


## Thanks

Categraf is developed on the basis of Telegraf, Exporters and the OpenTelemetry. Thanks to the great open source community.


