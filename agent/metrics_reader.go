package agent

import (
	"crypto/sha256"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/runtimex"
	"flashcat.cloud/categraf/types"
	"flashcat.cloud/categraf/writer"
)

type InputReader struct {
	inputName       string
	checksum        [sha256.Size]byte
	localFiles      []cfg.ConfigWithFormat
	initKey         string
	input           inputs.Input
	quitChan        chan struct{}
	done            chan struct{} // closed when startInput returns
	runCounter      uint64
	intervalChanged chan struct{}
	waitGroup       sync.WaitGroup
	// lastStart is when the latest gather began, in Unix nanoseconds. A
	// replacement reader starts with the value of the reader it replaces.
	lastStart atomic.Int64

	// failedChecksum and failedInitKey identify the last local edit that
	// failed to replace this exclusive input, which was then restored.
	failedChecksum [sha256.Size]byte
	failedInitKey  string
}

func newInputReader(inputName string, in inputs.Input) *InputReader {
	return &InputReader{
		inputName:       inputName,
		intervalChanged: make(chan struct{}, 1),
		input:           in,
		quitChan:        make(chan struct{}, 1),
		done:            make(chan struct{}),
	}
}

func (r *InputReader) Stop() {
	r.quitChan <- struct{}{}
	if inputs.IsExclusive(r.input) {
		// In particular, no DCGM gather may use the library during cleanup.
		<-r.done
	}
	inputs.MayDrop(r.input)
}

func (r *InputReader) interval() time.Duration {
	if r.input.GetInterval() > 0 {
		return time.Duration(r.input.GetInterval())
	}
	return config.GetInterval()
}

func (r *InputReader) startInput() {
	defer close(r.done)
	interval := r.interval()
	if si, ok := r.input.(inputs.ServiceInput); ok {
		slist := types.NewSampleList()
		err := si.Start(slist)
		if err != nil {
			log.Printf("I! startInput err:%v", err)
			return
		}
	}
	// Continue the schedule of a replaced reader: gathering at once would
	// add a sample to the current interval.
	var start time.Time
	var first time.Duration
	if last := r.lastStart.Load(); last != 0 {
		start = time.Unix(0, last)
		first = min(max(0, interval-time.Since(start)), interval)
	}
	timer := time.NewTimer(first)
	defer timer.Stop()

	for {
		select {
		case <-r.quitChan:
			close(r.quitChan)
			return
		case <-r.intervalChanged:
			if r.input.GetInterval() <= 0 {
				interval = config.GetInterval()
				timer.Reset(max(0, interval-time.Since(start)))
			}
		case <-timer.C:
			start = time.Now()
			r.lastStart.Store(start.UnixNano())
			if config.Config.Load().DebugMode {
				log.Println("D!", r.inputName, ": before gather once")
			}

			r.gatherOnce()

			if config.Config.Load().DebugMode {
				log.Println("D!", r.inputName, ": after gather once,", "duration:", time.Since(start))
			}

			next := interval - time.Since(start)
			if next < 0 {
				next = 0
			}
			timer.Reset(next)
		}
	}
}

func (r *InputReader) gatherOnce() {
	defer func() {
		if rc := recover(); rc != nil {
			log.Println("E!", r.inputName, ": gather metrics panic:", r, string(runtimex.Stack(3)))
		}
	}()

	snapshot := config.Config.Load()
	// plugin level, for system plugins
	slist := types.NewSampleList()
	inputs.MayGather(r.input, slist)
	forward(r.input, slist, snapshot)

	instances := inputs.MayGetInstances(r.input)
	if len(instances) == 0 {
		return
	}

	concurrency := snapshot.Concurrency()
	concurrencyLimiter := make(chan struct{}, concurrency)

	atomic.AddUint64(&r.runCounter, 1)

	for i := 0; i < len(instances); i++ {
		if !instances[i].Initialized() {
			continue
		}
		concurrencyLimiter <- struct{}{}
		r.waitGroup.Add(1)
		go func(ins inputs.Instance) {
			defer func() {
				r.waitGroup.Done()
				<-concurrencyLimiter
			}()

			it := ins.GetIntervalTimes()
			if it > 0 {
				counter := atomic.LoadUint64(&r.runCounter)
				if counter%uint64(it) != 0 {
					return
				}
			}

			insList := types.NewSampleList()
			inputs.MayGather(ins, insList)
			forward(ins, insList, snapshot)
		}(instances[i])
	}

	r.waitGroup.Wait()
}

func forward(input interface {
	Process(*types.SampleList) *types.SampleList
}, slist *types.SampleList, c *config.ConfigType) {
	if processor, ok := input.(interface {
		ProcessWithConfig(*types.SampleList, *config.ConfigType) *types.SampleList
	}); ok {
		slist = processor.ProcessWithConfig(slist, c)
	} else {
		slist = input.Process(slist)
	}
	if slist == nil {
		return
	}
	arr := slist.PopBackAll()
	writer.WriteSamplesWithConfig(arr, c)
}
