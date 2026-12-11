package main

import "log"

func main() {
	cfg := loadConfig()
	if err := runService(cfg); err != nil {
		log.Fatalf("ormo-agent failed: %v", err)
	}
}
