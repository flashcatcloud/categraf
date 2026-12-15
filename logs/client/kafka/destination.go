//go:build !no_logs

package kafka

import (
	"context"
	"errors"
	"flashcat.cloud/categraf/pkg/kafkax"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/IBM/sarama"
	json "github.com/mailru/easyjson"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/backoff"
)

// ContentType options,
const (
	TextContentType = "text/plain"
	JSONContentType = "application/json"
)

// Kafka errors.
var (
	errClient = errors.New("client error")
	errServer = errors.New("server error")
)

// Destination sends a payload over Kafka.
type Destination struct {
	topic   string
	brokers []string

	apiKey              string
	contentType         string
	contentEncoding     ContentEncoding
	client              Producer
	destinationsContext *client.DestinationsContext
	once                sync.Once
	payloadChan         chan []byte
	climit              chan struct{} // semaphore for limiting concurrent background sends
	backoff             backoff.Policy
	nbErrors            int
	blockedUntil        time.Time
	protocol            logsconfig.IntakeProtocol
	origin              logsconfig.IntakeOrigin
}

// NewDestination returns a new Destination.
// If `maxConcurrentBackgroundSends` > 0, then at most that many background payloads will be sent concurrently, else
// there is no concurrency and the background sending pipeline will block while sending each payload.
// TODO: add support for SOCKS5
func NewDestination(endpoint logsconfig.Endpoint, contentType string, destinationsContext *client.DestinationsContext, maxConcurrentBackgroundSends int) (*Destination, error) {
	return newDestination(endpoint, contentType, destinationsContext, time.Duration(coreconfig.ClientTimeout())*time.Second, maxConcurrentBackgroundSends)
}

func newDestination(endpoint logsconfig.Endpoint, contentType string, destinationsContext *client.DestinationsContext, timeout time.Duration, maxConcurrentBackgroundSends int) (*Destination, error) {
	if maxConcurrentBackgroundSends < 0 {
		maxConcurrentBackgroundSends = 0
	}

	policy := backoff.NewPolicy(
		endpoint.BackoffFactor,
		endpoint.BackoffBase,
		endpoint.BackoffMax,
		endpoint.RecoveryInterval,
		endpoint.RecoveryReset,
	)
	typ := SyncProducer

	logs := coreconfig.Config.Load().Logs
	if logs.Config != nil {
		private := *logs.Config
		logs.Config = &private
	}
	if logs.Config == nil {
		logs.Config = sarama.NewConfig()
		// default
		logs.Producer.Partitioner = sarama.NewRandomPartitioner
		if logs.PartitionStrategy == "round_robin" {
			logs.Producer.Partitioner = sarama.NewRoundRobinPartitioner
		}
		if logs.PartitionStrategy == "random" {
			logs.Producer.Partitioner = sarama.NewRandomPartitioner
		}
		if logs.PartitionStrategy == "hash" {
			logs.Producer.Partitioner = sarama.NewHashPartitioner
		}
		logs.Producer.Return.Successes = true
		logs.Producer.Return.Errors = true
		if coreconfig.BatchConcurrence() > 0 {
			size := 256
			if coreconfig.BatchMaxSize() > 256 {
				size = coreconfig.BatchMaxSize()
			}
			logs.ChannelBufferSize = size
			logs.Net.MaxOpenRequests = coreconfig.BatchConcurrence()
			logs.Producer.RequiredAcks = sarama.WaitForAll
		}
	}
	if logs.UseCompression {
		switch logs.CompressionCodec {
		case "gzip":
			logs.Config.Producer.Compression = sarama.CompressionGZIP
		case "snappy":
			logs.Config.Producer.Compression = sarama.CompressionSnappy
		case "lz4":
			logs.Config.Producer.Compression = sarama.CompressionLZ4
		case "zstd":
			logs.Config.Producer.Compression = sarama.CompressionZSTD
		default:
			logs.Config.Producer.Compression = sarama.CompressionNone
		}
		logs.Producer.CompressionLevel = logs.CompressionLevel
	}

	if coreconfig.BatchConcurrence() > 0 {
		typ = AsyncProducer
	}
	if util.Debug() {
		log.Println("D! producer type:", typ, logs.ChannelBufferSize, logs.Net.MaxOpenRequests)
	}
	logs.Config.Producer.Timeout = timeout

	if logs.SendWithTLS && logs.SendType == "kafka" {
		logs.Config.Net.TLS.Enable = true
		logs.UseTLS = true
		var err error
		logs.Net.TLS.Config, err = logs.KafkaConfig.ClientConfig.TLSConfig()
		if err != nil {
			return nil, fmt.Errorf("kafka TLS config: %w", err)
		}
	}
	if logs.SaslEnable {
		logs.Config.Net.SASL.Enable = true
		logs.Config.Net.SASL.User = logs.SaslUser
		logs.Config.Net.SASL.Password = logs.SaslPassword
		logs.Config.Net.SASL.Mechanism = sarama.SASLMechanism(logs.SaslMechanism)
		logs.Config.Net.SASL.Version = logs.SaslVersion
		logs.Config.Net.SASL.Handshake = logs.SaslHandshake
		logs.Config.Net.SASL.AuthIdentity = logs.SaslAuthIdentity

		if logs.Config.Net.SASL.Mechanism == sarama.SASLTypeSCRAMSHA256 {
			logs.Config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient {
				return &XDGSCRAMClient{HashGeneratorFcn: SHA256}
			}
		}
		if logs.Config.Net.SASL.Mechanism == sarama.SASLTypeSCRAMSHA512 {
			logs.Config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &XDGSCRAMClient{HashGeneratorFcn: SHA512} }
		}
	}

	if len(logs.KafkaVersion) != 0 {
		for _, v := range sarama.SupportedVersions {
			if v.String() == logs.KafkaVersion {
				logs.Config.Version = v
				break
			}
		}
	}
	brokers := strings.Split(endpoint.Addr, ",")
	producerConfig, brokers, err := kafkax.PrepareConfig(logs.Config, brokers, coreconfig.MustModuleFamily(coreconfig.ModuleLogsKafka))
	if err != nil {
		return nil, fmt.Errorf("kafka ip_family policy: %w", err)
	}
	c, err := New(typ, brokers, producerConfig)
	if err != nil {
		return nil, fmt.Errorf("kafka producer: %w", err)
	}

	d := &Destination{
		topic:               endpoint.Topic,
		brokers:             brokers,
		apiKey:              endpoint.APIKey,
		contentType:         contentType,
		contentEncoding:     buildContentEncoding(endpoint),
		client:              c,
		destinationsContext: destinationsContext,
		climit:              make(chan struct{}, maxConcurrentBackgroundSends),
		backoff:             policy,
		protocol:            endpoint.Protocol,
		origin:              endpoint.Origin,
	}
	return d, nil
}

