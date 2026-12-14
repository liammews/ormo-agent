package main

import "log"

func main() {
	cfg := loadConfig()
	// Running (not installing/controlling a service): make sure there's a token,
	// enrolling with an install code if that's how this agent was set up.
	if cfg.ServiceAction == "" {
		if err := ensureToken(&cfg, nil); err != nil {
			log.Fatalf("ormo-agent: %v", err)
		}
	}
	if err := runService(cfg); err != nil {
		log.Fatalf("ormo-agent failed: %v", err)
	}
}
