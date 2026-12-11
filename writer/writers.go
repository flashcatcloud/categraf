package writer

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/types"
)

// Writers manage all writers and metric queue
type (
	Writers struct {
		writerMap map[string]Writer
		queue     *types.SafeListLimited[*prompb.TimeSeries]
		sync.Mutex

		Snapshot
	}

	Snapshot struct {
		FailCount  uint64
		FailTotal  uint64
		TotalCount uint64

		QueueSize uint64
	}
)

var writers *Writers

// newWriterFunc builds a writer; tests replace it.
var newWriterFunc = newWriter

func InitWriters() error {
	writerMap := map[string]Writer{}
	// list keeps every writer; writerMap keeps the last one per URL, which
	// is what the synchronous path has always used.
	var list []Writer
	opts := config.Config.Writers
	for _, opt := range opts {
		writer, err := newWriterFunc(opt)
		if err != nil {
			return err
		}
		writerMap[opt.Url] = writer
		list = append(list, writer)
	}

	writers = &Writers{
		writerMap: writerMap,
		queue:     types.NewSafeListLimited[*prompb.TimeSeries](config.Config.WriterOpt.ChanSize),
	}

	p, err := setupPersist(list)
	if err != nil {
		return err
	}
	if p != nil {
		p.registerMetrics(prometheus.DefaultRegisterer)
		persist = p
		p.start()
	}

	go writers.LoopRead()
	return nil
}

// setupPersist opens the writer queues when writer_opt.persist is enabled.
// Test mode (--test) only prints metrics, so it must not open, lock or replay
// the queues of a running instance.
func setupPersist(list []Writer) (*persistState, error) {
	pc := config.Config.WriterOpt.Persist
	if !pc.Enable {
		return nil, nil
	}
	if config.Config.TestMode {
		log.Println("I! test mode: writer_opt.persist is ignored, the writer queues are not opened")
		return nil, nil
	}
	return newPersistState(list, pc, config.Config.WriterOpt.Batch)
}

func (ws *Writers) LoopRead() {
	for {
		if persist != nil && persist.loopStop.Load() {
			close(persist.loopDone)
			return
		}
		series := ws.queue.PopBackN(config.Config.WriterOpt.Batch)
		if len(series) == 0 {
			time.Sleep(time.Millisecond * 100)
			continue
		}

		items := make([]prompb.TimeSeries, len(series))
		for i := 0; i < len(series); i++ {
			items[i] = *series[i]
		}

		WriteTimeSeries(items)
	}
}

// WriteSamples convert samples to []prompb.TimeSeries and batch write to queue
func WriteSamples(samples []*types.Sample) {
	if len(samples) == 0 {
		return
	}
	if config.Config.TestMode {
		printTestMetrics(samples)
		return
	}
	if config.Config.DebugMode {
		printTestMetrics(samples)
	}

	items := make([]*prompb.TimeSeries, 0, len(samples))
	for _, sample := range samples {
		item := sample.ConvertTimeSeries(config.Config.Global.Precision)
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
	success := writers.queue.PushFrontN(items)
	l := writers.queue.Len()
	if !success {
		log.Printf("E! write %d samples failed, please increase queue size(%d)", len(items), l)
	}
	go snapshot(uint64(len(items)), uint64(l), success)
}

func snapshot(count, size uint64, success bool) {
	writers.Lock()
	defer writers.Unlock()
	writers.TotalCount += count
	writers.QueueSize = size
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
	for key := range writers.writerMap {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			writers.writerMap[key].Write(timeSeries)
		}(key)
	}
	wg.Wait()
	if config.Config.DebugMode {
		log.Println("D!, write", len(timeSeries), "time series to all writers, cost:",
			time.Since(now).Milliseconds(), "ms")
	}
}

func printTestMetrics(samples []*types.Sample) {
	for _, sample := range samples {
		printTestMetric(sample)
	}
}

// printTestMetric print metric to stdout, only used in debug/test mode
func printTestMetric(sample *types.Sample) {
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

	fmt.Println(sb.String())
}
