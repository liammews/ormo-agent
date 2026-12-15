package main

// Typing `ormo-agent` on a machine where it's already installed used to start a second
// copy in the terminal, reporting to the default server. Now it says what's going on.

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/kardianos/service"
)

// serviceScope is an installed ormo-agent service.
type serviceScope struct {
	user    bool // this user's service, rather than the whole machine's
	status  service.Status
	unknown bool // installed, but its state couldn't be read
}

// installedScopes finds the agent's services: this user's (the machine's, as root),
// and when not root also the machine's, which an install with sudo sets up.
func installedScopes(cfg Config) []serviceScope {
	root := isAdmin()
	scopes := []bool{!root}
	if !root {
		scopes = append(scopes, false)
	}
	var out []serviceScope
	for _, user := range scopes {
		svc, err := service.New(&agentProgram{cfg: cfg}, serviceConfigFor(cfg, user))
		if err != nil {
			continue
		}
		status, installed := serviceStatus(svc)
		if !installed {
			continue
		}
		out = append(out, serviceScope{user: user, status: status, unknown: status == service.StatusUnknown})
	}
	return out
}

// installedNotice explains an installed service, or is "" if there isn't one. server
// is where it reports, if known.
func installedNotice(scopes []serviceScope, root bool, server string) string {
	if len(scopes) == 0 {
		return ""
	}
	s := scopes[0]
	// The machine's service, seen by another user: it needs sudo, and its state isn't
	// this user's to see (launchd lists only this user's jobs).
	sudo := ""
	if !s.user && !root {
		sudo = "sudo "
		s.unknown = true
	}
	var b strings.Builder
	b.WriteString("The Ormo agent is already installed here as a background service")
	if server != "" {
		fmt.Fprintf(&b, ", reporting to %s", server)
	}
	b.WriteString(".\n")
	switch {
	case s.unknown:
	case s.status == service.StatusRunning:
		b.WriteString("It's running, so there's nothing to start.\n")
	case s.status == service.StatusStopped:
		fmt.Fprintf(&b, "It's stopped. Start it with: %sormo-agent --service start\n", sudo)
	}
	fmt.Fprintf(&b, "\n  %-24s update it to the version your Ormo server offers\n", sudo+"ormo-agent update")
	fmt.Fprintf(&b, "  %-24s everything else\n", "ormo-agent --help")
	b.WriteString("\nTo run another copy in this terminal anyway, give it a flag such as --endpoint.\n")
	return b.String()
}

// isAdmin: root, or on Windows, where the service is always the machine's. (Only an
// Administrator can ask Windows about services, so a notice there means one.)
func isAdmin() bool {
	return runtime.GOOS == "windows" || os.Geteuid() == 0
}

// displayServer shows an ingest endpoint as the server's address.
func displayServer(endpoint string) string {
	return strings.TrimSuffix(strings.TrimRight(endpoint, "/"), "/v1/ingest")
}
