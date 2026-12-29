//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/decoder"
	"flashcat.cloud/categraf/logs/input/kubernetes"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/parser"
	"flashcat.cloud/categraf/logs/tag"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

// DefaultSleepDuration represents the amount of time the tailer waits before reading new data when no data is received
const DefaultSleepDuration = 1 * time.Second

// DefaultCloseTimeout is the default grace period before a stopping tailer force-releases blocked resources.
const DefaultCloseTimeout = 60 * time.Second

var errTailerStopped = errors.New("tailer stopped")

type stopMode int

const (
	stopModeNone stopMode = iota
	stopModeRotation
	stopModeNormal
)

// Tailer tails one file and sends messages to an output channel
type Tailer struct {
	generation    uint64
	startOffset   int64 // actual seek result before the first read
	readOffset    atomic.Int64
	decodedOffset int64
	bytesRead     atomic.Int64

	// file contains the logs configuration for the file to parse (path, source, ...)
	// If you are looking for the os.file use to read on the FS, see osFile.
	file *File
	// The scan key stays fixed while a pod annotation can change the source
	// attached to subsequent messages.
	source atomic.Pointer[logsconfig.LogSource]

	fullpath string
	osFile   *os.File
	tags     []string
	// fileID identifies osFile; it is recorded with each offset so a later
	// tailer can tell whether the path still holds the same file.
	fileID string
	// resumeFileID is the identity recorded with the offset this tailer is
	// started from, set by the scanner before Start. Empty when unknown.
	resumeFileID string

	outputChan  chan *message.Message
	decoder     *decoder.Decoder
	tagProvider tag.Provider

	sleepDuration time.Duration
	closeTimeout  time.Duration

	decodedOffsetMu sync.Mutex

	mu                 sync.Mutex
	podChanged         chan struct{}
	starting           bool
	started            bool
	completed          bool
	mode               stopMode
	timeoutMode        stopMode
	didFileRotate      bool
	readExiting        bool
	readErr            error
	stopTimer          *time.Timer
	deadlineReached    bool
	inputRemoved       bool
	onReadExit         func(*Tailer)
	unhandedBytes      int64
	abortedSend        bool
	closeStatChecked   bool
	closeStatErr       error
	closeFileSize      int64
	closeReadOffset    int64
	droppedMessages    int64
	droppedBytes       int64
	decoderOutputBytes int64
	enteredDiscard     bool

	stopReadCh   chan struct{}
	stopReadOnce sync.Once
	readDone     chan struct{}
	forwardDone  chan struct{}
	done         chan struct{}
	doneOnce     sync.Once

	forceStopCtx    context.Context
	forceStopCancel context.CancelFunc
}

// NewDecoderFromSource creates a new decoder from a log source
func NewDecoderFromSource(source *logsconfig.LogSource) *decoder.Decoder {
	return NewDecoderFromSourceWithPattern(source, nil)
}

