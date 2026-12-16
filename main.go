package main

import (
	"fmt"
	"log"
	"os"

	"golang.org/x/term"
)

func main() {
	cfg := loadConfig()
	if cfg.TokenOnCommandLine {
		log.Printf("warning: -token on the command line is visible to every user on this machine (ps, service files). " +
			"Reinstall with an install code, or use ORMO_TOKEN, so the token is kept in a private file instead.")
	}

	// `ormo-agent` typed on its own where the service is installed: explain, rather than
	// start a second copy alongside it.
	if len(os.Args) == 1 && inTerminal() {
		server := ""
		if cfg.EndpointSet || readSavedEndpoint(cfg.StateDir) != "" {
			server = displayServer(cfg.Endpoint)
		}
		if notice := installedNotice(installedScopes(cfg), isAdmin(), server); notice != "" {
			fmt.Print(notice)
			return
		}
	}

	switch {
	case cfg.Version:
		fmt.Printf("ormo-agent %s\n", AgentVersion)
		return
	case cfg.Update:
		if err := runUpdate(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "ormo-agent update: %v\n", err)
			os.Exit(1)
		}
		return
	case cfg.Enrol:
		// --no-service installs: enrol now, then the agent runs from the saved token.
		if err := enrolForInstall(&cfg, nil); err != nil {
			log.Fatalf("ormo-agent: %v", err)
		}
		saveEndpoint(cfg.StateDir, cfg.Endpoint)
		exe, _ := os.Executable()
		fmt.Printf("Enrolled. The token is saved in %s (readable by this user only).\n", tokenPath(cfg.StateDir))
		noChecks := ""
		if cfg.NoChecks {
			noChecks = " -no-checks"
		}
		fmt.Printf("Start the agent with:\n  %q -endpoint %q -state-dir %q%s\n", exe, cfg.Endpoint, cfg.StateDir, noChecks)
		return
	case cfg.ServiceAction == "":
		// Running: make sure there's a token, enrolling with an install code if
		// that's how this agent was set up (the Docker image).
		if err := ensureToken(&cfg, nil); err != nil {
			log.Fatalf("ormo-agent: %v", err)
		}
	}
	if err := runService(cfg); err != nil {
		log.Fatalf("ormo-agent failed: %v", err)
	}
}

// inTerminal: someone typed the command (its output may be piped). A service's stdin
// and stdout are never a terminal: systemd and launchd give it /dev/null and a log.
func inTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) || term.IsTerminal(int(os.Stdout.Fd()))
}
