package writer

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

// Writers manage all writers and metric queue
type (
	Writers struct {
		memory   map[string]*memorySender
		capacity int
		queue    *types.SafeListLimited[*prompb.TimeSeries]
		sync.Mutex

		Snapshot
	}

	Snapshot struct {
		FailCount  uint64
		FailTotal  uint64
		TotalCount uint64

		QueueSize      uint64
		RemovedDropped uint64
	}
)

var writers *Writers

// newWriterFunc builds a writer; tests replace it.
var newWriterFunc = newWriter

func InitWriters() error {
	c := config.Config.Load()
	list, err := buildWriters(c.Writers, nil)
	if err != nil {
		return err
	}
	p, err := setupPersist(list)
	if err != nil {
		return err
	}
	writers = &Writers{}
	if p == nil {
		writers.replaceMemory(list, c.WriterOpt, removalTimeout)
		return nil
	}
	writers.queue = types.NewSafeListLimited[*prompb.TimeSeries](c.WriterOpt.ChanSize)
	p.registerMetrics(prometheus.DefaultRegisterer)
	persist = p
	p.start()
	go writers.LoopRead()
	return nil
}

// setupPersist opens the writer queues when writer_opt.persist is enabled.
// Test mode (--test) only prints metrics, so it must not open, lock or replay
// the queues of a running instance.
func setupPersist(list []Writer) (*persistState, error) {
	pc := config.Config.Load().WriterOpt.Persist
	if !pc.Enable {
		return nil, nil
	}
	if config.Config.Load().TestMode {
		logx.Info("test mode: writer_opt.persist is ignored, the writer queues are not opened")
		return nil, nil
	}
	return newPersistState(list, pc, config.Config.Load().WriterOpt.Batch)
}

func toSeries(series []*prompb.TimeSeries) []prompb.TimeSeries {
	items := make([]prompb.TimeSeries, len(series))
	for i, ts := range series {
		items[i] = *ts
	}
	return items
}

// Keep the pop and dispatch on the same side of a routing change.
func (ws *Writers) dispatch() bool {
	series := ws.queue.PopBackN(persist.batch)
	if len(series) == 0 {
		return false
	}
	items := toSeries(series)
	normalizeTimeSeriesLabels(items)
	persist.enqueue(items)
	return true
}

func (ws *Writers) LoopRead() {
	defer close(persist.loopDone)
	for !persist.loopStop.Load() {
		persist.intake.RLock()
		sent := ws.dispatch()
		persist.intake.RUnlock()
		if !sent {
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// WriteSamples convert samples to []prompb.TimeSeries and batch write to queue
func WriteSamples(samples []*types.Sample) {
	WriteSamplesWithConfig(samples, config.Config.Load())
}

// WriteSamplesWithConfig uses the same precision as the gather or push request.
func WriteSamplesWithConfig(samples []*types.Sample, cfg *config.ConfigType) {
	if len(samples) == 0 {
		return
	}
	if cfg.TestMode {
		printTestMetrics(samples)
		return
	}
	if logx.Enabled(slog.LevelDebug) {
		for _, sample := range samples {
			logx.Debug(formatTestMetric(sample))
		}
	}

	items := make([]*prompb.TimeSeries, 0, len(samples))
	for _, sample := range samples {
		item := sample.ConvertTimeSeries(cfg.Global.Precision)
		if item == nil || len(item.Labels) == 0 {
			continue
		}
		items = append(items, item)
	}
	if persist != nil {
		persist.intake.RLock()
		defer persist.intake.RUnlock()
		if persist.intakeClosed {
			persist.dropClosed(len(items))
			return
		}
	}
	writers.Lock()
	defer writers.Unlock()
	success, size := true, 0
	if persist != nil {
		success = writers.queue.PushFrontN(items)
		size = writers.queue.Len()
	} else {
		for _, s := range writers.memory {
			if !s.queue.PushFrontNIfNotFull(items, writers.capacity) {
				success = false
			}
			size = max(size, s.queue.Len())
		}
	}
	if !success {
		logx.Errorf("write %d samples failed, please increase queue size(%d)", len(items), size)
	}
	count := uint64(len(items))
	writers.TotalCount += count
	writers.QueueSize = uint64(size)
	if !success {
		writers.FailCount++
		writers.FailTotal += count
	}
}

func QueueMetrics() *Snapshot {
	writers.Lock()
	defer writers.Unlock()
	ss := writers.Snapshot
	return &ss
}

// WriteTimeSeries normalizes labels in place and writes prompb.TimeSeries to all writers.
// With writer_opt.persist enabled it takes ownership of timeSeries and only
// enqueues them; otherwise it blocks until every writer has answered.
func WriteTimeSeries(timeSeries []prompb.TimeSeries) {
	if len(timeSeries) == 0 {
		return
	}

	normalizeTimeSeriesLabels(timeSeries)

	if persist != nil {
		// Only buffer here: each writer's queue sends on its own goroutine, so
		// callers such as the remote write API never wait for the network.
		persist.enqueue(timeSeries)
		return
	}

	now := time.Now()
	wg := sync.WaitGroup{}
	writers.Lock()
	for _, s := range writers.memory {
		s.active.Add(1)
		wg.Go(func() {
			defer s.active.Done()
			s.send(timeSeries)
		})
	}
	writers.Unlock()
	wg.Wait()
	logx.Debugf("write %v time series to all writers, cost: %v ms", len(timeSeries), time.Since(now).Milliseconds())
}

func printTestMetrics(samples []*types.Sample) {
	for _, sample := range samples {
		printTestMetric(sample)
	}
}

// printTestMetric print metric to stdout, only used in test mode
func printTestMetric(sample *types.Sample) {
	fmt.Println(formatTestMetric(sample))
}

func formatTestMetric(sample *types.Sample) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("%d", sample.Timestamp.Unix()))
	sb.WriteString(" ")
	sb.WriteString(sample.Timestamp.Format("15:04:05"))
	sb.WriteString(" ")
	sb.WriteString(sample.Metric)

	arr := make([]string, 0, len(sample.Labels))
	for key, val := range sample.Labels {
		arr = append(arr, fmt.Sprintf("%s=%v", key, val))
	}

	sort.Strings(arr)

	for _, pair := range arr {
		sb.WriteString(" ")
		sb.WriteString(pair)
	}

	sb.WriteString(" ")
	sb.WriteString(fmt.Sprint(sample.Value))
	return sb.String()
}
