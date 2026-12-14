package main

import (
	"fmt"
	"log"
	"os"
)

func main() {
	cfg := loadConfig()
	if cfg.TokenOnCommandLine {
		log.Printf("warning: -token on the command line is visible to every user on this machine (ps, service files). " +
			"Reinstall with an install code, or use ORMO_TOKEN, so the token is kept in a private file instead.")
	}

	switch {
	case cfg.Enrol:
		// --no-service installs: enrol now, then the agent runs from the saved token.
		if err := enrolForInstall(&cfg, nil); err != nil {
			log.Fatalf("ormo-agent: %v", err)
		}
		exe, _ := os.Executable()
		fmt.Printf("Enrolled. The token is saved in %s (readable by this user only).\n", tokenPath(cfg.StateDir))
		fmt.Printf("Start the agent with:\n  %q -endpoint %q -state-dir %q\n", exe, cfg.Endpoint, cfg.StateDir)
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
