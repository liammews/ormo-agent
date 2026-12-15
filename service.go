package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kardianos/service"
)

type agentProgram struct {
	cfg    Config
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (p *agentProgram) Start(_ service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.runLoop(ctx)
	}()
	return nil
}

func (p *agentProgram) Stop(_ service.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
	return nil
}

func (p *agentProgram) runLoop(ctx context.Context) {
	collector := NewCollector(p.cfg)
	sender := NewSender(p.cfg)

	log.Printf("ormo-agent %s starting (device=%s endpoint=%s interval=%s)",
		AgentVersion, p.cfg.DeviceID, p.cfg.Endpoint, p.cfg.Interval)
	// For `ormo-agent update`, which is run by hand and doesn't know the server. Only
	// the service records these: a copy run in a terminal shares its state dir, and
	// mustn't swap the service's server for its own.
	if !p.cfg.Once && !inTerminal() {
		saveEndpoint(p.cfg.StateDir, p.cfg.Endpoint)
		markStarted(p.cfg.StateDir)
	}

	// Short warm-up so the first CPU percent delta is meaningful.
	select {
	case <-time.After(350 * time.Millisecond):
	case <-ctx.Done():
		return
	}

	packages := NewPackageChecker()
	checks := NewCheckRunner()
	defer checks.Stop()
	settings := defaultCollection
	configuredInterval := clampInterval(p.cfg.Interval)
	currentInterval := configuredInterval
	var ticker *time.Ticker

	firstDelivered := false
	codeTried := false
	sendOnce := func() {
		collector.SetCollection(settings)
		packages.Tick(ctx, settings.Packages)
		payload := collector.Collect(ctx)
		payload.Packages = packages.Take()
		if !settings.Packages {
			payload.Packages = nil
		}
		if !p.cfg.NoChecks {
			payload.CheckResults = checks.Take(50)
		}
		reply, err := sender.Send(ctx, payload)
		if reply != nil {
			if reply.Collect != nil {
				settings = *reply.Collect
			}
			if !p.cfg.NoChecks {
				checks.Sync(ctx, reply.Checks)
			}
			if next, changed := resolveServerInterval(configuredInterval, currentInterval, reply.IntervalSec); changed {
				currentInterval = next
				if ticker != nil {
					ticker.Reset(currentInterval)
				}
				log.Printf("heartbeat interval adjusted to %s by server", currentInterval)
			}
		}
		if err != nil && !codeTried {
			if tried, enrolErr := reenrolIfRejected(&p.cfg, nil, err); tried {
				codeTried = true
				if enrolErr != nil {
					log.Printf("token rejected, and the install code didn't work either: %v", enrolErr)
				} else {
					sender.SetToken(p.cfg.Token)
					log.Printf("token rejected; enrolled again with the install code")
				}
			}
		}
		if err != nil {
			packages.Retry(payload.Packages)
			if !isPermanentHTTPError(err) {
				checks.Retry(payload.CheckResults)
			}
			log.Printf("heartbeat send error: %v", err)
		} else if !firstDelivered {
			firstDelivered = true
			log.Printf("first heartbeat delivered ok (device=%s containers=%d disks=%d)",
				payload.DeviceID, len(payload.Containers), len(payload.Disks))
		}
	}

	sendOnce()
	if p.cfg.Once {
		return
	}

	ticker = time.NewTicker(currentInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("ormo-agent stopping")
			return
		case <-ticker.C:
			sendOnce()
		}
	}
}

// serviceConfig is the service the install script sets up: a system service when run
// as root, otherwise one for this user.
func serviceConfig(cfg Config) *service.Config {
	return serviceConfigFor(cfg, os.Geteuid() != 0)
}

func serviceConfigFor(cfg Config, user bool) *service.Config {
	svcCfg := &service.Config{
		Name:        "ormo-agent",
		DisplayName: "Ormo Monitor Agent",
		Description: "Lightweight telemetry agent for ormo-monitor.",
		Option: service.KeyValue{
			"UserService": user,
			"KeepAlive":   true,
			"RunAtLoad":   true,
		},
	}
	// Never the token: service definitions are world-readable, and so are a running
	// process's arguments. The service reads it from <state-dir>/token instead.
	svcCfg.Arguments = serviceArguments(cfg)
	return svcCfg
}

// newAgentService is the installed service, for `ormo-agent update` to restart.
func newAgentService(cfg Config) (service.Service, error) {
	return service.New(&agentProgram{cfg: cfg}, serviceConfig(cfg))
}

func restartService(svc service.Service) error {
	if _, installed := serviceStatus(svc); !installed {
		return errNoService
	}
	return svc.Restart()
}

// serviceStatus reports whether the service is installed, and its state. An error
// other than "not installed" usually means there's no service manager to ask (a
// container, or SysV's `service` command missing), so it counts as not installed.
// The exception is a systemd unit in the failed state, which is installed.
func serviceStatus(svc service.Service) (service.Status, bool) {
	status, err := svc.Status()
	switch {
	case err == nil:
		return status, true
	case errors.Is(err, service.ErrNotInstalled):
		return service.StatusUnknown, false
	default:
		return service.StatusUnknown, strings.Contains(err.Error(), "failed state")
	}
}

func runService(cfg Config) error {
	isUserService := os.Geteuid() != 0
	prog := &agentProgram{cfg: cfg}
	svc, err := service.New(prog, serviceConfig(cfg))
	if err != nil {
		return err
	}

	if cfg.ServiceAction == "install" {
		// Enrol only once the service can actually be installed, so a machine
		// without a service manager doesn't spend the one-time install code.
		if err := enrolForInstall(&cfg, nil); err != nil {
			return err
		}
		log.Printf("token saved in %s (readable by this user only)", tokenPath(cfg.StateDir))
		saveEndpoint(cfg.StateDir, cfg.Endpoint)
	}

	if cfg.ServiceAction != "" {
		if cfg.ServiceAction == "install" && isUserService && runtime.GOOS == "darwin" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				_ = os.MkdirAll(filepath.Join(home, "Library", "LaunchAgents"), 0o755)
			}
		}
		if err := service.Control(svc, cfg.ServiceAction); err != nil {
			return err
		}
		scope := "system"
		if isUserService {
			scope = "user"
		}
		log.Printf("ormo-agent %s service %q succeeded", scope, cfg.ServiceAction)
		return nil
	}

	if cfg.Once {
		prog.runLoop(context.Background())
		return nil
	}

	return svc.Run()
}

func serviceArguments(cfg Config) []string {
	var args []string
	if cfg.Endpoint != "" {
		args = append(args, "-endpoint", cfg.Endpoint)
	}
	args = append(args, "-state-dir", cfg.StateDir, "-interval", cfg.Interval.String())
	if cfg.NoChecks {
		args = append(args, "-no-checks")
	}
	return args
}
