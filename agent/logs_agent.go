//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"flashcat.cloud/categraf/logs/auditor"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/input/container"
	"flashcat.cloud/categraf/logs/input/file"
	"flashcat.cloud/categraf/logs/input/journald"
	"flashcat.cloud/categraf/logs/input/kubernetes"
	"flashcat.cloud/categraf/logs/input/listener"
	"flashcat.cloud/categraf/logs/pipeline"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/restart"
	"flashcat.cloud/categraf/logs/status"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	logService "flashcat.cloud/categraf/logs/service"
	"flashcat.cloud/categraf/pkg/logx"
)

const logsBuilt = true

const (
	intakeTrackType         = "logs"
	AgentJSONIntakeProtocol = "agent-json"
	invalidProcessingRules  = "invalid_global_processing_rules"
)

// LogsAgent represents the data pipeline that collects, decodes,
// processes and sends logs to the backend
// + ------------------------------------------------------ +
// |                                                        |
// | Collector -> Decoder -> Processor -> Sender -> Auditor |
// |                                                        |
// + ------------------------------------------------------ +
type LogsAgent struct {
	chains              *logsconfig.Pipelines
	delivery            *pipeline.Pipeline
	deliveryUnavailable bool
	spoolBlocked        bool
	spoolOnly           bool
	previous, active    map[string]*logsconfig.LogSource
	sources             *logsconfig.LogSources
	services            *logService.Services
	processingRules     []*logsconfig.ProcessingRule
	endpoints           *logsconfig.Endpoints

	auditor                   *auditor.RegistryAuditor
	files                     *file.Scanner
	reloading                 bool
	stopDone                  chan struct{}
	resumePending             bool
	stopScan                  context.CancelFunc
	destinationsCtx           *client.DestinationsContext
	pipelineProvider          pipeline.Provider
	inputs                    []restart.Restartable
	diagnosticMessageReceiver *diagnostic.BufferedMessageReceiver
}