func (d *Destination) Close() {
	d.client.Close()
}

func errorToTag(err error) string {
	if err == nil {
		return "none"
	} else if _, ok := err.(*client.RetryableError); ok {
		return "retryable"
	} else {
		return "non-retryable"
	}
}

// Send sends a payload over kafka,
// the error returned can be retryable and it is the responsibility of the callee to retry.
func (d *Destination) Send(payload []byte) error {
	if d.blockedUntil.After(time.Now()) {
		d.waitForBackoff()
	}

	err := d.unconditionalSend(payload)

	if _, ok := err.(*client.RetryableError); ok {
		d.nbErrors = d.backoff.IncError(d.nbErrors)
	} else {
		d.nbErrors = d.backoff.DecError(d.nbErrors)
	}

	d.blockedUntil = time.Now().Add(d.backoff.GetBackoffDuration(d.nbErrors))

	return err
}

func (d *Destination) unconditionalSend(payload []byte) (err error) {
	ctx := d.destinationsContext.Context()

	encodedPayload, err := d.contentEncoding.encode(payload)
	if err != nil {
		return err
	}
	topic := d.topic
	data := &Data{}
	err = json.Unmarshal(payload, data)
	if err != nil {
		log.Println("E! get topic from payload, ", err)
	}
	if data.Topic != "" {
		topic = data.Topic
	}
	msgKey := d.apiKey
	if data.MsgKey != "" {
		msgKey = data.MsgKey
	}
	err = NewBuilder().WithMessage(msgKey, encodedPayload).WithTopic(topic).Send(d.client)
	if err != nil {
		log.Printf("W! send message to kafka error %s, topic:%s", err, topic)
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		// most likely a network or a connect error, the callee should retry.
		return client.NewRetryableError(err)
	}
	return nil
}

// SendAsync sends a payload in background.
func (d *Destination) SendAsync(payload []byte) {
	d.once.Do(func() {
		payloadChan := make(chan []byte, coreconfig.ChanSize())
		d.sendInBackground(payloadChan)
		d.payloadChan = payloadChan
	})
	d.payloadChan <- payload
}

// sendInBackground sends all payloads from payloadChan in background.
func (d *Destination) sendInBackground(payloadChan chan []byte) {
	ctx := d.destinationsContext.Context()
	go func() {
		for {
			select {
			case payload := <-payloadChan:
				// if the channel is non-buffered then there is no concurrency and we block on sending each payload
				if cap(d.climit) == 0 {
					d.unconditionalSend(payload) //nolint:errcheck
					break
				}
				d.climit <- struct{}{}
				util.SafeGo("logs/kafka/asyncSend", func() {
					defer func() { <-d.climit }()
					d.unconditionalSend(payload) //nolint:errcheck
				}, nil)
			case <-ctx.Done():
				return
			}
		}
	}()
}

func buildContentEncoding(endpoint logsconfig.Endpoint) ContentEncoding {
	return IdentityContentType
}

func (d *Destination) waitForBackoff() {
	ctx, cancel := context.WithDeadline(d.destinationsContext.Context(), d.blockedUntil)
	defer cancel()
	<-ctx.Done()
}
