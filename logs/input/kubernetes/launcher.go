//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cenkalti/backoff"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/errors"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/service"
	"flashcat.cloud/categraf/logs/status"
	"flashcat.cloud/categraf/logs/util/containers"
	"flashcat.cloud/categraf/logs/util/kubernetes/kubelet"
	"flashcat.cloud/categraf/pkg/kubernetes"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/retry"
)

const (
	anyLogFile             = "*.log"
	anyV19LogFile          = "%s_*.log"
	AnnotationPipelineKey  = "categraf/logs.stdout.pipeline"
	AnnotationRuleKey      = "categraf/logs.stdout.processing_rules"
	AnnotationTopicKey     = "categraf/logs.stdout.topic"
	AnnotationLogFormatKey = "categraf/logs.stdout.log_format"
	AnnotationTagPrefixKey = "categraf/tags.prefix"
	AnnotationCollectKey   = "categraf/logs.stdout.collect"
)

var (
	basePath = "/var/log/pods"
)

var errCollectAllDisabled = fmt.Errorf("%s disabled", logsconfig.ContainerCollectAll)

type retryOps struct {
	service          *service.Service
	backoff          backoff.BackOff
	removalScheduled bool
}

// Launcher looks for new and deleted pods to create or delete one logs-source per container.
type Launcher struct {
	chains             *logsconfig.Pipelines
	sources            *logsconfig.LogSources
	sourcesByContainer map[string]*logsconfig.LogSource
	stopped            chan struct{}
	kubeutil           kubelet.KubeUtilInterface
	addedServices      chan *service.Service
	removedServices    chan *service.Service
	retryOperations    chan *retryOps
	collectAll         bool
	pendingRetries     map[string]*retryOps
	serviceNameFunc    func(string, string) string // serviceNameFunc gets the service name from the tagger, it is in a separate field for testing purpose
}

// IsAvailable retrues true if the launcher is available and a retrier otherwise
func IsAvailable() (bool, *retry.Retrier) {

	util, retrier := kubelet.GetKubeUtilWithRetrier()
	if util != nil {
		logx.Info("Kubernetes launcher is available")
		return true, nil
	}
	logx.Warnf("Kubernetes launcher is not available: %v", retrier.LastError())
	return false, retrier
}

// NewLauncher returns a new launcher.
func NewLauncher(sources *logsconfig.LogSources, services *service.Services, collectAll bool, chains ...*logsconfig.Pipelines) *Launcher {
	kubeutil, err := kubelet.GetKubeUtil()
	if err != nil {
		logx.Errorf("KubeUtil not available, failed to create launcher: %v", err)
		return nil
	}
	launcher := &Launcher{
		sources:            sources,
		sourcesByContainer: make(map[string]*logsconfig.LogSource),
		stopped:            make(chan struct{}),
		kubeutil:           kubeutil,
		collectAll:         collectAll,
		pendingRetries:     make(map[string]*retryOps),
		retryOperations:    make(chan *retryOps),
		serviceNameFunc:    ServiceNameFromTags,
	}
	if len(chains) > 0 {
		launcher.chains = chains[0]
	}
	launcher.addedServices = services.GetAllAddedServices()
	launcher.removedServices = services.GetAllRemovedServices()
	return launcher
}

// Start starts the launcher
func (l *Launcher) Start() {
	logx.Info("Starting Kubernetes launcher")
	go l.run()
}

// Stop stops the launcher
func (l *Launcher) Stop() {
	logx.Info("Stopping Kubernetes launcher")
	l.stopped <- struct{}{}
}

// run handles new and deleted pods,
// the kubernetes launcher consumes new and deleted services pushed by the autodiscovery
func (l *Launcher) run() {
	for {
		select {
		case service := <-l.addedServices:
			l.addSource(service)
		case service := <-l.removedServices:
			l.removeSource(service)
		case ops := <-l.retryOperations:
			l.addSource(ops.service)
		case <-l.stopped:
			logx.Info("Kubernetes launcher stopped")
			return
		}
	}
}

func (l *Launcher) scheduleServiceForRetry(svc *service.Service) {
	containerID := svc.GetEntityID()
	ops, exists := l.pendingRetries[containerID]
	if !exists {
		b := &backoff.ExponentialBackOff{
			InitialInterval:     500 * time.Millisecond,
			RandomizationFactor: 0,
			Multiplier:          2,
			MaxInterval:         5 * time.Second,
			MaxElapsedTime:      30 * time.Second,
			Clock:               backoff.SystemClock,
		}
		b.Reset()
		ops = &retryOps{
			service:          svc,
			backoff:          b,
			removalScheduled: false,
		}
		l.pendingRetries[containerID] = ops
	}
	l.delayRetry(ops)
}

