//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/auditor"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/pipeline"
	"flashcat.cloud/categraf/logs/restart"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

// rxContainerID is used in the shouldIgnore func to do a best-effort validation
// that the file currently scanned for a source is attached to the proper container.
// If the container ID we parse from the filename isn't matching this regexp, we *will*
// tail the file because we prefer a false-negative than a false-positive (best-effort).
var rxContainerID = regexp.MustCompile("^[a-fA-F0-9]{64}$")

// ContainersLogsDir is the directory in which we should find containers logsfile
// with the container ID in their filename.
// Public to be able to change it while running unit tests.
var ContainersLogsDir = "/var/log/containers"

type rotationRetry struct {
	source          *logsconfig.LogSource
	detectedPattern *regexp.Regexp
}

type deferredLaunch struct {
	source *logsconfig.LogSource
	mode   logsconfig.TailingMode
}

// A name alone can be reused for a different file or a different read policy.
type sourceKey struct {
	id, pattern string
	mode        logsconfig.TailingMode
}

func sourceIdentity(c *logsconfig.LogsConfig) sourceKey {
	mode, _ := logsconfig.TailingModeFromString(c.TailingMode)
	return sourceKey{c.StableID(), filepath.Clean(c.Path), mode}
}

type fileStart struct {
	source sourceKey
	id     string
	offset int64
	info   os.FileInfo
	fileID string
}

// Scanner checks all files provided by fileProvider and create new tailers
// or update the old ones if needed
type Scanner struct {
	pipelineProvider    pipeline.Provider
	deliveryChan        chan *message.Message
	addedSources        chan *logsconfig.LogSource
	removedSources      chan *logsconfig.LogSource
	activeSources       []*logsconfig.LogSource
	tailingLimit        int
	fileProvider        *Provider
	tailers             map[string]*Tailer
	stoppingTailers     map[*Tailer]struct{}
	rotationRetries     map[string]rotationRetry
	deferredLaunches    map[string]deferredLaunch
	tailerDoneCh        chan *Tailer
	readExitCh          chan *Tailer
	registry            auditor.Registry
	tailerSleepDuration time.Duration
	closeTimeout        time.Duration
	stop                chan struct{}
	// set to true if we want to use `ContainersLogsDir` to validate that a new
	// pod log file is being attached to the correct containerID.
	// Feature flag defaulting to false, use `logs_config.validate_pod_container_id`.
	validatePodContainerID bool
	scanPeriod             time.Duration

	paused   map[sourceKey]bool   // configured but not launched, protected by lifeMu
	resume   map[string]fileStart // consumed by the scanner loop
	starts   map[string]fileStart // published at shutdown under lifeMu
	lifeMu   sync.Mutex
	started  bool
	stopping bool
	runDone  chan struct{}
	stopDone chan struct{}
	stopOnce sync.Once
}

// NewScanner returns a new scanner.
func NewScanner(sources *logsconfig.LogSources, tailingLimit int, maxTraverseLimit int, maxDepthLimit int, pipelineProvider pipeline.Provider, registry auditor.Registry,
	tailerSleepDuration time.Duration, validatePodContainerID bool, scanPeriod time.Duration, closeTimeout time.Duration) *Scanner {
	if closeTimeout <= 0 {
		closeTimeout = DefaultCloseTimeout
	}
	return &Scanner{
		pipelineProvider:       pipelineProvider,
		tailingLimit:           tailingLimit,
		addedSources:           sources.GetAddedForType(logsconfig.FileType),
		removedSources:         sources.GetRemovedForType(logsconfig.FileType),
		fileProvider:           NewProvider(tailingLimit, maxTraverseLimit, maxDepthLimit),
		tailers:                make(map[string]*Tailer),
		stoppingTailers:        make(map[*Tailer]struct{}),
		rotationRetries:        make(map[string]rotationRetry),
		deferredLaunches:       make(map[string]deferredLaunch),
		tailerDoneCh:           make(chan *Tailer, 64),
		readExitCh:             make(chan *Tailer, 64),
		registry:               registry,
		tailerSleepDuration:    tailerSleepDuration,
		closeTimeout:           closeTimeout,
		stop:                   make(chan struct{}),
		validatePodContainerID: validatePodContainerID,
		scanPeriod:             scanPeriod,
	}
}

