// ormo-probe runs Ormo's external uptime checks from one location. It long-polls
// Ormo for jobs, runs each against public targets only, and posts each result as soon
// as it's done. It keeps no list of checks: every job carries its own spec.
//
// Configuration (environment, usually /etc/ormo-probe.env):
//
//	ORMO_URL           Ormo's base URL, e.g. https://stage.ormo.dev
//	PROBE_ID           this probe's id, e.g. lon-1
//	PROBE_TOKEN        its prb_ token
//	PROBE_CONCURRENCY  jobs run at once (default 32)
//
// "ormo-probe selftest" runs the canaries and a ping, for install scripts.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

// Set at build time from types.go's AgentVersion (see the Makefile).
var version = "dev"

type config struct {
	baseURL     string
	probeID     string
	token       string
	concurrency int
}

func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		baseURL:     strings.TrimRight(strings.TrimSpace(getenv("ORMO_URL")), "/"),
		probeID:     strings.TrimSpace(getenv("PROBE_ID")),
		token:       strings.TrimSpace(getenv("PROBE_TOKEN")),
		concurrency: 32,
	}
	if v := strings.TrimSpace(getenv("PROBE_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 512 {
			return cfg, fmt.Errorf("PROBE_CONCURRENCY must be 1-512")
		}
		cfg.concurrency = n
	}
	u, err := url.Parse(cfg.baseURL)
	if cfg.baseURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return cfg, fmt.Errorf("ORMO_URL must be Ormo's http(s) base URL")
	}
	if u.Scheme == "http" && !isLocalHost(u.Hostname()) {
		return cfg, fmt.Errorf("ORMO_URL must use https (http only for localhost)")
	}
	if cfg.probeID == "" {
		return cfg, fmt.Errorf("PROBE_ID is required")
	}
	if !strings.HasPrefix(cfg.token, "prb_") {
		return cfg, fmt.Errorf("PROBE_TOKEN is required (prb_...)")
	}
	return cfg, nil
}

func isLocalHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func main() {
	log.SetFlags(0)
	showVersion := flag.Bool("version", false, "Print the version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ormo-probe [selftest] [-version]\n\nConfigured by ORMO_URL, PROBE_ID, PROBE_TOKEN and PROBE_CONCURRENCY.\n")
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("ormo-probe", version)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if flag.Arg(0) == "selftest" {
		if !selftest(ctx, os.Stdout, strings.TrimRight(strings.TrimSpace(os.Getenv("ORMO_URL")), "/")) {
			os.Exit(1)
		}
		return
	}
	if flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("ormo-probe: %v", err)
	}
	log.Printf("ormo-probe %s starting (probe=%s ormo=%s concurrency=%d)", version, cfg.probeID, cfg.baseURL, cfg.concurrency)
	newProbe(cfg).Run(ctx)
	log.Printf("ormo-probe stopping")
}
