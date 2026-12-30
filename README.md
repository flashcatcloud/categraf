<p align="center">
  <a href="https://github.com/flashcatcloud/categraf">
    <img src="doc/categraf.png" alt="categraf - one-stop telemetry collector" width="240" /></a>
</p>


<p align="center">
  <img src="https://img.shields.io/github/v/release/flashcatcloud/categraf"/>
  <img src="https://img.shields.io/docker/pulls/flashcatcloud/categraf"/>
  <img src="https://img.shields.io/github/stars/flashcatcloud/categraf"/>
  <img src="https://img.shields.io/github/forks/flashcatcloud/categraf"/><br/>
  <img src="https://img.shields.io/github/contributors-anon/flashcatcloud/categraf"/>
  <img src="https://img.shields.io/badge/license-MIT-blue"/>
  <a href="https://flashcat.cloud/"> <img src="https://img.shields.io/badge/Powered%20By-Flashcat-blueviolet"/> </a>
</p>

Categraf 是一款 All-in-One 的数据采集器，支持指标、日志采集；支持物理机、虚拟机、交换机、容器、K8s、多种中间件/数据库的数据采集，支持混合云架构、云原生架构、多云架构。同时，Categraf 期望不止提供采集能力，还附带提供仪表盘和告警规则，力求开箱即用。

[加入微信群](https://download.flashcat.cloud/ulric/wechat17-1.jpg)。如果二维码已过期，可以加我微信 picobyte 拉群，备注：“categraf 加群”。

## 特点

- 内置支持近百种采集插件，同时支持采集指标和日志，减少 agent 部署数量，降低维护成本
- 采用 PUSH 方式推送数据，对于网络策略要求较高的场景，可以减少对外部网络的依赖
- 采用 remote write 协议推送数据，支持将数据推送到 Nightingale、Prometheus、VictoriaMetrics 等后端
- 尽可能落地最佳实践，不需要采集的数据无需采集，针对可能会对时序库造成高基数的问题在采集侧做出处理

## 从采集到值班

Categraf 通过 Remote Write 将指标写入[夜莺](https://github.com/ccfos/nightingale)或兼容的时序后端。夜莺内置 Linux 等集成的仪表盘和告警规则，触发后可以把告警交给 Flashduty On-call，由当班人员认领，超时再按策略升级。

[用一条 CPU 告警跑通采集、触发、认领和恢复](https://n9e.io/zh/docs/notifications/flashduty?from=categraf-readme#categraf-example)。

## 更多文档

- [快速开始](https://flashcat.cloud/blog/monitor-agent-categraf-introduction/)
- [视频教程](https://mp.weixin.qq.com/s/T69kkBzToHVh31D87xsrIg)
- [软件下载](https://github.com/flashcatcloud/categraf/releases)

## 日志 ETL

开源版从 v0.5.31、企业版从 v0.5.59 开始支持日志 ETL。通过 [日志 ETL 快速入门](logs/README.md#日志-etl-快速入门) 试跑网关日志解析、脱敏和条件过滤。更多示例涵盖 Go RE2 Grok、按请求采样、Topic 路由、Kafka 多目的地投递和磁盘缓冲。上线前请核对[灰度与回滚清单](docs/issue-1562-log-acceptance.md#升级灰度与回滚)。

## 文件采集停止与轮转超时

`conf/logs.toml` 中的 `file_close_timeout` 单位为秒。**不配置、配置为 `0` 或 `60`，均使用 60 秒宽限时间**；升级到包含此修复的版本后，即使沿用旧配置也会生效，不会保留下游堵塞时无限等待的行为，`0` 也不表示关闭超时。

该参数属于 `[logs]`，对日志模块下所有文件采集项生效，不属于 `[[logs.items]]`；各文件共用时长、分别计时。

计时从文件采集器首次收到停止请求或进入轮转流程开始，例如扫描发现旧文件消失、采集配置移除或 Agent 停止；单纯 Kafka/HTTP 写入失败不会启动这个计时。轮转时旧文件可在宽限内继续读取，到期会取消阻塞交接和转发并清理文件句柄，未读或未交付的日志可能丢失；即使下游健康或已经恢复，积压未排空也有此风险。扫描发现与清理需要时间，不保证从文件删除起精确 60 秒关闭。

配置位置、示例及数据取舍见 [日志采集说明](logs/README.md) 和 [配置示例](conf/logs.toml)。

## 从源代码编译

```shell
# export GO111MODULE=on
# export GOPROXY=https://goproxy.cn

go build
tar zcvf categraf.tar.gz categraf conf
```


*Note: 对于mac os x 用户，请使用 gun-tar 工具打包*
```shell
brew install gnu-tar
gtar zcvf categraf.tar.gz categraf conf
```

*否则会出现以下报错：*

```F! failed to init config: failed to load configs of dir: ./conf err:toml: line 1: files cannot contain NULL bytes; probably using UTF-16; TOML files must be UTF-8```



## 运行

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


## 部署在K8s

Categraf 可以以 daemonset, deployment 或者 sidecar 的形式运行在K8s中。

edit k8s/daemonset.yaml, replace NSERVER_SERVICE_WITH_PORT with service ip:port of nserver in your cluster, replace CATEGRAF_NAMESPACE with namespace value, then run:

```shell
kubectl apply -n monitoring -f k8s/daemonset.yaml # collect metrics, metrics/cadvisor of node
kubectl apply -n monitoring -f k8s/sidecar.yaml # collect service metrics
kubectl apply -n monitoring -f k8s/deployment.yaml #collect apiserver coredns etc
```
Notice: k8s/sidecar.yaml is a demo, replace mock with your own image of service.

## 使用Categraf无缝代替Prometheus抓取数据
see detail [here](https://github.com/flashcatcloud/categraf/blob/main/prometheus/README.md)

## 插件

plugin list and document: [https://github.com/flashcatcloud/categraf/tree/main/inputs](https://github.com/flashcatcloud/categraf/tree/main/inputs) 


## 致谢

Categraf is developed on the basis of Telegraf, Exporters and the OpenTelemetry. Thanks to the great open source community.
