//go:build !no_logs

package kafka

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"flashcat.cloud/categraf/pkg/kafkax"

	"github.com/IBM/sarama"
	json "github.com/mailru/easyjson"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/backoff"
	"flashcat.cloud/categraf/pkg/logx"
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
	return NewDestinationFromConfig(coreconfig.Config.Load().Logs, endpoint, contentType, destinationsContext, timeout, maxConcurrentBackgroundSends)
}

// NewDestinationFromConfig takes a per-output snapshot. In particular a named
// broker must never pick up main's SASL credentials or TLS client identity.
func NewDestinationFromConfig(logs coreconfig.Logs, endpoint logsconfig.Endpoint, contentType string, destinationsContext *client.DestinationsContext, timeout time.Duration, maxConcurrentBackgroundSends int) (*Destination, error) {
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
		if logs.BatchConcurrence > 0 {
			logs.ChannelBufferSize = max(256, logs.BatchMaxSize, logs.ChanSize)
			logs.Net.MaxOpenRequests = logs.BatchConcurrence
			logs.Producer.RequiredAcks = sarama.WaitForAll
		}
	}
	if logs.UseCompression {
		switch logs.CompressionCodec {
		case "gzip":
			logs.Producer.Compression = sarama.CompressionGZIP
		case "snappy":
			logs.Producer.Compression = sarama.CompressionSnappy
		case "lz4":
			logs.Producer.Compression = sarama.CompressionLZ4
		case "zstd":
			logs.Producer.Compression = sarama.CompressionZSTD
		default:
			logs.Producer.Compression = sarama.CompressionNone
		}
		logs.Producer.CompressionLevel = logs.CompressionLevel
	}

	if logs.BatchConcurrence > 0 {
		typ = AsyncProducer
	}
	logx.Debugf("producer type: %v %v %v", typ, logs.ChannelBufferSize, logs.Net.MaxOpenRequests)
	logs.Producer.Timeout = timeout

	if logs.SendWithTLS && logs.SendType == "kafka" {
		logs.Net.TLS.Enable = true
		logs.UseTLS = true
		var err error
		logs.Net.TLS.Config, err = logs.TLSConfig()
		if err != nil {
			return nil, fmt.Errorf("kafka TLS config: %w", err)
		}
	}
	if logs.SaslEnable {
		logs.Net.SASL.Enable = true
		logs.Net.SASL.User = logs.SaslUser
		logs.Net.SASL.Password = logs.SaslPassword
		logs.Net.SASL.Mechanism = sarama.SASLMechanism(logs.SaslMechanism)
		logs.Net.SASL.Version = logs.SaslVersion
		logs.Net.SASL.Handshake = logs.SaslHandshake
		logs.Net.SASL.AuthIdentity = logs.SaslAuthIdentity

		if logs.Net.SASL.Mechanism == sarama.SASLTypeSCRAMSHA256 {
			logs.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient {
				return &XDGSCRAMClient{HashGeneratorFcn: SHA256}
			}
		}
		if logs.Net.SASL.Mechanism == sarama.SASLTypeSCRAMSHA512 {
			logs.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &XDGSCRAMClient{HashGeneratorFcn: SHA512} }
		}
	}

	if len(logs.KafkaVersion) != 0 {
		for _, v := range sarama.SupportedVersions {
			if v.String() == logs.KafkaVersion {
				logs.Version = v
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

func (d *Destination) IsAsync() bool { _, ok := d.client.(*AsyncProducerWrapper); return ok }

func (d *Destination) Submit(sequence uint64, payload []byte) <-chan error {
	msg, err := d.prepare(payload)
	if err != nil {
		done := make(chan error, 1)
		done <- err
		return done
	}
	return d.client.(*AsyncProducerWrapper).enqueue(d.destinationsContext.Context(), sequence, msg)
}

func (d *Destination) prepare(payload []byte) (*sarama.ProducerMessage, error) {
	return d.prepareForTopic(payload, "")
}

func (d *Destination) prepareForTopic(payload []byte, expected string) (*sarama.ProducerMessage, error) {
	encodedPayload, err := d.contentEncoding.encode(payload)
	if err != nil {
		return nil, err
	}
	topic := d.topic
	data := &Data{}
	err = json.Unmarshal(payload, data)
	if err != nil {
		return nil, err
	}
	if expected != "" && (data.Topic != expected || data.MsgKey == "") {
		return nil, errors.New("unexpected Kafka spool metadata")
	}
	if data.Topic != "" {
		topic = data.Topic
	}
	// The JSON encoder supplies a per-source key. Legacy payloads must
	// never expose transport credentials as Kafka record keys.
	msgKey := data.MsgKey
	if msgKey == "" {
		msgKey = topic
	}
	return NewBuilder().WithMessage(msgKey, encodedPayload).WithTopic(topic).build()
}

func (d *Destination) unconditionalSend(payload []byte) (err error) {
	ctx := d.destinationsContext.Context()

	msg, err := d.prepare(payload)
	if err != nil {
		return err
	}
	if p, ok := d.client.(*AsyncProducerWrapper); ok {
		select {
		case err = <-p.enqueue(ctx, 0, msg):
		case <-ctx.Done():
			return ctx.Err()
		}
	} else {
		err = deliveryError(d.client.Send(msg))
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Classify both sync returns and asynchronous receipts before the sender
// decides whether to retry. Permanent refusals block the ordered commit head.
func deliveryError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	var code sarama.KError
	if errors.As(err, &code) {
		switch code {
		case sarama.ErrTopicAuthorizationFailed, sarama.ErrClusterAuthorizationFailed,
			sarama.ErrSASLAuthenticationFailed, sarama.ErrInvalidTopic,
			sarama.ErrMessageSizeTooLarge, sarama.ErrMessageSetSizeTooLarge,
			sarama.ErrInvalidMessageSize, sarama.ErrInvalidRequiredAcks,
			sarama.ErrInvalidRecord, sarama.ErrUnsupportedForMessageFormat:
			return err
		}
	}
	return client.NewRetryableError(err)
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

// Replay waits for every record of one durable destination. Check the
// actual Kafka topic after decoding, before submitting any record. The
// final payload and key are never re-encoded with the new configuration.
func (d *Destination) Replay(ctx context.Context, topic string, records [][]byte) error {
	producer, ok := d.client.(*AsyncProducerWrapper)
	if !ok || len(records) == 0 || topic == "" {
		return errors.New("invalid Kafka replay")
	}
	requests := make([]*sarama.ProducerMessage, len(records))
	for i, record := range records {
		msg, err := d.prepareForTopic(record, topic)
		if err != nil {
			return errors.New("unexpected Kafka spool payload")
		}
		requests[i] = msg
	}
	receipts := make([]<-chan error, len(records))
	for i, msg := range requests {
		if err := ctx.Err(); err != nil {
			return err
		}
		receipts[i] = producer.enqueue(ctx, uint64(i), msg)
	}
	var failure error
	for _, done := range receipts {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err, ok := <-done:
			if !ok {
				return errors.New("missing Kafka spool receipt")
			}
			if err != nil && (failure == nil || !client.IsRetryable(err)) {
				failure = err
			}
		}
	}
	return failure
}