// NewLogsAgent returns a new Logs LogsAgent
func NewLogsAgent() AgentModule {
	if c := coreconfig.Config.Load(); c == nil || !c.Logs.Enabled() {
		return nil
	}

	endpoints, err := BuildEndpoints(intakeTrackType, AgentJSONIntakeProtocol, logsconfig.DefaultIntakeOrigin)
	if err != nil {
		message := fmt.Sprintf("Invalid endpoints: %v", err)
		status.AddGlobalError("invalid endpoints", message)
		logx.Error(message)
		return nil
	}
	processingRules, err := GlobalProcessingRules()
	if err != nil {
		message := fmt.Sprintf("Invalid processing rules: %v", err)
		status.AddGlobalError(invalidProcessingRules, message)
		logx.Error(message)
		return nil
	}

	sources := logsconfig.NewLogSources()
	services := logService.NewServices()
	logx.Info("Starting logs-agent...")

	// setup the auditor
	// We pass the health handle to the auditor because it's the end of the pipeline and the most
	// critical part. Arguably it could also be plugged to the destination.
	auditorTTL := time.Duration(23) * time.Hour
	_, err = os.Stat(coreconfig.GetLogRunPath())
	if os.IsNotExist(err) {
		os.MkdirAll(coreconfig.GetLogRunPath(), 0755)
	}
	auditorIns := auditor.New(coreconfig.GetLogRunPath(), auditor.DefaultRegistryFilename, auditorTTL)

	auditor.RegisterCollector(auditorIns, func() []auditor.SourceMeta {
		srcs := sources.GetSources()
		meta := make([]auditor.SourceMeta, 0, len(srcs))
		for _, s := range srcs {
			if s.Config == nil {
				continue
			}
			sm := auditor.SourceMeta{
				ConfigPath: s.Config.Path,
				SourceType: s.Config.Type,
				Source:     s.Config.Source,
				Service:    s.Config.Service,
			}
			if expandedTags := s.Config.Tags; len(expandedTags) > 0 {
				sm.Tags = auditor.ParseTags(expandedTags)
			}
			meta = append(meta, sm)
		}
		return meta
	})

	destinationsCtx := client.NewDestinationsContext()
	diagnosticMessageReceiver := diagnostic.NewBufferedMessageReceiver()

	// setup the pipeline provider that provides pairs of processor and sender
	pipelineProvider := pipeline.NewProvider(coreconfig.NumberOfPipelines(), auditorIns, diagnosticMessageReceiver, processingRules, endpoints, destinationsCtx)

	logConfig := coreconfig.Config.Load().Logs
	chains := logConfig.CompilePipelines(endpoints.UseProto)
	// A deployment with only durable inputs must be able to start even
	// while the primary broker is offline. Mixed inputs still need the pool.
	spoolOnly := logConfig.Spool != nil && !coreconfig.EnableCollectContainer() && len(logConfig.Items) > 0
	if spoolOnly {
		for _, item := range logConfig.Items {
			if item == nil || item.Type != logsconfig.FileType {
				spoolOnly = false
				break
			}
			chain, err := chains.Bind(item)
			if err != nil || !chain.HasDelivery() {
				spoolOnly = false
				break
			}
		}
	}
	validatePodContainerID := coreconfig.ValidatePodContainerID()
	//
	containerLaunchables := []container.Launchable{
		{
			IsAvailable: kubernetes.IsAvailable,
			Launcher: func() restart.Restartable {
				return kubernetes.NewLauncher(sources, services, coreconfig.GetContainerCollectAll(), chains)
			},
		},
	}

	// setup the inputs
	files := file.NewScanner(sources, coreconfig.OpenLogsLimit(), coreconfig.MaxTraverseLimit(), coreconfig.MaxDepthLimit(), pipelineProvider, auditorIns,
		file.DefaultSleepDuration, validatePodContainerID, time.Duration(time.Duration(coreconfig.FileScanPeriod())*time.Second), coreconfig.FileCloseTimeout())
	inputs := []restart.Restartable{
		files,
		journald.NewLauncher(sources, pipelineProvider, auditorIns),
	}
	if coreconfig.EnableCollectContainer() {
		logx.Info("collect docker logs...")
		inputs = append(inputs, container.NewLauncher(containerLaunchables))
	}

	return &LogsAgent{
		spoolOnly:                 spoolOnly,
		chains:                    chains,
		sources:                   sources,
		services:                  services,
		processingRules:           processingRules,
		endpoints:                 endpoints,
		auditor:                   auditorIns,
		files:                     files,
		destinationsCtx:           destinationsCtx,
		pipelineProvider:          pipelineProvider,
		inputs:                    inputs,
		diagnosticMessageReceiver: diagnosticMessageReceiver,
	}
}