// Start starts the Scanner
func (s *Scanner) Start() {
	s.lifeMu.Lock()
	if s.started || s.stopping {
		s.lifeMu.Unlock()
		return
	}
	runDone := make(chan struct{})
	s.runDone = runDone
	s.started = true
	s.lifeMu.Unlock()

	util.SafeGoWithRestart("logs/scanner", s.run, 5*time.Second, s.stop, func() {
		close(runDone)
	})
}

// Stop stops the Scanner and its tailers in parallel,
// this call returns only when all the tailers are stopped
func (s *Scanner) Stop() {
	s.lifeMu.Lock()
	if s.stopping {
		stopDone := s.stopDone
		s.lifeMu.Unlock()
		if stopDone != nil {
			<-stopDone
		}
		return
	}
	s.stopping = true
	stopDone := make(chan struct{})
	s.stopDone = stopDone
	wasStarted := s.started
	runDone := s.runDone
	s.lifeMu.Unlock()

	s.stopOnce.Do(func() {
		close(s.stop)
	})
	if wasStarted && runDone != nil {
		<-runDone
	}
	s.cleanup()
	close(stopDone)
}

// run checks periodically if there are new files to tail and the state of its tailers until stop
func (s *Scanner) run() {
	scanTicker := time.NewTicker(s.scanPeriod)
	defer scanTicker.Stop()
	for {
		select {
		case source := <-s.addedSources:
			s.addSource(source)
		case source := <-s.removedSources:
			s.removeSource(source)
		case tailer := <-s.tailerDoneCh:
			s.onTailerStopped(tailer)
		case tailer := <-s.readExitCh:
			s.onTailerReadExit(tailer)
		case <-scanTicker.C:
			// check if there are new files to tail, tailers to stop and tailer to restart because of file rotation
			s.scan()
		case <-s.stop:
			// no more file should be tailed
			return
		}
	}
}

