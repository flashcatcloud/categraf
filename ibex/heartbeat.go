//go:build !no_ibex

package ibex

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/ibex/client"
	"flashcat.cloud/categraf/ibex/types"
	"flashcat.cloud/categraf/pkg/logx"
)

const shutdownTimeout = 10 * time.Second

var lifecycle struct {
	sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// heartbeatCron reads the interval before each wait, so a reload applies it
// from the next report on.
func heartbeatCron(ctx context.Context) {
	logx.Info("ibex agent start rolling request Server.Report.")
	for {
		ib := applied.Load()
		if ib == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(ib.Interval)):
			heartbeat(ctx)
		}
	}
}

// applied is the [ibex] section the running agent uses. During a reload the
// snapshot already holds the candidate, which ibex may never apply when
// another module fails and the reload rolls back.
var applied atomic.Pointer[config.IbexConfig]

// use applies the [ibex] section and address family of c.
func use(c *config.ConfigType) {
	ib := *c.Ibex
	applied.Store(&ib)
	family, err := config.NetworkFamilyOf(c.Global)
	if err != nil {
		family = config.CurrentNetworkFamily()
	}
	client.Configure(&client.Settings{Servers: ib.Servers, Family: family.MustModule(config.ModuleAgentIbex)})
}

// current returns the applied section, or the snapshot's when ibex is not
// running, as for tasks restored by tests.
func current() *config.IbexConfig {
	if ib := applied.Load(); ib != nil {
		return ib
	}
	if c := config.Config.Load(); c != nil {
		return c.Ibex
	}
	return nil
}

// Reconfigure applies a changed [ibex] section to the running agent without
// interrupting tasks. A new server list or address family takes effect on
// the next connection, and running tasks keep the meta_dir they started with.
func Reconfigure(_, next *config.ConfigType) {
	if next.Ibex == nil {
		return
	}
	prev := applied.Load()
	use(next)
	if prev == nil || !slices.Equal(prev.Servers, next.Ibex.Servers) {
		logx.Infof("ibex servers changed to %v", next.Ibex.Servers)
	}
}

func heartbeat(ctx context.Context) {
	ident := config.Config.Load().GetHostname()
	req := types.ReportRequest{
		Ident:       ident,
		ReportTasks: Locals.ReportTasks(),
	}

	var resp types.ReportResponse

	err := client.CallContext(ctx, "Server.Report", req, &resp)

	if err != nil {
		logx.Errorf("rpc call Server.Report fail: %v", err)
		client.CloseCli()
		return
	}

	if resp.Message != "" {
		logx.Errorf("error from server: %v", resp.Message)
		return
	}
	if ctx.Err() != nil {
		return
	}

	assigned := make(map[int64]struct{})

	if resp.AssignTasks != nil {
		count := len(resp.AssignTasks)
		for i := 0; i < count; i++ {
			at := resp.AssignTasks[i]
			assigned[at.Id] = struct{}{}
			Locals.AssignTask(at)
		}
	}

	if len(assigned) > 0 {
		logx.Infof("assigned tasks: %v", mapKeys(assigned))
	}

	Locals.Clean(assigned)
}

func mapKeys(m map[int64]struct{}) []int64 {
	lst := make([]int64, 0, len(m))
	for k := range m {
		lst = append(lst, k)
	}
	return lst
}

func Start() {
	lifecycle.Lock()
	if lifecycle.cancel != nil {
		lifecycle.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	lifecycle.cancel = cancel
	lifecycle.done = done
	lifecycle.Unlock()

	// Start runs while the snapshot holds the configuration being applied.
	use(config.Config.Load())
	Locals.StartAccepting()
	logx.Infof("ibex servers: %v", applied.Load().Servers)
	go func() {
		defer close(done)
		heartbeatCron(ctx)
	}()
}

func Stop() {
	started := time.Now()
	lifecycle.Lock()
	cancel := lifecycle.cancel
	done := lifecycle.done
	lifecycle.cancel = nil
	lifecycle.done = nil
	lifecycle.Unlock()
	if cancel != nil {
		cancel()
	}
	// Re-enabling must connect to the servers configured then.
	defer func() {
		client.Configure(nil)
		applied.Store(nil)
	}()

	Locals.StopAll(shutdownTimeout)
	if done == nil {
		return
	}
	remaining := shutdownTimeout - time.Since(started)
	if remaining <= 0 {
		return
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logx.Warn("timed out waiting for ibex heartbeat worker during shutdown")
	}
}
