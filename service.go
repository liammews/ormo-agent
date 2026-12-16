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
	"sync/atomic"
	"time"

	"github.com/kardianos/service"
)

type agentProgram struct {
	cfg    Config
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// Set while running as the service: records a clean stop, to tell a crash from a
	// shutdown at the next start.
	boot *BootTracker
	// The running loop's check runner, for tests.
	checks atomic.Pointer[CheckRunner]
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
	// First, before waiting on anything: a shutdown doesn't wait long. Windows says
	// when it's shutting down (Shutdown below), so there a plain stop isn't noted, and
	// a crash after someone stops the service still counts as a crash.
	if p.boot != nil && runtime.GOOS != "windows" {
		p.boot.Stopping()
	}
	return p.stop()
}

// Shutdown is called instead of Stop when Windows shuts down or restarts.
func (p *agentProgram) Shutdown(_ service.Service) error {
	if p.boot != nil {
		p.boot.Stopping()
	}
	return p.stop()
}

// How long a stop waits for the heartbeat loop to finish before the process exits
// anyway. Well inside systemd's 90 seconds, so a stop is never a SIGKILL.
var stopTimeout = 10 * time.Second

func (p *agentProgram) stop() error {
	if p.cancel != nil {
		p.cancel()
	}
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopTimeout):
		log.Printf("ormo-agent: still busy %s after being told to stop; stopping anyway", stopTimeout)
	}
	return nil
}

// isInteractive reports whether someone started the agent in a terminal; tests swap it.
var isInteractive = inTerminal

func (p *agentProgram) runLoop(ctx context.Context) {
	collector := NewCollector(p.cfg)
	sender := NewSender(p.cfg)

	log.Printf("ormo-agent %s starting (device=%s endpoint=%s interval=%s)",
		AgentVersion, p.cfg.DeviceID, p.cfg.Endpoint, p.cfg.Interval)
	// For `ormo-agent update`, which is run by hand and doesn't know the server. Only
	// the service records these: a copy run in a terminal shares its state dir, and
	// mustn't swap the service's server for its own.
	events := &EventQueue{}
	var oom oomPoller
	asService := !p.cfg.Once && !isInteractive()
	if asService {
		saveEndpoint(p.cfg.StateDir, p.cfg.Endpoint)
		markStarted(p.cfg.StateDir)
		// Events need the state dir to themselves: a copy run in a terminal would
		// clear the service's notes.
		p.boot = NewBootTracker(p.cfg.StateDir)
		if reboot := p.boot.Start(time.Now()); reboot != nil {
			events.Add(*reboot)
		}
		oom = newOOMPoller(p.cfg.StateDir)
	}
	units := NewUnitWatcher()
	// The event sources run beside the heartbeat, never in it: 0.9.0 and 0.9.1 read the
	// kernel log inline and hung before the first heartbeat on root Linux hosts.
	eventsCtx, stopEvents := context.WithCancel(ctx)
	machine := newMachineEvents(events, oom, collector.ContainerDeaths, units.Failed)
	go machine.Run(eventsCtx)
	defer func() {
		stopEvents()
		select {
		case <-machine.Done():
		case <-time.After(2 * time.Second):
		}
	}()

	// Short warm-up so the first CPU percent delta is meaningful.
	select {
	case <-time.After(350 * time.Millisecond):
	case <-ctx.Done():
		return
	}

	packages := NewPackageChecker()
	checks := NewCheckRunner(ctx)
	defer checks.Stop()
	p.checks.Store(checks)
	checksOn := !p.cfg.NoChecks
	if !checksOn {
		log.Printf("checks are turned off on this machine (-no-checks); Ormo won't assign it any")
	}
	settings := defaultCollection
	configuredInterval := clampInterval(p.cfg.Interval)
	currentInterval := configuredInterval
	var ticker *time.Ticker

	firstDelivered := false
	codeTried := false
	replyUnreadable := false
	sendOnce := func() {
		collector.SetCollection(settings)
		machine.SetCollection(settings)
		packages.Tick(ctx, settings.Packages)
		payload := collector.Collect(ctx)
		payload.Packages = packages.Take()
		if !settings.Packages {
			payload.Packages = nil
		}
		now := time.Now()
		if p.boot != nil {
			p.boot.Tick(now)
		}
		if settings.EventsOn() {
			if !firstDelivered {
				machine.WaitFirstPoll(ctx, 2*time.Second)
			}
			payload.Events = events.Peek(maxEventsPerHeartbeat)
			payload.FailedUnits = machine.FailedUnits()
		} else {
			events.Clear()
		}
		payload.Checks = &CheckCapability{Protocol: checkProtocol, Enabled: checksOn}
		if checksOn {
			payload.CheckResults = checks.Take(maxResultsPerHeartbeat)
		}
		reply, err := sender.Send(ctx, payload)
		if reply != nil {
			if reply.Collect != nil {
				settings = *reply.Collect
			}
			// No checksV2 is no renewal: running checks stop when their lease ends.
			if checksOn && reply.ChecksV2 != nil {
				checks.Apply(reply.ChecksV2, checkLease(reply.ChecksV2, reply.ServerTime, time.Now()))
			}
			if next, changed := resolveServerInterval(configuredInterval, currentInterval, reply.IntervalSec); changed {
				currentInterval = next
				if ticker != nil {
					ticker.Reset(currentInterval)
				}
				log.Printf("heartbeat interval adjusted to %s by server", currentInterval)
			}
		}
		if isAuthRejected(err) {
			checks.Revoke()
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
		delivered := err == nil || errors.Is(err, errUnreadableReply)
		if delivered || isRejectedPayload(err) {
			// Delivered, or refused as they are (too big, say): don't send them again.
			events.Remove(payload.Events)
		}
		var httpErr *ingestHTTPError
		switch {
		case delivered:
			if len(payload.CheckResults) > 0 {
				checks.Delivered()
			}
		case isRetryableDelivery(err):
			var retryAfter time.Duration
			if errors.As(err, &httpErr) {
				retryAfter = httpErr.RetryAfter
			}
			checks.Return(payload.CheckResults, retryAfter)
		}
		if errors.Is(err, errUnreadableReply) {
			if !replyUnreadable {
				log.Printf("heartbeat delivered, but Ormo's reply couldn't be read (%v); settings stay as they were and assigned checks stop when their lease ends", err)
			}
			replyUnreadable = true
		} else if err == nil {
			replyUnreadable = false
		} else {
			packages.Retry(payload.Packages)
			log.Printf("heartbeat send error: %v", err)
		}
		if delivered && !firstDelivered {
			firstDelivered = true
			if asService {
				markDelivered(p.cfg.StateDir)
			}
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
	return serviceConfigFor(cfg, !isAdmin())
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
	if user && runtime.GOOS == "linux" {
		svcCfg.Option["SystemdScript"] = userSystemdUnit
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
	isUserService := !isAdmin()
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

	if cfg.ServiceAction == "restart" && isUserService {
		reportUnitRepair(svc)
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
