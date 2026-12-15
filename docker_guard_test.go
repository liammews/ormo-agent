package main

import (
	"net/http"
	"testing"
)

type okTransport struct{ calls int }

func (o *okTransport) RoundTrip(*http.Request) (*http.Response, error) {
	o.calls++
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func TestDockerAllowlist(t *testing.T) {
	cases := []struct {
		method, url string
		ok          bool
	}{
		{"GET", "http://docker/containers/json?all=0", true},
		{"GET", "http://docker/v1.47/containers/json", true},
		{"GET", "http://docker/containers/abc123/stats?stream=false&one-shot=true", true},
		{"GET", "http://docker/events?since=1.0&until=2.0", true},
		{"GET", "http://docker/v1.47/events", true},
		{"POST", "http://docker/events", false},
		{"GET", "http://docker/events/../containers/abc123/json", false},
		{"GET", "http://docker/containers/abc123/json", false}, // inspect: env vars
		{"GET", "http://docker/containers/abc123/logs", false},
		{"POST", "http://docker/containers/abc123/exec", false},
		{"POST", "http://docker/containers/json", false},
		{"DELETE", "http://docker/containers/abc123", false},
		{"GET", "http://docker/containers/../images/json", false},
		{"GET", "http://docker/images/json", false},
	}
	for _, c := range cases {
		next := &okTransport{}
		req, err := http.NewRequest(c.method, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = dockerAllowlist{next}.RoundTrip(req)
		if got := err == nil && next.calls == 1; got != c.ok {
			t.Errorf("%s %s: allowed=%v, want %v", c.method, c.url, got, c.ok)
		}
	}
}