// NewDecoderFromSourceWithPattern creates a new decoder from a log source with a multiline pattern
func NewDecoderFromSourceWithPattern(source *logsconfig.LogSource, multiLinePattern *regexp.Regexp) *decoder.Decoder {

	// TODO: remove those checks and add to source a reference to a tagProvider and a lineParser.
	var lineParser parser.Parser
	var matcher decoder.EndLineMatcher
	switch source.GetSourceType() {
	// TODO
	case logsconfig.KubernetesSourceType:
		if source.GetcontainerdFlg() == "Y" {
			lineParser = kubernetes.Parser
		} else {
			lineParser = kubernetes.JSONParser
		}
		matcher = &decoder.NewLineMatcher{}
	// case logsconfig.DockerSourceType:
	//  lineParser = docker.JSONParser
	//  matcher = &decoder.NewLineMatcher{}
	default:
		switch strings.ToLower(source.Config.Encoding) {
		case logsconfig.UTF16BE:
			lineParser = parser.NewDecodingParser(parser.UTF16BE)
			matcher = decoder.NewBytesSequenceMatcher(decoder.Utf16beEOL)
		case logsconfig.UTF16LE:
			lineParser = parser.NewDecodingParser(parser.UTF16LE)
			matcher = decoder.NewBytesSequenceMatcher(decoder.Utf16leEOL)
		case logsconfig.GB18030:
			lineParser = parser.NewDecodingParser(parser.GBK18030)
			matcher = &decoder.NewLineMatcher{}
		case logsconfig.HZGB2312:
			lineParser = parser.NewDecodingParser(parser.HZGB2312)
			matcher = &decoder.NewLineMatcher{}
		case logsconfig.GBK, logsconfig.GB2312:
			lineParser = parser.NewDecodingParser(parser.GBK)
			matcher = &decoder.NewLineMatcher{}
		case logsconfig.BIG5:
			lineParser = parser.NewDecodingParser(parser.BIG5)
			matcher = &decoder.NewLineMatcher{}

		default:
			lineParser = parser.NoopParser
			matcher = &decoder.NewLineMatcher{}
		}
	}

	return decoder.NewDecoderWithEndLineMatcher(source, lineParser, matcher, multiLinePattern)
}

var nextGeneration atomic.Uint64

// NewTailer returns an initialized Tailer using the default close timeout.
func NewTailer(outputChan chan *message.Message, file *File, sleepDuration time.Duration, decoder *decoder.Decoder) *Tailer {
	return NewTailerWithCloseTimeout(outputChan, file, sleepDuration, decoder, DefaultCloseTimeout)
}

// NewTailerWithCloseTimeout returns an initialized Tailer with a custom close grace timeout.
func NewTailerWithCloseTimeout(outputChan chan *message.Message, file *File, sleepDuration time.Duration, decoder *decoder.Decoder, closeTimeout time.Duration) *Tailer {
	tagProvider := tag.NewLocalProvider([]string{})

	forceStopCtx, forceStopCancel := context.WithCancel(context.Background())
	if closeTimeout <= 0 {
		closeTimeout = DefaultCloseTimeout
	}

	t := &Tailer{
		file:            file,
		outputChan:      outputChan,
		decoder:         decoder,
		tagProvider:     tagProvider,
		sleepDuration:   sleepDuration,
		closeTimeout:    closeTimeout,
		stopReadCh:      make(chan struct{}),
		readDone:        make(chan struct{}),
		forwardDone:     make(chan struct{}),
		done:            make(chan struct{}),
		forceStopCtx:    forceStopCtx,
		forceStopCancel: forceStopCancel,
	}
	if file != nil {
		t.source.Store(file.Source)
	}
	return t
}

