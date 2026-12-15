package main

import (
	"flag"
	"fmt"
	"log"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/chai2010/winsvc"
	"github.com/kardianos/service"
	"github.com/toolkits/pkg/net/tcpx"
	"github.com/toolkits/pkg/runner"

	"flashcat.cloud/categraf/agent"
	agentInstall "flashcat.cloud/categraf/agent/install"
	agentUpdate "flashcat.cloud/categraf/agent/update"
	"flashcat.cloud/categraf/api"
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/pkg/osx"
	"flashcat.cloud/categraf/writer"
)

var (
	appPath      string
	configDir    = flag.String("configs", osx.GetEnv("CATEGRAF_CONFIGS", "conf"), "Specify configuration directory.(env:CATEGRAF_CONFIGS)")
	debugMode    = flag.Bool("debug", false, "Is debug mode?")
	debugLevel   = flag.Int("debug-level", 0, "debug level")
	testMode     = flag.Bool("test", false, "Is test mode? print metrics to stdout")
	interval     = flag.Int64("interval", 0, "Global interval(unit:Second)")
	showVersion  = flag.Bool("version", false, "Show version.")
	inputFilters = flag.String("inputs", "", "e.g. cpu:mem:system")
	install      = flag.Bool("install", false, "Install categraf service")
	remove       = flag.Bool("remove", false, "Remove categraf service")
	start        = flag.Bool("start", false, "Start categraf service")
	stop         = flag.Bool("stop", false, "Stop categraf service")
	status       = flag.Bool("status", false, "Show categraf service status")
	update       = flag.Bool("update", false, "Update categraf binary")
	updateFile   = flag.String("update_url", "", "new version for categraf to download")
	updateFamily = flag.String("ip-family", "", "address family for --update downloads: auto, ipv4 or ipv6; unset follows PREFER_IPV4_STACK")
	userMode     = flag.Bool("user", false, "Install categraf service with user mode")
)

func init() {
	// change to current dir
	var err error
	if appPath, err = winsvc.GetAppPath(); err != nil {
		log.Fatal(err)
	}
	if err := os.Chdir(filepath.Dir(appPath)); err != nil {
		log.Fatal(err)
	}
}

func main() {
	flag.Parse()

	if *showVersion {
		fmt.Println(config.Version)
		os.Exit(0)
	}
	if *install || *remove || *start || *stop || *status || *update {
		err := serviceProcess()
		if err != nil {
			log.Println("E!", err)
		}
		return
	}

	// Queue reloads during config loading, WaitHosts and module startup.
	signal.Notify(reloads, syscall.SIGHUP)
	defer signal.Stop(reloads)

	// init configs
	if err := config.InitConfig(*configDir, *debugLevel, *debugMode, *testMode, *interval, *inputFilters); err != nil {
		log.Fatalln("F! failed to init config:", err)
	}

	doOSsvc()
	printEnv()

	initWriters()

	api.Start()

	tcpx.WaitHosts()
	ag, err := agent.NewAgent()
	if err != nil {
		fmt.Println("F! failed to init agent:", err)
		os.Exit(-1)
	}
	runAgent(ag)
	if writer.PersistEnabled() {
		// Stop intake first, then let producers finish, then persist what they
		// produced: requests answered with 2xx and gathers in progress must
		// reach the writer queues before they are closed.
		api.Shutdown(shutdownHTTPTimeout)
		ag.WaitStopped(shutdownGatherTimeout)
		writer.Close()
	}
}

const (
	shutdownHTTPTimeout   = 5 * time.Second
	shutdownGatherTimeout = 10 * time.Second
)

func initWriters() {
	if err := writer.InitWriters(); err != nil {
		log.Fatalln("F! failed to init writer:", err)
	}
}

// Keep at most one pending reload, independently of shutdown signals.
var reloads = make(chan os.Signal, 1)

func handleSignal(ag *agent.Agent) {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(stop)
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)
	sig := serveSignals(stop, reloads, ag.Reload)
	log.Println("I! received signal:", sig.String())
	ag.Stop()
	log.Println("I! exited")
}

func serveSignals(stop, reload <-chan os.Signal, apply func() error) os.Signal {
	for {
		select {
		case sig := <-stop:
			return sig
		case <-reload:
			// Give shutdown priority when both channels became ready during apply.
			select {
			case sig := <-stop:
				return sig
			default:
				_ = apply()
			}
		}
	}
}