func (l *Launcher) delayRetry(ops *retryOps) {
	delay := ops.backoff.NextBackOff()
	if delay == backoff.Stop {
		logx.Errorf("Unable to add source for container %v", ops.service.GetEntityID())
		delete(l.pendingRetries, ops.service.GetEntityID())
		return
	}
	go func() {
		<-time.After(delay)
		l.retryOperations <- ops
	}()
}

// addSource creates a new log-source from a service by resolving the
// pod linked to the entityID of the service
func (l *Launcher) addSource(svc *service.Service) {
	// If the container is already tailed, we don't do anything
	// That shouldn't happen
	if _, exists := l.sourcesByContainer[svc.GetEntityID()]; exists {
		logx.Warnf("A source already exist for container %v", svc.GetEntityID())
		return
	}

	pod, err := l.kubeutil.GetPodForContainerID(context.TODO(), svc.GetEntityID())
	if err != nil {
		if errors.IsRetriable(err) {
			// Attempt to reschedule the source later
			logx.Debugf("Failed to fetch pod info for container %v, will retry: %v", svc.Identifier, err)
			l.scheduleServiceForRetry(svc)
			return
		}
		logx.Errorf("Could not add source for container %v: %v", svc.Identifier, err)
		return
	}
	container, err := l.kubeutil.GetStatusForContainerID(pod, svc.GetEntityID())
	if err != nil {
		logx.Errorf("%v", err)
		return
	}
	key := "pod:" + svc.GetEntityID()
	status.ProcessorErrors.RemoveMessage(key)
	source, err := l.getSource(pod, container)
	if err != nil {
		if err != errCollectAllDisabled {
			msg := fmt.Sprintf("pod %s/%s/%s: %v", pod.Metadata.Namespace, pod.Metadata.Name, container.Name, err)
			if _, set := pipelineAnnotation(pod, container); set {
				status.ProcessorErrors.AddMessage(key, msg)
				processor.ConfigInvalid()
			}
			logx.Error(msg)
		}
		return
	}

	// force setting source type to kubernetes
	source.SetSourceType(logsconfig.KubernetesSourceType)

	// Determine whether CRI uses containerd
	if len(pod.Status.Containers) > 0 && len(pod.Status.Containers[0].ID) >= 13 && pod.Status.Containers[0].ID[:13] == "containerd://" {
		source.SetcontainerdFlg("Y")
	}
	l.sourcesByContainer[svc.GetEntityID()] = source
	l.sources.AddSource(source)

	// Clean-up retry logic
	if ops, exists := l.pendingRetries[svc.GetEntityID()]; exists {
		if ops.removalScheduled {
			// A removal was emitted while addSource was being retried
			l.removeSource(ops.service)
		}
		delete(l.pendingRetries, svc.GetEntityID())
	}
}

// removeSource removes a new log-source from a service
func (l *Launcher) removeSource(service *service.Service) {
	containerID := service.GetEntityID()
	status.ProcessorErrors.RemoveMessage("pod:" + containerID)
	if ops, exists := l.pendingRetries[containerID]; exists {
		// Service was added unsuccessfully and is being retried
		ops.removalScheduled = true
		return
	}
	if source, exists := l.sourcesByContainer[containerID]; exists {
		delete(l.sourcesByContainer, containerID)
		l.sources.RemoveSource(source)
	}
}

// kubernetesIntegration represents the name of the integration.
const kubernetesIntegration = "kubernetes"