func (la *LogsAgent) Start() error {
	status.ProcessorErrors.Clear()
	la.active = make(map[string]*logsconfig.LogSource)
	if la.chains.OutputError != nil {
		reportPipelineError("outputs", la.chains.OutputError)
	}
	for name, err := range la.chains.Errors {
		reportPipelineError("pipeline."+name, err)
	}
	la.startInner()
	if !la.spoolOnly && !la.pipelineProvider.Ready() {
		return errors.New("no active log pipelines")
	}
	// Reserve TCP/UDP ports before any source starts reading. Keep the
	// sockets open until commit, avoiding a check-then-bind race.
	var pending []*logsconfig.LogSource
	var bound []restart.Restartable
	items := coreconfig.Config.Load().Logs.Items
	counts := make(map[string]int)
	processed := make(map[string]bool)
	for _, c := range items {
		if c == nil {
			continue
		}
		id := c.StableID()
		counts[id]++
		processed[id] = processed[id] || c.HasProcessors()
	}
	defer func() { la.previous = nil }()
	for _, item := range items {
		if item == nil {
			continue
		}
		if la.spoolBlocked && item.Type == logsconfig.FileType {
			la.files.PauseSource(item)
			continue
		}
		c := *item
		c.Tags = append([]string(nil), item.Tags...)
		c.ProcessingRules = cloneRules(item.ProcessingRules)
		source := coreconfig.NewLogSourceWithGlobalTags(c.Name, &c)
		id := c.StableID()
		if counts[id] > 1 && processed[id] {
			la.files.PauseSource(&c)
			reportPipelineError("item."+id, fmt.Errorf("duplicate source ID"))
			continue
		}
		if err := c.Validate(); err != nil {
			if c.HasProcessors() {
				la.files.PauseSource(&c)
				reportPipelineError("item."+id, err)
			} else {
				logx.Warnf("Invalid logs configuration: %v", err)
			}
			source.Status.Error(err)
			continue
		}
		if c.HasProcessors() {
			chain, err := la.chains.Bind(&c)
			if chain.HasDelivery() && la.delivery == nil {
				err = errors.New("async Kafka delivery unavailable")
			}
			if err != nil {
				source = la.chains.Fallback(&c, la.previous[id])
				if source == nil {
					la.files.PauseSource(&c)
					reportPipelineError("item."+id, fmt.Errorf("%w (paused)", err))
					continue
				}
				reportPipelineError("item."+id, fmt.Errorf("%w (using last valid snapshot)", err))
			} else {
				source.Pipeline = chain
			}
			la.active[id] = source
		}
		if c.Type != logsconfig.TCPType && c.Type != logsconfig.UDPType {
			pending = append(pending, source)
			continue
		}
		la.sources.AddSource(source)
		socket, err := listener.Bind(la.pipelineProvider, source, coreconfig.LogFrameSize())
		if err != nil {
			logx.Errorf("cannot bind %s log input on port %d: %v", c.Type, c.Port, err)
			source.Status.Error(err)
			if !la.reloading {
				// At process startup other inputs can still collect logs.
				continue
			}
			for _, opened := range bound {
				opened.Stop()
			}
			return err
		}
		bound = append(bound, socket)
	}

	la.inputs = append(la.inputs, bound...)
	for _, socket := range bound {
		socket.Start()
	}

	if coreconfig.EnableCollectContainer() {
		// collect container all
		logx.Debug("Adding ContainerCollectAll source to the Logs Agent")
		kubesource := coreconfig.NewLogSourceWithGlobalTags(logsconfig.ContainerCollectAll,
			&logsconfig.LogsConfig{
				Type:    coreconfig.Kubernetes,
				Service: "docker",
				Source:  "docker",
			})
		la.sources.AddSource(kubesource)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		la.stopScan = func() {
			cancel()
			<-done
		}
		go func() {
			defer close(done)
			kubernetes.NewScanner(la.services).Scan(ctx)
		}()
	}

	for _, source := range pending {
		la.sources.AddSource(source)
	}
	return nil
}

// Connect producers without starting readers, opening the registry or binding
// sockets. A failed connection must leave the running pipeline intact.
func (a *LogsAgent) connect() error {
	a.destinationsCtx.Start()
	a.auditor.PrepareChannels()
	if a.spoolOnly {
		return nil
	}
	a.pipelineProvider.Start()
	if !a.pipelineProvider.Ready() {
		return errors.New("no active log pipelines")
	}
	return nil
}

func (a *LogsAgent) discard() {
	auditor.UnregisterCollector(a.auditor)
	a.pipelineProvider.Stop()
	a.destinationsCtx.Stop()
}

func (a *LogsAgent) prepareSpool(logs coreconfig.Logs) error {
	if logs.Spool == nil {
		return pipeline.CheckSpoolDisabled(coreconfig.GetLogRunPath())
	}
	for _, item := range logs.Items {
		if item == nil {
			continue
		}
		if _, exists := logs.Pipelines[item.Pipeline]["delivery"]; !exists {
			continue
		}
		copyItem := *item
		copyItem.ProcessingRules = cloneRules(item.ProcessingRules)
		if copyItem.Validate() != nil {
			return errors.New("invalid file source for log spool")
		}
	}
	var err error
	a.delivery, err = pipeline.NewSpoolPipeline(a.auditor.Channel(), a.processingRules, a.endpoints, a.destinationsCtx, a.diagnosticMessageReceiver, logs, a.chains)
	return err
}