func printEnv() {
	runner.Init()
	log.Println("I! runner.binarydir:", runner.Cwd)
	log.Println("I! runner.hostname:", runner.Hostname)
	log.Println("I! runner.fd_limits:", runner.FdLimits())
	log.Println("I! runner.vm_limits:", runner.VMLimits())
}

type program struct{}

func (p *program) Start(s service.Service) error {
	return nil
}

func (p *program) Stop(s service.Service) error {
	return nil
}

func serviceProcess() error {
	svcConfig := agentInstall.ServiceConfig(*userMode)
	prg := &program{}
	s, err := service.New(prg, svcConfig)
	if err != nil {
		fmt.Println("generate categraf service error " + err.Error())
		return nil
	}

	if *stop {
		if sts, err := s.Status(); err != nil {
			log.Println("W! show categraf service status failed:", err)
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! categraf service status: running")
			case service.StatusStopped:
				log.Println("I! categraf service status: stopped")
			default:
				log.Println("I! categraf service status: unknown")
			}
		}
		if err := s.Stop(); err != nil {
			log.Println("E! stop categraf service failed:", err)
		} else {
			log.Println("I! stop categraf service ok")
		}
		return nil
	}

	if *remove {
		if sts, err := s.Status(); err != nil {
			log.Println("W! show categraf service status failed:", err)
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! categraf service status: running")
			case service.StatusStopped:
				log.Println("I! categraf service status: stopped")
			default:
				log.Println("I! categraf service status: unknown")
			}
		}
		if err := s.Stop(); err != nil {
			log.Println("W! stop categraf service failed:", err)
		} else {
			log.Println("I! stop categraf service ok")
		}
		if err := s.Uninstall(); err != nil {
			log.Println("E! remove categraf service failed:", err)
		} else {
			log.Println("I! remove categraf service ok")
		}
		return nil
	}

	if *install {
		if sts, err := s.Status(); err != nil {
			log.Println("W! show categraf service status failed:", err)
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! categraf service status: running")
			case service.StatusStopped:
				log.Println("I! categraf service status: stopped")
			default:
				log.Println("I! categraf service status: unknown")
			}
		}
		if err := s.Install(); err != nil {
			log.Println("E! install categraf service failed:", err)
		} else {
			log.Println("I! install categraf service ok")
		}
		return nil
	}

	if *start {
		if sts, err := s.Status(); err != nil {
			log.Println("W! show categraf service status failed:", err)
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! categraf service status: running")
			case service.StatusStopped:
				log.Println("I! categraf service status: stopped")
			default:
				log.Println("I! categraf service status: unknown")
			}
		}
		if err := s.Start(); err != nil {
			log.Println("E! start categraf service failed:", err)
		} else {
			log.Println("I! start categraf service ok")
		}
		return nil
	}
	if *status {
		if sts, err := s.Status(); err != nil {
			log.Println("E! show categraf service status failed:", err)
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! show categraf service status: running")
			case service.StatusStopped:
				log.Println("I! show categraf service status: stopped")
			default:
				log.Println("I! show categraf service status: unknown")
			}
		}

		return nil
	}
	if *update {
		if *updateFile == "" {
			return fmt.Errorf("please input update_url")
		}
		if sts, err := s.Status(); err != nil {
			if strings.Contains(err.Error(), "not installed") {
				log.Println("E! update only support mode that running in service mode")
			}
			return nil
		} else {
			switch sts {
			case service.StatusRunning:
				log.Println("I! categraf service status: running, version:", config.Version)
			case service.StatusStopped:
				log.Println("I! categraf service status: stopped, version:", config.Version)
			default:
				log.Println("I! categraf service status: unknown, version:", config.Version)
			}
		}
		policy, err := updatePolicy()
		if err != nil {
			return err
		}
		err = agentUpdate.Update(*updateFile, policy)
		if err != nil {
			log.Println("E! update categraf failed:", err)
			return nil
		}
		err = s.Restart()
		if err != nil {
			log.Println("E! restart categraf failed:", err)
			return nil
		}
		log.Println("I! update categraf success")
	}
	return nil
}

// updatePolicy resolves the agent.upgrade policy for --update, which runs
// without loading config.toml: --ip-family, then PREFER_IPV4_STACK.
func updatePolicy() (netx.FamilyPolicy, error) {
	var value *string
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "ip-family" {
			value = updateFamily
		}
	})
	policy, err := netx.ResolveFamily(netx.EnvPolicy(), netx.FamilyScope{Source: netx.SourceModule, Value: value})
	if err != nil {
		return policy, fmt.Errorf("--ip-family: %w", err)
	}
	return policy, nil
}