// getSource returns a new source for the container in pod.
func (l *Launcher) getSource(pod *kubernetes.Pod, container kubernetes.ContainerStatus) (*logsconfig.LogSource, error) {
	var cfg *logsconfig.LogsConfig
	standardService := l.serviceNameFunc(container.Name, getTaggerEntityID(container.ID))
	if cfg == nil {
		if !l.collectAll && pod.Metadata.Annotations[AnnotationCollectKey] != "true" {
			return nil, errCollectAllDisabled
		}
		// The logs source is the short image name
		logsSource := ""
		shortImageName, err := l.getShortImageName(pod, container.Name)
		if err != nil {
			logx.Debugf("Couldn't get short image for container '%s': %v", container.Name, err)
			// Fallback and use `kubernetes` as source name
			logsSource = kubernetesIntegration
		} else {
			logsSource = shortImageName
		}
		rules := make([]*logsconfig.ProcessingRule, 0)
		// A blank value means no rules and "[]" clears them on purpose. A value
		// that does not parse must not fall back to an empty rule set: the
		// source would pass validation, a running tailer would switch to it,
		// and lines previously masked would be sent in clear text. Refuse the
		// source instead, the same way an invalid rule pattern is refused, so
		// collection for this container pauses until the annotation is fixed.
		// The next tailer resumes from the recorded offset.
		if ruleStr := strings.TrimSpace(pod.Metadata.Annotations[AnnotationRuleKey]); ruleStr != "" {
			if err := json.Unmarshal([]byte(ruleStr), &rules); err != nil {
				return nil, fmt.Errorf("invalid %s annotation, collection paused until it is fixed: %v", AnnotationRuleKey, err)
			}
		}
		topic := pod.Metadata.Annotations[AnnotationTopicKey]
		if standardService != "" {
			cfg = &logsconfig.LogsConfig{
				Source:          logsSource,
				Service:         standardService,
				Tags:            buildTags(pod, container),
				Topic:           topic,
				ProcessingRules: rules,
			}
		} else {
			cfg = &logsconfig.LogsConfig{
				Source:          logsSource,
				Service:         logsSource,
				Tags:            buildTags(pod, container),
				Topic:           topic,
				ProcessingRules: rules,
			}
		}
	}
	if cfg.Service == "" && standardService != "" {
		cfg.Service = standardService
	}
	cfg.Type = logsconfig.FileType
	if name, set := pipelineAnnotation(pod, container); set {
		if name == "" || pod.Metadata.Annotations[AnnotationLogFormatKey] != "" {
			return nil, fmt.Errorf("empty pipeline or conflicting log_format")
		}
		cfg.Pipeline = name
	}
	if value := pod.Metadata.Annotations[AnnotationLogFormatKey]; value != "" {
		if format, ok := logsconfig.ParseLogFormat(value); ok {
			cfg.LogFormat = format
		} else {
			logx.Warnf("Ignoring invalid %s=%q for pod %s/%s, collecting as plain text", AnnotationLogFormatKey, value, pod.Metadata.Namespace, pod.Metadata.Name)
		}
	}
	if v := os.Getenv("HOST_MOUNT_PREFIX"); v != "" && !strings.HasPrefix(basePath, v) {
		basePath = filepath.Join(v, basePath)
	}
	cfg.Path = l.getPath(basePath, pod, container)
	cfg.Identifier = kubelet.TrimRuntimeFromCID(container.ID)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid kubernetes annotation: %v", err)
	}

	chain, err := l.chains.Bind(cfg)
	if err != nil {
		return nil, err
	}
	if chain.HasDelivery() {
		return nil, fmt.Errorf("delivery is restricted to administrator-configured files")
	}
	source := coreconfig.NewLogSourceWithGlobalTags(l.getSourceName(pod, container), cfg)
	source.Pipeline = chain
	return source, nil
}

func buildTags(pod *kubernetes.Pod, container kubernetes.ContainerStatus) []string {
	tags := []string{
		fmt.Sprintf("kubernetes.namespace_name=%s", pod.Metadata.Namespace),
		fmt.Sprintf("kubernetes.pod_id=%s", pod.Metadata.UID),
		fmt.Sprintf("kubernetes.pod_name=%s", pod.Metadata.Name),
		fmt.Sprintf("kubernetes.host=%s", pod.Spec.NodeName),
		fmt.Sprintf("kubernetes.pod_ip=%s", pod.Status.PodIP),
		fmt.Sprintf("kubernetes.container_id=%s", container.ID),
		fmt.Sprintf("kubernetes.container_name=%s", container.Name),
		fmt.Sprintf("kubernetes.container_image=%s", container.Image),
		fmt.Sprintf("kubernetes.container_hash=%s", container.ImageID),
	}
	prefixStr, ok := pod.Metadata.Annotations[AnnotationTagPrefixKey]
	if !ok {
		return tags
	}
	prefixes := strings.SplitSeq(prefixStr, ",")
	for prefix := range prefixes {
		for k, v := range pod.Metadata.Labels {
			if strings.HasPrefix(k, prefix) {
				tags = append(tags, fmt.Sprintf("kubernetes.labels.%s:%s", k, v))
			}
		}
		for k, v := range pod.Metadata.Annotations {
			if strings.HasPrefix(k, prefix) {
				tags = append(tags, fmt.Sprintf("kubernetes.annotations.%s:%s", k, v))
			}
		}
	}
	return tags
}

// getTaggerEntityID builds an entity ID from a kubernetes container ID
// Transforms the <runtime>:// prefix into container_id://
// Returns the original container ID if an error occurred
func getTaggerEntityID(ctrID string) string {
	taggerEntityID, err := kubelet.KubeContainerIDToTaggerEntityID(ctrID)
	if err != nil {
		logx.Debugf("Could not get tagger entity ID: %v", err)
		return ctrID
	}
	return taggerEntityID
}