func (a *LogsAgent) startInner() {
	if a.destinationsCtx.Context() == nil {
		a.destinationsCtx.Start()
	}
	a.auditor.Start()
	if !a.spoolOnly && !a.pipelineProvider.Ready() {
		a.pipelineProvider.Start()
	}
	// Activate the separate sender only after the old generation has
	// stopped. A named output failure pauses affected sources, without
	// rolling them back to revoked credentials or stopping ordinary files.
	logs := coreconfig.Config.Load().Logs
	if a.spoolOnly || a.pipelineProvider.Ready() {
		if err := a.prepareSpool(logs); err != nil {
			// A former source may have lost its delivery table. It must not
			// advance the registry through the ordinary sender.
			a.spoolBlocked = true
			a.deliveryUnavailable = true
			reportPipelineError("spool", err)
		}
	}
	if a.pipelineProvider.Ready() && !a.spoolBlocked && logs.Spool == nil && a.chains.Outputs != nil {
		for _, c := range logs.Items {
			if c == nil || c.Pipeline == "" {
				continue
			}
			chain, err := a.chains.Bind(c)
			if err != nil || !chain.HasDelivery() {
				continue
			}
			a.delivery, err = pipeline.NewDeliveryPipeline(a.auditor.Channel(), a.processingRules, a.endpoints, a.destinationsCtx, a.diagnosticMessageReceiver, logs, a.chains.Outputs)
			if err != nil {
				a.deliveryUnavailable = true
				reportPipelineError("outputs", err)
			}
			break
		}
	}
	if a.delivery != nil {
		a.files.SetDeliveryChannel(a.delivery.InputChan)
		a.delivery.Start()
	}
	starter := restart.NewStarter(a.diagnosticMessageReceiver)
	for _, input := range a.inputs {
		starter.Add(input)
	}
	starter.Start()
}

// Flush flushes synchronously the pipelines managed by the Logs LogsAgent.
func (a *LogsAgent) Flush(ctx context.Context) {
	a.pipelineProvider.Flush(ctx)
	if a.delivery != nil {
		a.delivery.Flush(ctx)
	}
}

// An operator can restore a broker or ACL without changing the file.
// Rebuild only failed delivery generations on an unchanged reload.
func (a *LogsAgent) retryDelivery() bool {
	return a.deliveryUnavailable || a.delivery != nil && a.delivery.Failed()
}

func (a *LogsAgent) stopping() bool { return a.stopDone != nil }

// A timed-out stop can finish after rollback. Resume only the committed
// log configuration, never apply new edits on disk without a trigger.
// Both the registration and the recovery run under agent.mu.
func (a *LogsAgent) resumeAfterStop(agent *Agent) {
	if a.resumePending || !agent.running {
		return
	}
	a.resumePending = true
	go func(done <-chan struct{}) {
		select {
		case <-agent.shutdown:
			return
		case <-done:
		}
		agent.mu.Lock()
		defer agent.mu.Unlock()
		if !agent.running || agent.agents[logsModule] != a || a.stopDone != done {
			return
		}
		current := coreconfig.Config.Load()
		defer func() { agent.stoppedLogs = nil }()
		if err := agent.reconcileModule(logsModule, modules[logsModule], current, preparedMetrics{}); err != nil {
			logx.Error("log pipeline recovery failed after stop")
			return
		}
		agent.applied[logsModule] = current
		logx.Info("log pipeline recovered after stop")
	}(a.stopDone)
}

// Stop stops all the elements of the data pipeline in order.
func (a *LogsAgent) Stop() error {
	if a.stopping() {
		select {
		case <-a.stopDone:
			return nil
		default:
			return errors.New("log pipeline still stopping")
		}
	}
	// A failed sender must drain before we wait for tailers and processors.
	a.pipelineProvider.BeginShutdown()
	if a.delivery != nil {
		a.delivery.BeginShutdown()
	}
	if a.stopScan != nil {
		a.stopScan()
	}
	auditor.UnregisterCollector(a.auditor)
	inputs := restart.NewParallelStopper()
	for _, input := range a.inputs {
		inputs.Add(input)
	}
	providers := restart.NewParallelStopper()
	providers.Add(a.pipelineProvider)
	if a.delivery != nil {
		providers.Add(a.delivery)
	}
	stopper := restart.NewSerialStopper(
		inputs,
		providers,
		a.auditor,
		a.destinationsCtx,
		a.diagnosticMessageReceiver,
	)

	// This will try to stop everything in order, including the potentially blocking
	// parts like the sender. After StopTimeout it will just stop the last part of the
	// pipeline, disconnecting it from the auditor, to make sure that the pipeline is
	// flushed before stopping.
	// TODO: Add this feature in the stopper.
	c := make(chan struct{})
	a.stopDone = c
	go func() {
		stopper.Stop()
		close(c)
	}()
	timeout := time.Duration(30) * time.Second
	select {
	case <-c:
	case <-time.After(timeout):
		logx.Info("Timed out when stopping logs-agent, forcing it to stop now")
		// We force all destinations to read/flush all the messages they get without
		// trying to write to the network.
		a.destinationsCtx.Stop()
		// Wait again for the stopper to complete.
		// In some situation, the stopper unfortunately never succeed to complete,
		// we've already reached the grace period, give it some more seconds and
		// then force quit.
		timeout := time.NewTimer(5 * time.Second)
		select {
		case <-c:
		case <-timeout.C:
			return errors.New("timed out waiting for log pipeline to stop")
		}
	}
	return nil
}

