package writer

import (
	"errors"
	"reflect"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/types"
)

func buildWriters(opts []config.WriterOption, live []Writer) ([]Writer, error) {
	list := make([]Writer, 0, len(opts))
next:
	for _, opt := range opts {
		if strings.HasPrefix(opt.Url, "https:") {
			opt.UseTLS = true
		}
		for _, w := range live {
			if reflect.DeepEqual(w.Opts, opt) {
				list = append(list, w)
				continue next
			}
		}
		w, err := newWriterFunc(opt)
		if err != nil {
			return nil, err
		}
		list = append(list, w)
	}
	return list, nil
}

// PrepareReload opens new directories before publication. The caller serializes
// reloads and calls finish exactly once, after the other modules have applied.
func PrepareReload(next *config.ConfigType) (finish func(commit bool), err error) {
	if writers == nil {
		return nil, errors.New("writers not initialized")
	}
	var live []Writer
	existing := map[string]*persistSender{}
	if persist != nil {
		for _, s := range persist.senders {
			existing[s.queue] = s
			live = append(live, s.w)
		}
	} else {
		for _, s := range writers.memory {
			live = append(live, *s.client.Load())
		}
	}
	list, err := buildWriters(next.Writers, live)
	if err != nil {
		return nil, err
	}
	opts := next.WriterOpt
	if persist == nil {
		return func(commit bool) {
			if commit {
				writers.replaceMemory(list, opts, removalTimeout)
			}
		}, nil
	}
	target, err := preparePersist(list, opts.Persist, opts.Batch, existing)
	if err != nil {
		return nil, err
	}
	return func(commit bool) {
		if !commit {
			target.discard(existing)
			return
		}
		persist.replace(target, opts)
	}, nil
}

// Only newly opened queues belong to a failed preparation.
func (p *persistState) discard(existing map[string]*persistSender) {
	for _, s := range p.senders {
		prev := existing[s.queue]
		if prev == s {
			continue
		}
		s.cancel()
		if prev == nil {
			s.closeQueue()
		}
	}
}

func (p *persistState) replace(target *persistState, opts config.WriterOpt) {
	p.intake.Lock()
	defer p.intake.Unlock()
	// Drain accepted samples and partial blocks to their original owners.
	for writers.dispatch() {
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushAllLocked()
	used := make(map[string]bool)
	toStart := make(map[*persistSender]bool)
	for _, s := range target.senders {
		used[s.queue] = true
		toStart[s] = true
	}
	for _, s := range p.senders {
		if toStart[s] {
			delete(toStart, s)
			continue
		}
		close(s.stop)
		s.cancel()
		<-s.done
		s.w.closeIdle()
		s.unregisterMetrics()
		if !used[s.queue] {
			s.closeQueue()
		}
	}
	p.senders, p.batch = target.senders, target.batch
	writers.queue = types.NewSafeListLimited[*prompb.TimeSeries](opts.ChanSize)
	if p.interval != target.interval {
		p.interval = target.interval
		p.ticker.Reset(p.interval)
	}
	for _, s := range p.senders {
		if toStart[s] {
			s.q.Reconfigure(s.options)
			s.registerMetrics(prometheus.DefaultRegisterer)
			go s.run()
		}
	}
	reportOrphanQueues(opts.Persist.DataDir, used)
}