// configPath refers to the configuration that can be passed over a pod annotation,
// this feature is commonly named 'ad' or 'autodiscovery'.
// The pod annotation must respect the format: ad.datadoghq.com/<container_name>.logs: '[{...}]'.
const (
	configPathPrefix = "ad.flashcat.cloud"
	configPathSuffix = "logs"
)

// getConfigPath returns the path of the logs-config annotation for container.
func (l *Launcher) getConfigPath(container kubernetes.ContainerStatus) string {
	return fmt.Sprintf("%s/%s.%s", configPathPrefix, container.Name, configPathSuffix)
}

// getAnnotation returns the logs-config annotation for container if present.
// FIXME: Reuse the annotation logic from AD
func (l *Launcher) getAnnotation(pod *kubernetes.Pod, container kubernetes.ContainerStatus) string {
	configPath := l.getConfigPath(container)
	if annotation, exists := pod.Metadata.Annotations[configPath]; exists {
		return annotation
	}
	return ""
}

// getSourceName returns the source name of the container to tail.
func (l *Launcher) getSourceName(pod *kubernetes.Pod, container kubernetes.ContainerStatus) string {
	return fmt.Sprintf("%s/%s/%s", pod.Metadata.Namespace, pod.Metadata.Name, container.Name)
}

// getPath returns a wildcard matching with any logs file of container in pod.
func (l *Launcher) getPath(basePath string, pod *kubernetes.Pod, container kubernetes.ContainerStatus) string {
	// the pattern for container logs is different depending on the version of Kubernetes
	// so we need to try three possbile formats
	// until v1.9 it was `/var/log/pods/{pod_uid}/{container_name_n}.log`,
	// v.1.10 to v1.13 it was `/var/log/pods/{pod_uid}/{container_name}/{n}.log`,
	// since v1.14 it is `/var/log/pods/{pod_namespace}_{pod_name}_{pod_uid}/{container_name}/{n}.log`.
	// see: https://github.com/kubernetes/kubernetes/pull/74441 for more information.
	oldDirectory := filepath.Join(basePath, l.getPodDirectoryUntil1_13(pod))
	if _, err := os.Stat(oldDirectory); err == nil {
		v110Dir := filepath.Join(oldDirectory, container.Name)
		_, err := os.Stat(v110Dir)
		if err == nil {
			logx.Debugf("Logs path found for container %s, v1.13 >= kubernetes version >= v1.10", container.Name)
			return filepath.Join(v110Dir, anyLogFile)
		}
		if !os.IsNotExist(err) {
			logx.Debugf("Cannot get file info for %s: %v", v110Dir, err)
		}

		v19Files := filepath.Join(oldDirectory, fmt.Sprintf(anyV19LogFile, container.Name))
		files, err := filepath.Glob(v19Files)
		if err == nil && len(files) > 0 {
			logx.Debugf("Logs path found for container %s, kubernetes version <= v1.9", container.Name)
			return v19Files
		}
		if err != nil {
			logx.Debugf("Cannot get file info for %s: %v", v19Files, err)
		}
		if len(files) == 0 {
			logx.Debugf("Files matching %s not found", v19Files)
		}
	}

	logx.Debugf("Using the latest kubernetes logs path for container %s", container.Name)
	return filepath.Join(basePath, l.getPodDirectorySince1_14(pod), container.Name, anyLogFile)
}

// getPodDirectoryUntil1_13 returns the name of the directory of pod containers until Kubernetes v1.13.
func (l *Launcher) getPodDirectoryUntil1_13(pod *kubernetes.Pod) string {
	return pod.Metadata.UID
}

// getPodDirectorySince1_14 returns the name of the directory of pod containers since Kubernetes v1.14.
func (l *Launcher) getPodDirectorySince1_14(pod *kubernetes.Pod) string {
	return fmt.Sprintf("%s_%s_%s", pod.Metadata.Namespace, pod.Metadata.Name, pod.Metadata.UID)
}

// getShortImageName returns the short image name of a container
func (l *Launcher) getShortImageName(pod *kubernetes.Pod, containerName string) (string, error) {
	containerSpec, err := l.kubeutil.GetSpecForContainerName(pod, containerName)
	if err != nil {
		return "", err
	}
	_, shortName, _, err := containers.SplitImageName(containerSpec.Image)
	if err != nil {
		logx.Debugf("Cannot parse image name: %v", err)
	}
	return shortName, err
}

func ServiceNameFromTags(ctrName, taggerEntity string) string {
	return ""
}

func pipelineAnnotation(pod *kubernetes.Pod, container kubernetes.ContainerStatus) (string, bool) {
	a := pod.Metadata.Annotations
	name, ok := a["categraf/logs.stdout."+container.Name+".pipeline"]
	if !ok {
		name, ok = a[AnnotationPipelineKey]
	}
	return strings.TrimSpace(name), ok
}