// refreshPodSource attaches the replacement source for the same container to
// subsequent messages, without reopening the file or modifying the source held
// by messages that have already been forwarded.
//
// A pod metadata change (annotations, labels) makes the kubernetes launcher
// remove and re-add the source for every container of the pod. The tailer
// keeps its scan key, so without this switch it would keep using the stale
// source and ignore every annotation change until the file rotates or the
// agent restarts. Settings read per message follow the new source: log_format,
// processing rules applied by the processor (exclude/include/mask), topic,
// source, service and tags. The decoder is built once per tailer, so
// multi_line rules keep the values the tailer started with. The switch only
// happens while this tailer is still running; if a scan stopped it between the
// removal and the addition, the scanner reopens the file for the new source.
func (t *Tailer) refreshPodSource(next *logsconfig.LogSource) {
	current := t.source.Load()
	if current == next || current == nil || next == nil || current.Config == nil || next.Config == nil {
		return
	}
	if next.Config.Identifier == "" || current.Config.Identifier != next.Config.Identifier {
		return
	}
	if current.GetSourceType() != logsconfig.KubernetesSourceType || next.GetSourceType() != logsconfig.KubernetesSourceType {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.started || t.readExiting || t.mode != stopModeNone {
		return
	}
	current.RemoveInput(t.file.Path)
	next.Status.Success()
	next.AddInput(t.file.Path)
	t.source.Store(next)
	if t.podChanged != nil {
		close(t.podChanged)
		t.podChanged = nil
	}
}

// A metadata update removes the old source before resolving its replacement.
// Wait across that gap for a valid source. If none arrives, the next scan
// stops the tailer and unconfirmed data remains eligible for replay.
func (t *Tailer) awaitSource() *logsconfig.LogSource {
	for {
		src := t.source.Load()
		if !src.PodRetired() {
			return src
		}
		t.mu.Lock()
		if t.source.Load() != src {
			t.mu.Unlock()
			continue
		}
		if t.podChanged == nil {
			t.podChanged = make(chan struct{})
		}
		changed := t.podChanged
		t.mu.Unlock()
		select {
		case <-changed:
		case <-t.stopReadCh:
			return nil
		case <-t.forceStopCtx.Done():
			return nil
		}
	}
}

// resumeOffset returns 0 instead of a recorded offset that belongs to another
// file, otherwise offset unchanged. It checks f, the file setup opened and will
// read, so a rotation between reading the registry and opening the path cannot
// slip through. Offsets are keyed by path; after a rotation while nothing read
// the path (paused or removed pod source, agent down) the offset may come from
// the previous file, and seeking to it would skip the first lines of the new
// one. The file is treated as replaced when its identity differs from the
// recorded one, or when it is shorter than the offset (which also covers
// copytruncate and registries written before identities were recorded).
func (t *Tailer) resumeOffset(f *os.File, offset int64, whence int) int64 {
	if whence != io.SeekStart || offset <= 0 {
		return offset
	}
	if t.resumeFileID != "" && t.fileID != "" && t.fileID != t.resumeFileID {
		logx.Infof("%s was replaced since offset %d was recorded, reading it from the beginning", t.file.Path, offset)
		return 0
	}
	if info, err := f.Stat(); err == nil && info.Size() < offset {
		logx.Infof("%s is shorter (%d bytes) than the recorded offset %d, reading it from the beginning", t.file.Path, info.Size(), offset)
		return 0
	}
	return offset
}

// Identifier returns a string that uniquely identifies a source.
// This is the identifier used in the registry.
// FIXME(remy): during container rotation, this Identifier() method could return
// the same value for different tailers. It is happening during container rotation
// where the dead container still has a tailer running on the log file, and the tailer
// of the freshly spawned container starts tailing this file as well.
func (t *Tailer) Identifier() string {
	return fmt.Sprintf("file:%s", t.file.Path)
}

// Start lets the tailer open a file and tail from whence
func (t *Tailer) Start(offset int64, whence int) error {
	t.mu.Lock()
	if t.started || t.starting || t.mode != stopModeNone {
		t.mu.Unlock()
		return errTailerStopped
	}
	t.starting = true
	t.mu.Unlock()

	err := t.setup(offset, whence)
	if err != nil {
		t.mu.Lock()
		// Failure closes this instance's lifecycle channels below. Retrying
		// requires a new tailer, just as it does after a normal stop.
		t.mode = stopModeNormal
		t.starting = false
		t.mu.Unlock()
		if source := t.source.Load(); source != nil {
			source.Status.Error(err)
		}
		t.stopRead()
		t.forceStopCancel()
		t.doneOnce.Do(func() {
			close(t.done)
		})
		return err
	}
	t.startOffset = t.GetReadOffset()
	t.generation = nextGeneration.Add(1)
	if source := t.source.Load(); source != nil {
		source.Status.Success()
		source.AddInput(t.file.Path)
	}

	t.mu.Lock()
	t.starting = false
	if t.mode != stopModeNone {
		removeInput := !t.inputRemoved
		t.inputRemoved = true
		t.mu.Unlock()
		if source := t.source.Load(); removeInput && source != nil {
			source.RemoveInput(t.file.Path)
		}
		if t.osFile != nil {
			_ = t.osFile.Close()
		}
		t.stopRead()
		t.forceStopCancel()
		t.doneOnce.Do(func() {
			close(t.done)
		})
		return errTailerStopped
	}
	t.started = true
	t.mu.Unlock()

	util.SafeGo("logs/tailer/forward", t.forwardMessages, nil)
	t.decoder.Start()
	util.SafeGo("logs/tailer/read", t.readForever, nil)
	util.SafeGo("logs/tailer/wait", t.waitForCompletion, nil)

	return nil
}

// readForever lets the tailer tail the content of a file
// until it is closed or the tailer is stopped.
func (t *Tailer) readForever() {
	defer close(t.readDone)
	defer t.onStop()
	for {
		if t.shouldStopReading() {
			return
		}
		n, err := t.read()
		if n > 0 {
			t.recordBytes(int64(n))
		}
		if err != nil {
			if !errors.Is(err, errTailerStopped) {
				t.mu.Lock()
				t.readErr = err
				t.mu.Unlock()
			}
			return
		}
		if t.shouldStopReading() {
			return
		}
		if n == 0 {
			// wait for new data to come
			t.wait()
		}
	}
}

// buildTailerTags groups the file tag, directory (if wildcard path) and user tags
func (t *Tailer) buildTailerTags() []string {
	tags := []string{fmt.Sprintf("filename:%s", filepath.Base(t.file.Path))}
	if t.file.IsWildcardPath {
		tags = append(tags, fmt.Sprintf("dirname:%s", filepath.Dir(t.file.Path)))
	}
	return tags
}

// StartFromBeginning lets the tailer start tailing its file
// from the beginning
func (t *Tailer) StartFromBeginning() error {
	return t.Start(0, io.SeekStart)
}

// Stop stops the tailer and returns only when read, decoder, and forwarding cleanup complete.
func (t *Tailer) Stop() {
	t.requestStop(stopModeNormal)
	<-t.done
}

// StartStop initiates a normal stop without blocking for completion.
func (t *Tailer) StartStop() {
	t.requestStop(stopModeNormal)
}

// StopAfterFileRotation prepares the tailer to stop after a timeout
// to finish reading its file that has been log-rotated
func (t *Tailer) StopAfterFileRotation() {
	t.requestStop(stopModeRotation)
}

// TryBeginRotation atomically transitions an active, non-exiting tailer into rotation stop mode.
// Returns false if the read side has already started exiting or the tailer is already stopping.
func (t *Tailer) TryBeginRotation() bool {
	var removeInput bool
	t.mu.Lock()
	if !t.started || t.readExiting || t.mode != stopModeNone {
		t.mu.Unlock()
		return false
	}
	t.didFileRotate = true
	t.mode = stopModeRotation
	if !t.inputRemoved {
		t.inputRemoved = true
		removeInput = true
	}
	if !t.completed && t.stopTimer == nil {
		t.stopTimer = time.AfterFunc(t.closeTimeout, t.onCloseTimeout)
	}
	t.mu.Unlock()

	if source := t.source.Load(); removeInput && source != nil {
		source.RemoveInput(t.file.Path)
	}
	return true
}

// Done returns a channel that closes when the tailer's FD and goroutines have finished cleanup.
func (t *Tailer) Done() <-chan struct{} {
	return t.done
}

// IsRotated reports whether the tailer has entered rotation mode.
func (t *Tailer) IsRotated() bool {
	t.mu.Lock()
	rotated := t.didFileRotate
	t.mu.Unlock()
	return rotated
}

// IsReadExiting reports whether the read goroutine has begun exiting and closing its FD.
func (t *Tailer) IsReadExiting() bool {
	t.mu.Lock()
	exiting := t.readExiting
	t.mu.Unlock()
	return exiting
}

// IsStopping reports whether the tailer has entered any stopping mode.
func (t *Tailer) IsStopping() bool {
	t.mu.Lock()
	stopping := t.mode != stopModeNone
	t.mu.Unlock()
	return stopping
}

func (t *Tailer) setOnReadExit(fn func(*Tailer)) {
	t.mu.Lock()
	t.onReadExit = fn
	t.mu.Unlock()
}

func (t *Tailer) requestStop(mode stopMode) {
	if mode == stopModeNone {
		return
	}

	var (
		removeInput     bool
		unstartedIdle   bool
		closeStopRead   bool
		cancelForceStop bool
	)

	t.mu.Lock()
	if !t.started {
		if mode == stopModeRotation {
			t.didFileRotate = true
		}
		if mode > t.mode {
			t.mode = mode
		}
		if mode == stopModeNormal {
			closeStopRead = true
			cancelForceStop = true
		}
		if !t.starting {
			unstartedIdle = true
		}
	} else {
		if mode == stopModeRotation {
			t.didFileRotate = true
		}
		if mode > t.mode {
			t.mode = mode
		}
		if mode == stopModeNormal {
			closeStopRead = true
		}
		if !t.inputRemoved {
			t.inputRemoved = true
			removeInput = true
		}
		if !t.completed && t.stopTimer == nil {
			t.stopTimer = time.AfterFunc(t.closeTimeout, t.onCloseTimeout)
		}
	}
	t.mu.Unlock()

	if closeStopRead {
		t.stopRead()
	}
	if unstartedIdle {
		if cancelForceStop {
			t.forceStopCancel()
		}
		t.doneOnce.Do(func() {
			close(t.done)
		})
		return
	}
	if cancelForceStop {
		t.forceStopCancel()
		return
	}
	if source := t.source.Load(); removeInput && source != nil {
		source.RemoveInput(t.file.Path)
	}
}

func (t *Tailer) stopRead() {
	t.stopReadOnce.Do(func() {
		close(t.stopReadCh)
	})
}

func (t *Tailer) shouldStopReading() bool {
	select {
	case <-t.stopReadCh:
		return true
	default:
	}
	return t.forceStopCtx.Err() != nil || t.awaitSource() == nil
}

func (t *Tailer) onCloseTimeout() {
	t.mu.Lock()
	if t.completed || t.deadlineReached {
		t.mu.Unlock()
		return
	}
	t.deadlineReached = true
	t.timeoutMode = t.mode
	t.mu.Unlock()

	t.stopRead()
	t.forceStopCancel()
}

func (t *Tailer) waitForCompletion() {
	<-t.readDone
	<-t.forwardDone

	t.mu.Lock()
	t.completed = true
	if t.stopTimer != nil {
		t.stopTimer.Stop()
	}
	t.mu.Unlock()

	t.reportStopOutcome()
	t.forceStopCancel()
	t.doneOnce.Do(func() {
		close(t.done)
	})
}

func (t *Tailer) recordUnhandedBytes(n int64) {
	t.mu.Lock()
	t.unhandedBytes += n
	t.abortedSend = true
	t.mu.Unlock()
}

func (t *Tailer) reportStopOutcome() {
	t.mu.Lock()
	deadlineReached := t.deadlineReached
	mode := t.mode
	timeoutMode := t.timeoutMode
	abortedSend := t.abortedSend
	unhandedBytes := t.unhandedBytes
	droppedMessages := t.droppedMessages
	droppedBytes := t.droppedBytes
	closeStatChecked := t.closeStatChecked
	closeStatErr := t.closeStatErr
	closeFileSize := t.closeFileSize
	closeReadOffset := t.closeReadOffset
	decoderOutputBytes := t.decoderOutputBytes
	t.mu.Unlock()

	handedBytes := t.bytesRead.Load()
	decoderResidualBytes := handedBytes - decoderOutputBytes
	hasDecoderResidual := decoderResidualBytes > 0
	decoderUncertain := decoderResidualBytes < 0

	if droppedMessages > 0 {
		tailerDroppedMessagesTotal.Add(float64(droppedMessages))
	}
	if droppedBytes > 0 {
		tailerDroppedBytesTotal.Add(float64(droppedBytes))
	}
	if unhandedBytes > 0 {
		tailerUnhandedBytesTotal.Add(float64(unhandedBytes))
	}

	if !deadlineReached {
		return
	}

	path := ""
	if t.file != nil {
		path = t.file.Path
	}

	statHasUnread := closeStatChecked && closeStatErr == nil && closeFileSize > closeReadOffset
	statUncertain := !closeStatChecked || closeStatErr != nil || closeFileSize < closeReadOffset
	var remainingFileBytes int64
	if statHasUnread {
		remainingFileBytes = closeFileSize - closeReadOffset
	}

	if timeoutMode == stopModeNone {
		timeoutMode = mode
	}

	if timeoutMode == stopModeRotation {
		if !abortedSend && unhandedBytes == 0 && droppedMessages == 0 &&
			!hasDecoderResidual && !decoderUncertain &&
			closeStatChecked && closeStatErr == nil && closeFileSize == closeReadOffset {
			return
		}
		if abortedSend || unhandedBytes > 0 || droppedMessages > 0 || statHasUnread {
			tailerForceStopTotal.WithLabelValues("rotation").Inc()
			logx.Warnf("Tailer force-stopped after close timeout: path=%s reason=rotation timeout=%s dropped_messages=%d dropped_bytes=%d unhanded_bytes=%d snapshot_unread_bytes=%d decoder_residual_bytes=%d (note: snapshot_unread_bytes may include unhanded_bytes; un-sent data may be lost)", path, t.closeTimeout, droppedMessages, droppedBytes, unhandedBytes, remainingFileBytes, decoderResidualBytes)
			return
		}
		if statUncertain || hasDecoderResidual || decoderUncertain {
			logx.Warnf("Tailer rotation grace expired without clean EOF evidence: path=%s reason=rotation timeout=%s decoder_residual_bytes=%d stat_checked=%v stat_err=%v file_size=%d read_offset=%d (unable to confirm all handed bytes were emitted)", path, t.closeTimeout, decoderResidualBytes, closeStatChecked, closeStatErr, closeFileSize, closeReadOffset)
		}
		return
	}

	tailerForceStopTotal.WithLabelValues("stop").Inc()
	if statUncertain {
		logx.Warnf("Tailer force-stopped after close timeout: path=%s reason=stop timeout=%s dropped_messages=%d dropped_bytes=%d unhanded_bytes=%d decoder_residual_bytes=%d (stat_err=%v; un-sent or unread data may be lost)", path, t.closeTimeout, droppedMessages, droppedBytes, unhandedBytes, decoderResidualBytes, closeStatErr)
		return
	}
	logx.Warnf("Tailer force-stopped after close timeout: path=%s reason=stop timeout=%s dropped_messages=%d dropped_bytes=%d unhanded_bytes=%d snapshot_unread_bytes=%d decoder_residual_bytes=%d (note: snapshot_unread_bytes may include unhanded_bytes; un-sent or unread data may be lost)", path, t.closeTimeout, droppedMessages, droppedBytes, unhandedBytes, remainingFileBytes, decoderResidualBytes)
}

// onStop finishes to stop the tailer
func (t *Tailer) onStop() {
	t.mu.Lock()
	t.readExiting = true
	cb := t.onReadExit
	unexpectedExit := t.mode == stopModeNone
	t.mu.Unlock()

	if t.osFile != nil {
		closeReadOffset := t.GetReadOffset()
		st, statErr := t.osFile.Stat()
		t.mu.Lock()
		t.closeReadOffset = closeReadOffset
		t.closeStatChecked = true
		t.closeStatErr = statErr
		if statErr == nil && st != nil {
			t.closeFileSize = st.Size()
		}
		t.mu.Unlock()
		_ = t.osFile.Close()
	}
	t.decoder.Stop()
	logx.Debugf("Closed %v for tailer key %v read %v bytes and %v lines", t.file.Path, t.file.GetScanKey(), t.bytesRead.Load(), t.decoder.GetLineCount())
	if unexpectedExit && cb != nil {
		cb(t)
	}
}

// forwardMessages lets the Tailer forward log messages to the output channel
func (t *Tailer) forwardMessages() {
	var (
		discarding         bool
		droppedMessages    int64
		droppedBytes       int64
		decoderOutputBytes int64
	)
	defer func() {
		t.mu.Lock()
		t.droppedMessages = droppedMessages
		t.droppedBytes = droppedBytes
		t.decoderOutputBytes = decoderOutputBytes
		t.enteredDiscard = discarding
		t.mu.Unlock()
		close(t.forwardDone)
	}()
	for output := range t.decoder.OutputChan {
		decoderOutputBytes += int64(output.RawDataLen)
		var source *logsconfig.LogSource
		if !discarding && t.forceStopCtx.Err() == nil {
			source = t.awaitSource()
		}
		if source == nil {
			discarding = true
		}
		if discarding {
			if len(output.Content) > 0 {
				droppedMessages++
				droppedBytes += int64(output.RawDataLen)
			}
			continue
		}

		t.decodedOffsetMu.Lock()
		offset := t.decodedOffset + int64(output.RawDataLen)
		identifier := t.Identifier()
		if !t.shouldTrackOffset() {
			offset = 0
			identifier = ""
		}
		t.decodedOffset = offset
		t.decodedOffsetMu.Unlock()

		// Ignore empty lines once the registry offset is updated
		if len(output.Content) == 0 {
			continue
		}

		origin := message.NewOrigin(source)
		origin.Identifier = identifier
		origin.Offset = strconv.FormatInt(offset, 10)
		origin.FileID = t.fileID
		origin.Generation = t.generation
		origin.SetTags(append(t.tags, t.tagProvider.GetTags()...))
		msg := message.NewMessage(output.Content, origin, output.Status, output.IngestionTimestamp)

		if t.forceStopCtx.Err() != nil {
			discarding = true
			droppedMessages++
			droppedBytes += int64(output.RawDataLen)
			continue
		}

		// Make the write to the output chan cancellable to be able to stop the tailer
		// when downstream is blocked past the close timeout. Once cancelled, lock into
		// irreversible discard mode so no later message can jump ahead of dropped offsets.
		select {
		case t.outputChan <- msg:
		case <-t.forceStopCtx.Done():
			discarding = true
			droppedMessages++
			droppedBytes += int64(output.RawDataLen)
		}
	}
}

func (t *Tailer) incrementReadOffset(n int) {
	t.readOffset.Add(int64(n))
}

// SetReadOffset sets the position of the last byte read in the
// file
func (t *Tailer) SetReadOffset(off int64) {
	t.readOffset.Store(off)
}

// GetReadOffset returns the position of the last byte read in file
func (t *Tailer) GetReadOffset() int64 {
	return t.readOffset.Load()
}

// SetDecodedOffset sets the position of the last byte decoded in the
// file
func (t *Tailer) SetDecodedOffset(off int64) {
	t.decodedOffsetMu.Lock()
	t.decodedOffset = off
	t.decodedOffsetMu.Unlock()
}

// GetDetectedPattern returns a regexp if a pattern was detected
func (t *Tailer) GetDetectedPattern() *regexp.Regexp {
	return t.decoder.GetDetectedPattern()
}

// shouldTrackOffset returns whether the tailer should track the file offset or not
func (t *Tailer) shouldTrackOffset() bool {
	return !t.IsRotated()
}

// wait lets the tailer sleep for a bit while remaining responsive to stop signals.
func (t *Tailer) wait() {
	timer := time.NewTimer(t.sleepDuration)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.stopReadCh:
	case <-t.forceStopCtx.Done():
	}
}

func (t *Tailer) recordBytes(n int64) {
	t.bytesRead.Add(n)
	if source := t.source.Load(); source != nil {
		source.BytesRead.Add(n)
		if source.ParentSource != nil {
			source.ParentSource.BytesRead.Add(n)
		}
	}
}
