package main

import (
	"fmt"
	"net/http"
	"regexp"
)

// The only Docker API calls the agent makes: list running containers, one stats sample
// per container, and the event log (containers dying or running out of memory). The
// same allowlist as the socket proxy in the compose file.
var dockerAllowedPath = regexp.MustCompile(`^(/v[0-9.]+)?/(containers/(json|[a-zA-Z0-9_.-]+/stats)|events)$`)

// dockerAllowlist refuses any other request before it reaches the socket. With the
// socket mounted straight into the container (an Unraid template, a TrueNAS app) it
// keeps a bug or a future change from ever calling inspect, logs, exec or a write.
// It is not a sandbox: code running inside the agent could bypass it, which is why the
// compose file still puts a separate proxy in front of the socket.
type dockerAllowlist struct{ next http.RoundTripper }

func (a dockerAllowlist) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || !dockerAllowedPath.MatchString(req.URL.Path) {
		return nil, fmt.Errorf("docker: %s %s is not allowed", req.Method, req.URL.Path)
	}
	return a.next.RoundTrip(req)
}
