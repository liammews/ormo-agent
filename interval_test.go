package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClampInterval(t *testing.T) {
	if got := clampInterval(2 * time.Second); got != 5*time.Second {
		t.Fatalf("expected 5s clamp for 2s, got %s", got)
	}
	if got := clampInterval(0); got != 5*time.Second {
		t.Fatalf("expected 5s clamp for 0, got %s", got)
	}
	if got := clampInterval(10 * time.Second); got != 10*time.Second {
		t.Fatalf("expected 10s preserved, got %s", got)
	}
}

func TestResolveServerInterval(t *testing.T) {
	if next, changed := resolveServerInterval(5*time.Second, 5*time.Second, 0); changed || next != 5*time.Second {
		t.Fatalf("expected no change for 0, got %s (changed=%v)", next, changed)
	}
	if next, changed := resolveServerInterval(5*time.Second, 5*time.Second, 5); changed || next != 5*time.Second {
		t.Fatalf("expected no change for matching 5s, got %s (changed=%v)", next, changed)
	}
	// Server floor slows down a faster agent (5s -> 10s)
	if next, changed := resolveServerInterval(5*time.Second, 5*time.Second, 10); !changed || next != 10*time.Second {
		t.Fatalf("expected change to 10s, got %s (changed=%v)", next, changed)
	}
	// Server floor never speeds up an agent configured slower than the floor (10s stays 10s when server says 5s)
	if next, changed := resolveServerInterval(10*time.Second, 10*time.Second, 5); changed || next != 10*time.Second {
		t.Fatalf("expected 10s preserved when server floor is 5s, got %s (changed=%v)", next, changed)
	}
	// If server floor drops back down, agent returns to its configured interval (15s -> 10s, not 5s)
	if next, changed := resolveServerInterval(10*time.Second, 15*time.Second, 5); !changed || next != 10*time.Second {
		t.Fatalf("expected return to configured 10s, got %s (changed=%v)", next, changed)
	}
	// Server floor caps at 60s
	if next, changed := resolveServerInterval(5*time.Second, 5*time.Second, 300); !changed || next != 60*time.Second {
		t.Fatalf("expected server 300s capped at 60s, got %s (changed=%v)", next, changed)
	}
}

func TestSenderDecodesIntervalSec(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"intervalSec":5,"collect":{"processes":true,"services":true,"containers":true,"packages":true}}`))
	}))
	defer srv.Close()

	sender := NewSender(Config{Endpoint: srv.URL, Token: "tok"})
	reply, err := sender.Send(context.Background(), HeartbeatPayload{DeviceID: "dev-1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reply == nil || reply.IntervalSec != 5 {
		t.Fatalf("expected IntervalSec=5, got %#v", reply)
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://stage.ormo.dev":             "https://stage.ormo.dev/v1/ingest",
		"https://stage.ormo.dev/":            "https://stage.ormo.dev/v1/ingest",
		" https://stage.ormo.dev/v1/ingest ": "https://stage.ormo.dev/v1/ingest",
		"http://localhost:4000/v1/ingest":    "http://localhost:4000/v1/ingest",
		"https://example.com/custom/path":    "https://example.com/custom/path",
		"not a url":                          "not a url",
	} {
		if got := normalizeEndpoint(in); got != want {
			t.Errorf("normalizeEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}
