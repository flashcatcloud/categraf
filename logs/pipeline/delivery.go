//go:build !no_logs

package pipeline

import (
	"errors"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/client/kafka"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/sender"
	"flashcat.cloud/categraf/pkg/tls"
)

// Copy only shared producer tuning. Neither the caller's *sarama.Config
// nor its authentication settings can be reused across trust boundaries.
func outputConfig(l config.Logs, o logsconfig.KafkaOutput) config.Logs {
	return config.Logs{
		SendType: "kafka", SendTo: o.SendTo, SendWithTLS: o.SendWithTLS,
		BatchConcurrence: l.BatchConcurrence, BatchMaxSize: l.BatchMaxSize, ChanSize: l.ChanSize,
		UseCompression: l.UseCompression, CompressionLevel: l.CompressionLevel,
		KafkaConfig: config.KafkaConfig{
			KafkaVersion: l.KafkaVersion, CompressionCodec: l.CompressionCodec, PartitionStrategy: l.PartitionStrategy,
			SaslEnable: o.SaslEnable, SaslUser: o.SaslUser, SaslPassword: o.SaslPassword, SaslMechanism: o.SaslMechanism,
			SaslVersion: o.SaslVersion, SaslHandshake: o.SaslHandshake, SaslAuthIdentity: o.SaslAuthIdentity,
			ClientConfig: tls.ClientConfig{
				UseTLS: o.SendWithTLS, TLSCA: o.TLSCA, TLSCert: o.TLSCert, TLSKey: o.TLSKey,
				TLSKeyPwd: o.TLSKeyPwd, ServerName: o.ServerName,
			},
		},
	}
}

func outputEndpoint(main logsconfig.Endpoint, o logsconfig.KafkaOutput) logsconfig.Endpoint {
	return logsconfig.Endpoint{
		Addr: o.SendTo, UseSSL: o.SendWithTLS, BackoffBase: main.BackoffBase, BackoffMax: main.BackoffMax,
		BackoffFactor: main.BackoffFactor, RecoveryInterval: main.RecoveryInterval, RecoveryReset: main.RecoveryReset,
	}
}

func deliveryMask(m *message.Message) sender.OutputMask {
	if m.Origin == nil || m.Origin.LogSource == nil {
		return 0
	}
	return sender.OutputMask(m.Origin.LogSource.Pipeline.DeliveryMask(m.TargetTopic, m.DLQ != nil))
}

// NewDeliveryPipeline owns an independent set of producers, including main.
// A blocked archive must not stall sources using the ordinary sender pool.
func NewDeliveryPipeline(out chan *message.Message, rules []*logsconfig.ProcessingRule, ep *logsconfig.Endpoints, ctx *client.DestinationsContext, diag diagnostic.MessageReceiver, l config.Logs, registry *logsconfig.OutputRegistry) (*Pipeline, error) {
	if registry == nil || ep.Type != "kafka" || ep.UseProto || len(ep.Additionals) != 0 || ep.BatchMaxContentSize <= 0 || ep.BatchMaxContentSize > logsconfig.DeliveryBudget || l.BatchConcurrence <= 0 {
		return nil, errors.New("invalid Kafka delivery endpoints or limits")
	}
	timeout := time.Duration(l.ProducerTimeout) * time.Second
	main, err := kafka.NewDestinationFromConfig(l, ep.Main, kafka.JSONContentType, ctx, timeout, 0)
	if err != nil {
		return nil, errors.New("cannot initialize main Kafka delivery producer")
	}
	destinations := client.NewDestinations(main, nil)
	outputs := []sender.AsyncOutput{main}
	for _, o := range registry.Additional {
		endpoint := outputEndpoint(ep.Main, o)
		d, err := kafka.NewDestinationFromConfig(outputConfig(l, o), endpoint, kafka.JSONContentType, ctx, timeout, 0)
		if err != nil {
			destinations.Close()
			return nil, errors.New("cannot initialize additional Kafka delivery producer")
		}
		destinations.Additionals = append(destinations.Additionals, d)
		outputs = append(outputs, d)
	}
	window := min(256, logsconfig.DeliveryBudget/ep.BatchMaxContentSize)
	strategy, err := sender.NewMultiOutputStrategy(window, ep.BatchMaxContentSize, outputs, deliveryMask, ctx.Context().Done())
	if err != nil {
		destinations.Close()
		return nil, err
	}
	in, encoded := make(chan *message.Message, l.ChanSize), make(chan *message.Message, l.ChanSize)
	return &Pipeline{
		InputChan: in,
		processor: processor.New(in, encoded, rules, processor.NewJSONEncoder(l), diag),
		sender:    sender.NewSender(encoded, out, destinations, strategy),
	}, nil
}
