package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAgentHTTPCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("service healthy ormo"))
		case "/fail":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("secret-internal-stacktrace"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	status200 := 200
	okRes := executeAgentCheck(context.Background(), AssignedCheck{
		ID:             "chk-1",
		Kind:           "http",
		Target:         srv.URL + "/ok",
		TimeoutMs:      3000,
		ExpectedStatus: &status200,
		Keyword:        "ormo",
	})
	if !okRes.OK || okRes.StatusCode == nil || *okRes.StatusCode != 200 {
		t.Fatalf("expected ok HTTP check, got %+v", okRes)
	}

	missKw := executeAgentCheck(context.Background(), AssignedCheck{
		ID:             "chk-2",
		Kind:           "http",
		Target:         srv.URL + "/ok",
		TimeoutMs:      3000,
		ExpectedStatus: &status200,
		Keyword:        "missing",
	})
	if missKw.OK || missKw.Error != "Expected keyword not found" {
		t.Fatalf("expected keyword mismatch, got %+v", missKw)
	}

	failRes := executeAgentCheck(context.Background(), AssignedCheck{
		ID:             "chk-3",
		Kind:           "http",
		Target:         srv.URL + "/fail",
		TimeoutMs:      3000,
		ExpectedStatus: &status200,
	})
	if failRes.OK || strings.Contains(failRes.Error, "secret-internal-stacktrace") {
		t.Fatalf("expected sanitized 503 error without body leak, got %+v", failRes)
	}
}

func TestAgentTCPCheck(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	up := executeAgentCheck(context.Background(), AssignedCheck{
		ID:        "tcp-1",
		Kind:      "tcp",
		Target:    addr,
		TimeoutMs: 2000,
	})
	if !up.OK {
		t.Fatalf("expected open TCP port to pass, got %+v", up)
	}

	_ = ln.Close()
	down := executeAgentCheck(context.Background(), AssignedCheck{
		ID:        "tcp-2",
		Kind:      "tcp",
		Target:    addr,
		TimeoutMs: 1000,
	})
	if down.OK || down.Error != "Connection refused" {
		t.Fatalf("expected Connection refused on closed port, got %+v", down)
	}
}

func TestPingHelpers(t *testing.T) {
	if got := buildAgentPingArgs("linux", "100.64.0.1", 5); !reflect.DeepEqual(got, []string{"-c", "1", "-W", "5", "--", "100.64.0.1"}) {
		t.Fatalf("unexpected linux ping args: %v", got)
	}
	if got := buildAgentPingArgs("darwin", "100.64.0.1", 5); !reflect.DeepEqual(got, []string{"-c", "1", "-W", "5000", "100.64.0.1"}) {
		t.Fatalf("unexpected darwin ping args: %v", got)
	}
	if _, err := validatePingHost("-f"); err == nil {
		t.Fatal("expected flag injection to be rejected")
	}
	if ms := parsePingDurationMs("64 bytes from 1.1.1.1: icmp_seq=1 ttl=57 time=14.6 ms", 99); ms != 15 {
		t.Fatalf("expected 15ms, got %d", ms)
	}
	if msg := classifyPingError(nil, "ping: socket: Operation not permitted"); msg != "Ping unavailable (missing permissions)" {
		t.Fatalf("unexpected permission error classification: %q", msg)
	}
}

func TestCheckRunnerLifecycleAndRetry(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner := NewCheckRunner()
	runner.Sync(ctx, []AssignedCheck{
		{ID: "chk-run", Kind: "tcp", Target: ln.Addr().String(), IntervalSec: 30, TimeoutMs: 2000},
	})

	deadline := time.Now().Add(2 * time.Second)
	var batch []CheckResult
	for time.Now().Before(deadline) {
		batch = runner.Take(50)
		if len(batch) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(batch) != 1 || !batch[0].OK {
		t.Fatalf("expected 1 passing result, got %+v", batch)
	}

	runner.Retry(batch)
	retried := runner.Take(50)
	if len(retried) != 1 || retried[0].CheckID != "chk-run" {
		t.Fatalf("expected retried result to be re-queued, got %+v", retried)
	}

	runner.Stop()
}

func TestPermanentHTTPErrorClassification(t *testing.T) {
	if !isPermanentHTTPError(&ingestHTTPError{Status: 400, Body: "bad request"}) {
		t.Fatal("expected HTTP 400 to be classified as permanent")
	}
	if isPermanentHTTPError(&ingestHTTPError{Status: 502, Body: "bad gateway"}) {
		t.Fatal("expected HTTP 502 to be retriable")
	}
}
