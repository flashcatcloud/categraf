//go:build windows

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/chai2010/winsvc"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"

	"flashcat.cloud/categraf/agent"
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logoutput"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/pprof"
)

var (
	pprofStart          uint32
	flagWinSvcName      = flag.String("win-service-name", "categraf", "Set windows service name")
	flagWinSvcDesc      = flag.String("win-service-desc", "Categraf", "Set windows service description")
	flagWinSvcInstall   = flag.Bool("win-service-install", false, "Install windows service")
	flagWinSvcUninstall = flag.Bool("win-service-uninstall", false, "Uninstall windows service")
	flagWinSvcStart     = flag.Bool("win-service-start", false, "Start windows service")
	flagWinSvcStop      = flag.Bool("win-service-stop", false, "Stop windows service")
)

func runAgent(ag *agent.Agent) {
	if !winsvc.IsAnInteractiveSession() {
		logoutput.SetFileFallback("categraf.log")
		logoutput.Init(config.Config.Load().Log)

		if err := runService(ag); err != nil {
			logx.Fatalf("failed to run windows service: %v", err)
		}
		return
	}

	ag.Start()
	go profile()
	handleSignal(ag)
}

// runService runs the agent under the service manager. It writes the same
// events as winsvc.RunAsService did, under the event source that
// winsvc.InstallService registers, for those who watch the event log.
func runService(ag *agent.Agent) error {
	name := *flagWinSvcName
	elog, err := eventlog.Open(name)
	if err != nil {
		// Run anyway: the event log only mirrors start and stop.
		logx.Warnf("cannot open windows event log source %s: %v", name, err)
	} else {
		defer elog.Close()
	}
	event := func(failed bool, msg string) {
		if elog == nil {
			return
		}
		if failed {
			_ = elog.Error(1, msg)
		} else {
			_ = elog.Info(1, msg)
		}
	}
	event(false, fmt.Sprintf("winsvc.RunAsService: starting %s service", name))
	if err := svc.Run(name, &winService{ag: ag}); err != nil {
		event(true, fmt.Sprintf("%s service failed: %v", name, err))
		return err
	}
	event(false, fmt.Sprintf("winsvc.RunAsService: %s service stopped", name))
	return nil
}

// paramChangeSource is the reload trigger reported for the service control
// "sc control <name> paramchange".
const paramChangeSource = "paramchange"

type winService struct{ ag *agent.Agent }

// stopWaitHint is the progress interval reported to the service manager
// while the agent stops.
const stopWaitHint = 10 * time.Second

// Execute serves the service control requests. The service manager only
// delivers paramchange because the service accepts it, and only from callers
// granted SERVICE_PAUSE_CONTINUE on the service, which the default service
// ACL gives to administrators and SYSTEM. Pause and continue are not accepted.
func (s *winService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptParamChange
	changes <- svc.Status{State: svc.StartPending}
	changes <- svc.Status{State: svc.Running, Accepts: accepts}

	// Reload outside the control loop so the service manager is never blocked,
	// and merge requests that arrive while one is pending.
	reload := make(chan struct{}, 1)
	stopping, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.ag.Start()
		for {
			select {
			case <-stopping:
				return
			case <-reload:
				// select picks randomly when a stop is also pending.
				select {
				case <-stopping:
					return
				default:
				}
				_ = s.ag.ReloadFrom(paramChangeSource)
			}
		}
	}()

loop:
	for c := range r {
		switch c.Cmd {
		case svc.Interrogate:
			changes <- c.CurrentStatus
		case svc.Stop, svc.Shutdown:
			break loop
		case svc.ParamChange:
			select {
			case reload <- struct{}{}:
			default:
			}
		default:
			logx.Warnf("unexpected windows service control request: %d", c.Cmd)
		}
	}
	// An in-flight reload and the module shutdown can both take a while.
	// Keep reporting progress so the service manager does not give up.
	status := svc.Status{State: svc.StopPending, WaitHint: uint32(2 * stopWaitHint / time.Millisecond)}
	changes <- status
	close(stopping)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-done
		s.ag.Stop()
	}()
	progress := time.NewTicker(stopWaitHint)
	defer progress.Stop()
	for {
		select {
		case <-stopped:
			return false, 0
		case <-progress.C:
			status.CheckPoint++
			changes <- status
		case c, ok := <-r:
			if !ok {
				r = nil
			} else if c.Cmd == svc.Interrogate {
				changes <- status
			}
		}
	}
}

func doOSsvc() {
	// install service
	if *flagWinSvcInstall {
		if err := winsvc.InstallService(appPath, *flagWinSvcName, *flagWinSvcDesc); err != nil {
			logx.Fatalf("failed to install service: %v error: %v", *flagWinSvcName, err)
		}
		fmt.Println("done")
		os.Exit(0)
	}

	// uninstall service
	if *flagWinSvcUninstall {
		if err := winsvc.RemoveService(*flagWinSvcName); err != nil {
			logx.Fatalf("failed to uninstall service: %v error: %v", *flagWinSvcName, err)
		}
		fmt.Println("done")
		os.Exit(0)
	}

	// start service
	if *flagWinSvcStart {
		if err := winsvc.StartService(*flagWinSvcName); err != nil {
			logx.Fatalf("failed to start service: %v error: %v", *flagWinSvcName, err)
		}
		fmt.Println("done")
		os.Exit(0)
	}

	// stop service
	if *flagWinSvcStop && runtime.GOOS == "windows" {
		if err := winsvc.StopService(*flagWinSvcName); err != nil {
			logx.Fatalf("failed to stop service: %v error: %v", *flagWinSvcName, err)
		}
		fmt.Println("done")
		os.Exit(0)
	}
}

func profile() {
	// TODO: replace with windows event
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			file := filepath.Join(config.Config.Load().ConfigDir, ".pprof")
			if _, err := os.Stat(file); err == nil {
				if !atomic.CompareAndSwapUint32(&pprofStart, 0, 1) {
					return
				}
				go pprof.Go()
			}
		}
	}
}