// GlobalProcessingRules returns the global processing rules to apply to all logs.
func GlobalProcessingRules() ([]*logsconfig.ProcessingRule, error) {
	return compileRules(coreconfig.Config.Load().Logs.GlobalProcessingRules)
}

func compileRules(src []*logsconfig.ProcessingRule) ([]*logsconfig.ProcessingRule, error) {
	rules := cloneRules(src)
	err := logsconfig.ValidateProcessingRules(rules)
	if err != nil {
		return nil, err
	}
	err = logsconfig.CompileProcessingRules(rules)
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// Compilation annotates each rule with a regex. Keep that state private to the agent.
func cloneRules(src []*logsconfig.ProcessingRule) []*logsconfig.ProcessingRule {
	rules := make([]*logsconfig.ProcessingRule, len(src))
	for i, r := range src {
		if r != nil {
			v := *r
			rules[i] = &v
		}
	}
	return rules
}

func (la *LogsAgent) prepareReload(previous *LogsAgent) {
	la.reloading = true
	if previous == nil {
		return
	}
	if la.endpoints != nil && previous.endpoints != nil && la.endpoints.Type == previous.endpoints.Type && la.endpoints.UseProto == previous.endpoints.UseProto {
		la.previous = previous.active
	}
	entries := previous.auditor.GetAllEntries()
	la.auditor.Resume(entries)
	la.files.Resume(previous.files, entries)
}

func validateSpoolTransition(old, next *coreconfig.ConfigType) error {
	if old.Logs.Spool != nil && next.Logs.Enabled() && filepath.Clean(old.Logs.RunPath) != filepath.Clean(next.Logs.RunPath) {
		return errors.New("drain and disable the log spool before changing run_path")
	}
	return nil
}

func validateLogs(c *coreconfig.ConfigType) error {
	l := c.Logs
	if l.ScanPeriod <= 0 || time.Duration(l.ScanPeriod)*time.Second <= 0 ||
		l.Pipeline <= 0 || l.ChanSize <= 0 || l.FrameSize <= 0 || l.BatchMaxContentSize <= 0 || l.OpenFilesLimit <= 0 ||
		l.SendType == "http" && (l.BatchWait <= 0 || time.Duration(l.BatchWait)*time.Second <= 0) {
		return errors.New("invalid logs limits")
	}
	if l.SendTo != "" || l.SendType == "kafka" || l.SendType == "http" {
		address := l.SendTo
		if l.SendType == "kafka" {
			address, _, _ = strings.Cut(address, ",")
			if l.SendWithTLS {
				if _, err := l.TLSConfig(); err != nil {
					return err
				}
			}
		}
		if host, port, err := parseAddress(address); err != nil || host == "" || port <= 0 || port > 65535 {
			return errors.New("invalid logs.send_to")
		}
	}
	if _, err := compileRules(l.GlobalProcessingRules); err != nil {
		return err
	}
	for _, item := range l.Items {
		if item == nil || item.HasProcessors() {
			continue
		}
		source := *item
		source.ProcessingRules = cloneRules(item.ProcessingRules)
		if err := source.Validate(); err != nil {
			return err
		}
	}
	return os.MkdirAll(l.RunPath, 0755)
}

func reportPipelineError(key string, err error) {
	processor.ConfigInvalid()
	msg := fmt.Sprintf("%s: %v", key, err)
	logx.Warn(msg)
	status.ProcessorErrors.AddMessage(key, msg)
}
