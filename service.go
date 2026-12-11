package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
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

	// Short warm-up so the first CPU percent delta is meaningful.
	select {
	case <-time.After(350 * time.Millisecond):
	case <-ctx.Done():
		return
	}

	packages := NewPackageChecker()
	settings := defaultCollection

	firstDelivered := false
	sendOnce := func() {
		collector.SetCollection(settings)
		packages.Tick(ctx, settings.Packages)
		payload := collector.Collect(ctx)
		payload.Packages = packages.Take()
		if !settings.Packages {
			payload.Packages = nil
		}
		collect, err := sender.Send(ctx, payload)
		if collect != nil {
			settings = *collect
		}
		if err != nil {
			packages.Retry(payload.Packages)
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

	ticker := time.NewTicker(p.cfg.Interval)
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

func runService(cfg Config) error {
	isUserService := os.Geteuid() != 0

	svcCfg := &service.Config{
		Name:        "ormo-agent",
		DisplayName: "Ormo Monitor Agent",
		Description: "Lightweight telemetry agent for ormo-monitor.",
		Option: service.KeyValue{
			"UserService": isUserService,
			"KeepAlive":   true,
			"RunAtLoad":   true,
		},
	}
	if cfg.Endpoint != "" {
		svcCfg.Arguments = append(svcCfg.Arguments, "-endpoint", cfg.Endpoint)
	}
	if cfg.Token != "" {
		svcCfg.Arguments = append(svcCfg.Arguments, "-token", cfg.Token)
	}
	svcCfg.Arguments = append(svcCfg.Arguments, "-interval", cfg.Interval.String())

	prog := &agentProgram{cfg: cfg}
	svc, err := service.New(prog, svcCfg)
	if err != nil {
		return err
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
