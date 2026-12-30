//go:build !no_logs

package config

import (
	"fmt"
	"math"
	"time"

	"github.com/IBM/sarama"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/processor/pipeline"
	"flashcat.cloud/categraf/pkg/tls"
)

const (
	Docker                  = "docker"
	Kubernetes              = "kubernetes"
	DefaultFileCloseTimeout = 60

	defaultPodExpirationDuration = 15 * time.Minute
)

type (
	Logs struct {
		Spool                 pipeline.Spec                `toml:"spool" yaml:"spool" json:"spool,omitempty"`
		Outputs               map[string]pipeline.Spec     `toml:"outputs" yaml:"outputs" json:"outputs,omitempty"`
		Fragments             map[string]pipeline.Spec     `toml:"fragments" yaml:"fragments" json:"fragments,omitempty"`
		Pipelines             map[string]pipeline.Spec     `toml:"pipelines" yaml:"pipelines" json:"pipelines,omitempty"`
		APIKey                string                       `json:"api_key" toml:"api_key" yaml:"api_key"`
		Enable                bool                         `json:"enable" toml:"enable" yaml:"enable"`
		SendTo                string                       `json:"send_to" toml:"send_to" yaml:"send_to"`
		SendType              string                       `json:"send_type" toml:"send_type" yaml:"send_type"`
		UseCompression        bool                         `json:"use_compression" toml:"use_compression" yaml:"use_compression"`
		CompressionLevel      int                          `json:"compression_level" toml:"compression_level" yaml:"compression_level"`
		SendWithTLS           bool                         `json:"send_with_tls" toml:"send_with_tls" yaml:"send_with_tls"`
		BatchWait             int                          `json:"batch_wait" toml:"batch_wait" yaml:"batch_wait"`
		RunPath               string                       `json:"run_path" toml:"run_path" yaml:"run_path"`
		OpenFilesLimit        int                          `json:"open_files_limit" toml:"open_files_limit" yaml:"open_files_limit"`
		MaxTraverseLimit      int                          `json:"max_traverse_limit" toml:"max_traverse_limit" yaml:"max_traverse_limit"`
		MaxDepthLimit         int                          `json:"max_depth_limit" toml:"max_depth_limit" yaml:"max_depth_limit"`
		ScanPeriod            int                          `json:"scan_period" toml:"scan_period" yaml:"scan_period"`
		FrameSize             int                          `json:"frame_size" toml:"frame_size" yaml:"frame_size"`
		CollectContainerAll   bool                         `json:"collect_container_all" toml:"collect_container_all" yaml:"collect_container_all"`
		ContainerInclude      []string                     `json:"container_include" toml:"container_include" yaml:"container_include"`
		ContainerExclude      []string                     `json:"container_exclude" toml:"container_exclude" yaml:"container_exclude"`
		GlobalProcessingRules []*logsconfig.ProcessingRule `json:"processing_rules" toml:"processing_rules" yaml:"processing_rules"`
		Items                 []*logsconfig.LogsConfig     `json:"items" toml:"items" yaml:"items"`
		Tags                  []string                     `json:"tags" toml:"tags" yaml:"tags"`
		Accuracy              string                       `toml:"accuracy" yaml:"accuracy" json:"accuracy"`
		KafkaConfig           `yaml:",inline"`
		KubeConfig            `yaml:",inline"`

		ChanSize            int `toml:"chan_size" yaml:"chan_size" json:"chan_size"`
		Pipeline            int `toml:"pipeline" yaml:"pipeline" json:"pipeline"`
		BatchMaxSize        int `toml:"batch_max_size" yaml:"batch_max_size" json:"batch_max_size"`
		BatchMaxContentSize int `toml:"batch_max_content_size" yaml:"batch_max_content_size" json:"batch_max_content_size"`
		BatchConcurrence    int `toml:"batch_max_concurrence" yaml:"batch_max_concurrence" json:"batch_max_concurrence"`
		ProducerTimeout     int `toml:"producer_timeout" yaml:"producer_timeout" json:"producer_timeout"`
		FileCloseTimeout    int `json:"file_close_timeout" toml:"file_close_timeout" yaml:"file_close_timeout"`

		EnableCollectContainer bool `json:"enable_collect_container" toml:"enable_collect_container" yaml:"enable_collect_container"`
	}
	KafkaConfig struct {
		Topic   string   `json:"topic" toml:"topic" yaml:"topic"`
		Brokers []string `json:"brokers" toml:"brokers" yaml:"brokers"`
		*sarama.Config

		CompressionCodec string `json:"compression_codec" toml:"compression_codec" yaml:"compression_codec"`

		KafkaVersion     string `toml:"kafka_version" yaml:"kafka_version"`
		SaslEnable       bool   `toml:"sasl_enable" yaml:"sasl_enable"`
		SaslMechanism    string `toml:"sasl_mechanism" yaml:"sasl_mechanism"`
		SaslVersion      int16  `toml:"sasl_version" yaml:"sasl_version"`
		SaslHandshake    bool   `toml:"sasl_handshake" yaml:"sasl_handshake"`
		SaslUser         string `toml:"sasl_user" yaml:"sasl_user"`
		SaslPassword     string `toml:"sasl_password" yaml:"sasl_password"`
		SaslAuthIdentity string `toml:"sasl_auth_identity" yaml:"sasl_auth_identity"`

		CertificateAuth []string `toml:"certificate_authorities" yaml:"certificate_authorities"`
		tls.ClientConfig
		PartitionStrategy string `toml:"partition_strategy" yaml:"partition_strategy"`
	}
	KubeConfig struct {
		KubeletHTTPPort  int    `json:"kubernetes_http_kubelet_port" toml:"kubernetes_http_kubelet_port" yaml:"kubernetes_http_kubelet_port"`
		KubeletHTTPSPort int    `json:"kubernetes_https_kubelet_port" toml:"kubernetes_https_kubelet_port" yaml:"kubernetes_https_kubelet_port"`
		KubeletTokenPath string `json:"kubelet_auth_token_path" toml:"kubelet_auth_token_path" yaml:"kubelet_auth_token_path"`
		KubeletCAPath    string `json:"kubelet_client_ca" toml:"kubelet_client_ca" yaml:"kubelet_client_ca"`
		// PodExpirationDuration is in seconds: 0 means the default, a negative value disables expiration.
		PodExpirationDuration int `json:"kubernetes_pod_expiration_duration" toml:"kubernetes_pod_expiration_duration" yaml:"kubernetes_pod_expiration_duration"`
	}
)