// PauseSource keeps the unconfirmed start across a reload without a tailer.
// Removed items are never marked paused, so their starts expire at shutdown.
func (s *Scanner) PauseSource(c *logsconfig.LogsConfig) {
	if c.Type != logsconfig.FileType {
		return
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.paused == nil {
		s.paused = make(map[sourceKey]bool)
	}
	s.paused[sourceIdentity(c)] = true
}

// Resume carries only unacknowledged starts. Confirmed offsets are handled
// by the auditor. Never persist the read cursor as a delivery acknowledgement.
func (s *Scanner) Resume(previous *Scanner, entries map[string]auditor.RegistryEntry) {
	previous.lifeMu.Lock()
	defer previous.lifeMu.Unlock()
	s.resume = make(map[string]fileStart)
	for key, start := range previous.starts {
		if entries[start.id].Offset == "" {
			s.resume[key] = start
		}
	}
}

// cleanup stops all active and stopping tailers in parallel and clears tracked state.
func (s *Scanner) cleanup() {
	starts := make(map[string]fileStart, len(s.tailers))
	toStop := make(map[*Tailer]struct{})
	for key, tailer := range s.tailers {
		if tailer != nil {
			if tailer.osFile != nil && tailer.file != nil && tailer.file.Source != nil && tailer.file.Source.Config != nil {
				info, _ := tailer.osFile.Stat()
				starts[key] = fileStart{
					id: tailer.Identifier(), source: sourceIdentity(tailer.file.Source.Config),
					offset: tailer.startOffset, info: info, fileID: tailer.fileID,
				}
			}
			toStop[tailer] = struct{}{}
		}
		delete(s.tailers, key)
	}
	s.lifeMu.Lock()
	for key, start := range s.resume {
		if s.paused[start.source] {
			starts[key] = start
		}
	}
	s.starts = starts
	s.lifeMu.Unlock()
	for tailer := range s.stoppingTailers {
		if tailer != nil {
			toStop[tailer] = struct{}{}
		}
	}
	for key := range s.rotationRetries {
		delete(s.rotationRetries, key)
	}
	for key := range s.deferredLaunches {
		delete(s.deferredLaunches, key)
	}

	stopper := restart.NewParallelStopper()
	for tailer := range toStop {
		stopper.Add(tailer)
	}
	stopper.Stop()

	for tailer := range s.stoppingTailers {
		delete(s.stoppingTailers, tailer)
		scannerStoppingTailers.Dec()
	}
}

// scan checks all the files we're expected to tail, compares them to the currently tailed files,
// and triggeres the required updates.
// For instance, when a file is logrotated, its tailer will keep tailing the rotated file.
// The Scanner needs to stop that previous tailer, and start a new one for the new file.
func (s *Scanner) scan() {
	files := s.fileProvider.FilesToTail(s.activeSources)
	filesTailed := make(map[string]bool)
	tailersLen := len(s.tailers)

	for _, file := range files {
		// We're using generated key here: in case this file has been found while
		// scanning files for container, the key will use the format:
		//   <filepath>/<containerID>
		// If it has been found while scanning for a regular integration logsconfig,
		// its format will be:
		//   <filepath>
		// It is a hack to let two tailers tail the same file (it's happening
		// when a tailer for a dead container is still tailing the file, and another
		// tailer is tailing the file for the new container).
		tailerKey := file.GetScanKey()
		tailer, isTailed := s.tailers[tailerKey]
		if isTailed && (tailer.IsReadExiting() || tailer.IsStopping()) {
			// skip this tailer as it must be stopped
			continue
		}
		if !isTailed && tailersLen >= s.tailingLimit {
			// can't create new tailer because tailingLimit is reached
			continue
		}

		if !isTailed && tailersLen < s.tailingLimit {
			if s.hasNonRotatedStoppingForKey(tailerKey) {
				continue
			}
			// create a new tailer tailing from the beginning of the file if no offset has been recorded
			succeeded := s.startNewOrRetryTailer(file, logsconfig.Beginning)
			if !succeeded {
				// the setup failed, let's try to tail this file in the next scan
				continue
			}
			tailersLen++
			filesTailed[tailerKey] = true
			continue
		}

		didRotate, err := DidRotate(tailer.osFile, tailer.GetReadOffset())
		if err != nil {
			continue
		}
		if didRotate {
			// restart tailer because of file-rotation on file
			succeeded, beganRotation := s.restartTailerAfterFileRotation(tailer, file)
			if !beganRotation {
				// read side raced to exit before rotation started; stop in the loop below
				continue
			}
			if !succeeded {
				// old tailer moved to stoppingTailers; retry rotation from beginning on next scan
				tailersLen--
				continue
			}
		} else {
			tailer.refreshPodSource(file.Source)
		}

		filesTailed[tailerKey] = true
	}

	for _, tailer := range s.tailers {
		// stop all tailers which have not been selected
		_, shouldTail := filesTailed[tailer.file.GetScanKey()]
		if !shouldTail {
			s.stopTailer(tailer)
		}
	}
}

// addSource keeps track of the new source and launch new tailers for this source.
func (s *Scanner) addSource(source *logsconfig.LogSource) {
	s.activeSources = append(s.activeSources, source)
	s.launchTailers(source)
}

// removeSource removes the source from cache and clears pending retries owned by it.
func (s *Scanner) removeSource(source *logsconfig.LogSource) {
	source.RetirePod()
	for i, src := range s.activeSources {
		if src == source {
			// no need to stop the tailer here, it will be stopped in the next iteration of scan.
			s.activeSources = append(s.activeSources[:i], s.activeSources[i+1:]...)
			break
		}
	}
	for key, retry := range s.rotationRetries {
		if retry.source == source {
			delete(s.rotationRetries, key)
		}
	}
	for key, launch := range s.deferredLaunches {
		if launch.source == source {
			delete(s.deferredLaunches, key)
		}
	}
}

// launch launches new tailers for a new source.
func (s *Scanner) launchTailers(source *logsconfig.LogSource) {
	files, err := s.fileProvider.CollectFiles(source)
	if err != nil {
		source.Status.Error(err)
		logx.Warnf("Could not collect files: %v", err)
		return
	}
	for _, file := range files {
		tailerKey := file.GetScanKey()
		if tailer, isTailed := s.tailers[tailerKey]; isTailed {
			tailer.refreshPodSource(source)
			continue
		}
		if len(s.tailers) >= s.tailingLimit {
			if source.Config.Identifier == "" {
				return
			}
			// Later files for this container might already have a tailer.
			continue
		}
		mode, _ := logsconfig.TailingModeFromString(source.Config.TailingMode)

		if source.Config.Identifier != "" {
			// only sources generated from a service discovery will contain a logsconfig identifier,
			// in which case we want to collect all logs.
			// FIXME: better detect a source that has been generated from a service discovery.
			mode = logsconfig.Beginning
		}

		if s.hasNonRotatedStoppingForKey(tailerKey) {
			// This is still the source's initial launch, even if a later scan
			// performs it. Preserve its effective mode separately from rotation.
			s.deferredLaunches[tailerKey] = deferredLaunch{source: source, mode: mode}
			continue
		}

		s.startNewOrRetryTailer(file, mode)
	}
}

func (s *Scanner) hasNonRotatedStoppingForKey(scanKey string) bool {
	for tailer := range s.stoppingTailers {
		if tailer != nil && tailer.file != nil && tailer.file.GetScanKey() == scanKey && !tailer.IsRotated() {
			return true
		}
	}
	return false
}

func (s *Scanner) isSourceActive(source *logsconfig.LogSource) bool {
	return slices.Contains(s.activeSources, source)
}

func (s *Scanner) shouldIgnoreContainerFile(file *File) bool {
	// We also use the file scanner to look for containers and pods logs file, because of that
	// we have to make sure that the file we just detected is tagged with the correct
	// container ID. Enabled through `logs_config.validate_pod_container_id`.
	// The way k8s is storing files in /var/log/pods doesn't let us do that properly
	// (the filename doesn't contain the container ID).
	// However, the symlinks present in /var/log/containers are pointing to /var/log/pods files,
	// meaning that we can use them to validate that the file we have found is concerning us.
	// That's what the function shouldIgnore is trying to do when the directory exists and is readable.
	// See these links for more info:
	//   - https://github.com/kubernetes/kubernetes/issues/58638
	//   - https://github.com/fabric8io/fluent-plugin-kubernetes_metadata_filter/issues/105
	return s.validatePodContainerID && file.Source != nil &&
		(file.Source.GetSourceType() == logsconfig.KubernetesSourceType || file.Source.GetSourceType() == logsconfig.DockerSourceType) &&
		s.shouldIgnore(file)
}

// SetDeliveryChannel is called before the scanner starts. Only bound
// delivery sources use this channel, including rotation retries.
func (s *Scanner) SetDeliveryChannel(ch chan *message.Message) { s.deliveryChan = ch }

func (s *Scanner) outputFor(file *File) chan *message.Message {
	if file.Source != nil && file.Source.Pipeline.HasDelivery() {
		return s.deliveryChan
	}
	return s.pipelineProvider.NextPipelineChan()
}

func (s *Scanner) startNewOrRetryTailer(file *File, m logsconfig.TailingMode) bool {
	if file == nil {
		return false
	}
	tailerKey := file.GetScanKey()
	if retry, hasRetry := s.rotationRetries[tailerKey]; hasRetry {
		if retry.source == file.Source && s.isSourceActive(retry.source) {
			if s.shouldIgnoreContainerFile(file) {
				return false
			}
			newTailer := s.createRotatedTailer(file, s.outputFor(file), retry.detectedPattern)
			if err := newTailer.StartFromBeginning(); err != nil {
				logx.Warnf("%v", err)
				return false
			}
			delete(s.rotationRetries, tailerKey)
			delete(s.deferredLaunches, tailerKey)
			s.tailers[tailerKey] = newTailer
			return true
		}
		delete(s.rotationRetries, tailerKey)
	}
	if launch, deferred := s.deferredLaunches[tailerKey]; deferred {
		if launch.source == file.Source && s.isSourceActive(launch.source) {
			m = launch.mode
		} else {
			delete(s.deferredLaunches, tailerKey)
		}
	}
	if !s.startNewTailer(file, m) {
		return false
	}
	delete(s.deferredLaunches, tailerKey)
	return true
}

// startNewTailer creates a new tailer, making it tail from the last committed offset, the beginning or the end of the file,
// returns true if the operation succeeded, false otherwise.
func (s *Scanner) startNewTailer(file *File, m logsconfig.TailingMode) bool {
	if file == nil {
		return false
	}

	if s.shouldIgnoreContainerFile(file) {
		return false
	}

	tailer := s.createTailer(file, s.outputFor(file))

	// Read the committed entry once: its tailing mode, offset and file
	// identity must come from the same commit.
	entry, _ := s.registry.GetEntry(tailer.Identifier())
	mode := s.handleTailingModeChange(tailer.Identifier(), entry.TailingMode, m)
	if r, ok := s.registry.(*auditor.RegistryAuditor); ok && r.Resuming(tailer.Identifier(), mode.String()) && (mode == logsconfig.ForceBeginning || mode == logsconfig.ForceEnd) {
		mode = logsconfig.End
	}

	offset, whence, err := Position(entry.Offset, mode)
	if err != nil {
		logx.Warnf("Could not recover offset for file with path %v %v", file.Path, err)
	}
	// The tailer checks the identity against the file it actually opens.
	tailer.resumeFileID = entry.FileID

	if start, ok := s.resume[file.GetScanKey()]; ok && entry.Offset == "" && start.source == sourceIdentity(file.Source.Config) {
		// The start belongs to the file the previous tailer had open, not
		// necessarily to the one the registry last recorded.
		offset, whence = start.offset, io.SeekStart
		tailer.resumeFileID = start.fileID
		if info, err := os.Stat(file.Path); err == nil && (info.Size() < offset || start.info != nil && !os.SameFile(start.info, info)) {
			// Replaced or truncated while the old scanner was stopped.
			offset = 0
		}
	}
	logx.Debugf("Starting a new tailer for: %s (offset: %d, whence: %d) for tailer key %s", file.Path, offset, whence, file.GetScanKey())
	err = tailer.Start(offset, whence)
	if err != nil {
		logx.Warnf("%v", err)
		return false
	}

	delete(s.resume, file.GetScanKey())
	s.tailers[tailer.file.GetScanKey()] = tailer
	return true
}

// shouldIgnore resolves symlinks in /var/log/containers in order to use that redirection
// to validate that we will be reading a file for the correct container.
func (s *Scanner) shouldIgnore(file *File) bool {
	// this method needs a source logsconfig to detect whether we should ignore that file or not
	if file == nil || file.Source == nil || file.Source.Config == nil {
		return false
	}

	infos := make(map[string]string)
	err := filepath.Walk(ContainersLogsDir, func(containerLogFilename string, info os.FileInfo, err error) error {
		// we only wants to follow symlinks
		if info == nil || info.Mode()&os.ModeSymlink != os.ModeSymlink || info.IsDir() {
			// not a symlink, we are not interested in this file
			return nil
		}

		// resolve the symlink
		podLogFilename, err2 := os.Readlink(containerLogFilename)
		if err2 != nil {
			return nil
		}

		infos[podLogFilename] = containerLogFilename
		return nil
	})

	// this is not an error if we we are not currently looking for container logs files,
	// so not problem and just return false.
	// Still, we write a debug message to be able to troubleshoot that
	// in cases we're legitimately looking for containers logs.
	if err != nil {
		return false
	}

	// container id extracted from the file found in /var/log/containers
	base := filepath.Base(infos[file.Path]) // only the file
	ext := filepath.Ext(base)               // file extension
	parts := strings.Split(base, "-")       // get only the container ID part from the file
	var containerIDFromFilename string
	if len(parts) > 1 {
		containerIDFromFilename = strings.TrimSuffix(parts[len(parts)-1], ext)
	}

	// basic validation of the ID that has been parsed, if it doesn't look like
	// an ID we don't want to compare another ID to it
	if containerIDFromFilename == "" || !rxContainerID.Match([]byte(containerIDFromFilename)) {
		return false
	}

	if file.Source.Config.Identifier != "" && containerIDFromFilename != "" {
		if strings.TrimSpace(strings.ToLower(containerIDFromFilename)) != strings.TrimSpace(strings.ToLower(file.Source.Config.Identifier)) {
			// ignore this file, it is not concerning the container stored in file.Source
			return true
		}
	}

	return false
}

// handleTailingModeChange determines the tailing behaviour when the tailing mode for a given file has its
// configuration change. Two case may happen we can switch from "end" to "beginning" (1) and from "beginning" to
// "end" (2). If the tailing mode is set to forceEnd or forceBeginning it will remain unchanged.
// If (1) then the resulting tailing mode if "beginning" in order to honor existing offset to avoid duplicated lines to be sent.
// If (2) then the resulting tailing mode is "forceEnd" to drop any saved offset and tail from the end of the file.
func (s *Scanner) handleTailingModeChange(tailerID string, previous string, currentTailingMode logsconfig.TailingMode) logsconfig.TailingMode {
	if currentTailingMode == logsconfig.ForceBeginning || currentTailingMode == logsconfig.ForceEnd {
		return currentTailingMode
	}
	previousMode, _ := logsconfig.TailingModeFromString(previous)
	if previousMode != currentTailingMode {
		logx.Infof("Tailing mode changed for %v. Was: %v: Now: %v", tailerID, previousMode, currentTailingMode)
		if currentTailingMode == logsconfig.Beginning {
			// end -> beginning, the offset will be honored if it exists
			return logsconfig.Beginning
		}
		// beginning -> end, the offset will be ignored
		return logsconfig.ForceEnd
	}
	return currentTailingMode
}

func (s *Scanner) trackStoppingTailer(tailer *Tailer) {
	if tailer == nil {
		return
	}
	if _, exists := s.stoppingTailers[tailer]; exists {
		return
	}
	s.stoppingTailers[tailer] = struct{}{}
	scannerStoppingTailers.Inc()
	go func(t *Tailer) {
		<-t.Done()
		select {
		case s.tailerDoneCh <- t:
		case <-s.stop:
		}
	}(tailer)
}

func (s *Scanner) onTailerStopped(tailer *Tailer) {
	if _, exists := s.stoppingTailers[tailer]; exists {
		delete(s.stoppingTailers, tailer)
		scannerStoppingTailers.Dec()
	}
}

func (s *Scanner) onTailerReadExit(tailer *Tailer) {
	if tailer == nil || tailer.file == nil {
		return
	}
	if active, ok := s.tailers[tailer.file.GetScanKey()]; ok && active == tailer {
		s.stopTailer(tailer)
	}
}

func (s *Scanner) notifyReadExit(tailer *Tailer) {
	select {
	case s.readExitCh <- tailer:
	case <-s.stop:
	default:
	}
}

// stopTailer initiates asynchronous stop of a tailer and tracks it until completion.
func (s *Scanner) stopTailer(tailer *Tailer) {
	if tailer == nil {
		return
	}
	if tailer.file != nil {
		key := tailer.file.GetScanKey()
		if active, ok := s.tailers[key]; ok && active == tailer {
			delete(s.tailers, key)
		}
	}
	s.trackStoppingTailer(tailer)
	tailer.StartStop()
}

// restartTailerAfterFileRotation safely transitions the old tailer into rotation stop
// and starts a new tailer from the beginning of the newly rotated file.
func (s *Scanner) restartTailerAfterFileRotation(tailer *Tailer, file *File) (succeeded bool, beganRotation bool) {
	if !tailer.TryBeginRotation() {
		return false, false
	}
	logx.Infof("Log rotation happened to %v", file.Path)
	tailerKey := file.GetScanKey()
	delete(s.tailers, tailerKey)
	s.trackStoppingTailer(tailer)

	detectedPattern := tailer.GetDetectedPattern()
	newTailer := s.createRotatedTailer(file, tailer.outputChan, detectedPattern)
	// force reading file from beginning since it has been log-rotated
	err := newTailer.StartFromBeginning()
	if err != nil {
		logx.Warnf("%v", err)
		s.rotationRetries[tailerKey] = rotationRetry{
			source:          file.Source,
			detectedPattern: detectedPattern,
		}
		return false, true
	}
	delete(s.rotationRetries, tailerKey)
	s.tailers[tailerKey] = newTailer
	return true, true
}

// createTailer returns a new initialized tailer
func (s *Scanner) createTailer(file *File, outputChan chan *message.Message) *Tailer {
	t := NewTailerWithCloseTimeout(outputChan, file, s.tailerSleepDuration, NewDecoderFromSource(file.Source), s.closeTimeout)
	t.setOnReadExit(s.notifyReadExit)
	return t
}

func (s *Scanner) createRotatedTailer(file *File, outputChan chan *message.Message, pattern *regexp.Regexp) *Tailer {
	t := NewTailerWithCloseTimeout(outputChan, file, s.tailerSleepDuration, NewDecoderFromSourceWithPattern(file.Source, pattern), s.closeTimeout)
	t.setOnReadExit(s.notifyReadExit)
	return t
}