// NewLogSourceWithGlobalTags captures the global tags for a configured or discovered source.
func NewLogSourceWithGlobalTags(name string, cfg *logsconfig.LogsConfig) *logsconfig.LogSource {
	source := logsconfig.NewLogSource(name, cfg)
	if c := Config.Load(); c != nil {
		source.SetGlobalTags(c.Logs.Tags)
	}
	return source
}

func GetLogRunPath() string {
	c := Config.Load()
	if len(c.Logs.RunPath) == 0 {
		return "/opt/categraf/run"
	}
	return c.Logs.RunPath
}

func GetLogReadTimeout() int {
	return 30
}

func OpenLogsLimit() int {
	c := Config.Load()
	if c.Logs.OpenFilesLimit == 0 {
		return 100
	}
	return c.Logs.OpenFilesLimit
}

func MaxTraverseLimit() int {
	c := Config.Load()
	if c.Logs.MaxTraverseLimit <= 0 {
		return 100000
	}
	return c.Logs.MaxTraverseLimit
}

func MaxDepthLimit() int {
	c := Config.Load()
	if c.Logs.MaxDepthLimit <= 0 {
		return 15
	}
	return c.Logs.MaxDepthLimit
}

func FileScanPeriod() int {
	c := Config.Load()
	if c.Logs.ScanPeriod == 0 {
		return 10
	}
	return c.Logs.ScanPeriod
}

// CompilePipelines is shared by live ingestion and the offline preview.
// Invalid outputs only disable the named entries that depend on delivery.
func (l Logs) CompilePipelines(proto bool) *logsconfig.Pipelines {
	needed := l.Outputs != nil
	for _, spec := range l.Pipelines {
		if _, ok := spec["delivery"]; ok {
			needed = true
		}
	}
	var outputs *logsconfig.OutputRegistry
	var err error
	if needed {
		if l.SendType != "kafka" || proto || l.BatchConcurrence <= 0 || l.BatchMaxContentSize < 0 || l.BatchMaxContentSize > logsconfig.DeliveryBudget {
			err = fmt.Errorf("delivery requires async Kafka JSON and a record limit of at most 64 MiB")
		} else {
			outputs, err = logsconfig.NewOutputRegistry(l.Outputs, l.SendTo, l.Topic)
		}
	}
	return logsconfig.NewDeliveryPipelines(l.Pipelines, l.Fragments, l.SendType, proto, l.BatchMaxContentSize, outputs, err)
}

// Validate checks top-level logs configuration values when logs collection is enabled.
func (l *Logs) Validate() error {
	if l == nil || !l.Enable {
		return nil
	}
	if l.FileCloseTimeout < 0 {
		return fmt.Errorf("logs.file_close_timeout must be non-negative, got %d", l.FileCloseTimeout)
	}
	if int64(l.FileCloseTimeout) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("logs.file_close_timeout %d overflows duration", l.FileCloseTimeout)
	}
	if int64(l.PodExpirationDuration) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("logs.kubernetes_pod_expiration_duration %d overflows duration", l.PodExpirationDuration)
	}
	return nil
}

// FileCloseTimeout returns the grace duration before stopping tailers force-release blocked resources.
func FileCloseTimeout() time.Duration {
	c := Config.Load()
	if c == nil || c.Logs.FileCloseTimeout <= 0 {
		return time.Duration(DefaultFileCloseTimeout) * time.Second
	}
	return time.Duration(c.Logs.FileCloseTimeout) * time.Second
}

// PodExpirationDuration returns how long a terminated pod stays in the kubelet pod list.
// Zero means terminated pods never expire.
func PodExpirationDuration() time.Duration {
	c := Config.Load()
	switch {
	case c == nil || c.Logs.PodExpirationDuration == 0:
		return defaultPodExpirationDuration
	case c.Logs.PodExpirationDuration < 0:
		return 0
	}
	return time.Duration(c.Logs.PodExpirationDuration) * time.Second
}

func LogFrameSize() int {
	c := Config.Load()
	if c.Logs.FrameSize == 0 {
		return 9000
	}
	return c.Logs.FrameSize
}

func NumberOfPipelines() int {
	c := Config.Load()
	if c.Logs.Pipeline == 0 {
		return 4
	}
	return c.Logs.Pipeline
}

func ChanSize() int {
	c := Config.Load()
	if c.Logs.ChanSize == 0 {
		return 100
	}
	return c.Logs.ChanSize
}

func BatchMaxSize() int {
	l := Config.Load().Logs
	size := l.BatchMaxSize
	if size == 0 {
		size = 100
	}
	return max(size, l.ChanSize)
}

func BatchMaxContentSize() int {
	c := Config.Load()
	if c.Logs.BatchMaxContentSize == 0 {
		return 1000000
	}
	return c.Logs.BatchMaxContentSize
}

func BatchConcurrence() int {
	return Config.Load().Logs.BatchConcurrence
}

func ClientTimeout() int {
	c := Config.Load()
	if c.Logs.ProducerTimeout == 0 {
		return 10
	}
	return c.Logs.ProducerTimeout
}

func ValidatePodContainerID() bool {
	return false
}

func IsFeaturePresent(t string) bool {
	return false
}

func EnableCollectContainer() bool {
	c := Config.Load()
	if Version < "v0.3.58" {
		return c.Logs.CollectContainerAll
	}
	return c.Logs.EnableCollectContainer
}

func GetContainerCollectAll() bool {
	return Config.Load().Logs.CollectContainerAll
}

func GetContainerIncludeList() []string {
	c := Config.Load()
	if c.Logs.ContainerInclude == nil {
		return []string{}
	}
	return c.Logs.ContainerInclude
}

func GetContainerExcludeList() []string {
	c := Config.Load()
	if c.Logs.ContainerExclude == nil {
		return []string{}
	}
	return c.Logs.ContainerExclude
}

func (l Logs) Enabled() bool {
	return l.Enable && (len(l.Items) > 0 || l.EnableCollectContainer)
}

func (l *Logs) defaults() {
	if !l.Enable {
		return
	}
	if l.SendType == "kafka" && l.SendWithTLS {
		l.UseTLS = true
	}
	if l.RunPath == "" {
		l.RunPath = "/opt/categraf/run"
	}
	if l.OpenFilesLimit == 0 {
		l.OpenFilesLimit = 100
	}
	if l.ScanPeriod == 0 {
		l.ScanPeriod = 10
	}
	if l.FrameSize == 0 {
		l.FrameSize = 9000
	}
	if l.Pipeline == 0 {
		l.Pipeline = 4
	}
	if l.ChanSize == 0 {
		l.ChanSize = 100
	}
	if l.BatchMaxSize == 0 {
		l.BatchMaxSize = 100
	}
	l.BatchMaxSize = max(l.BatchMaxSize, l.ChanSize)
	if l.BatchMaxContentSize == 0 {
		l.BatchMaxContentSize = 1000000
	}
	if l.ProducerTimeout == 0 {
		l.ProducerTimeout = 10
	}
}
