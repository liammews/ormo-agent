package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWatchRecoversWithoutLosingLastSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	step := 0
	refresh := func() (statusSnapshot, error) {
		step++
		switch step {
		case 1, 3:
			return statusSnapshot{}, retryableRefresh{errors.New("connection lost")}
		case 2:
			return statusSnapshot{fleet: []machine{{Name: "Mac Mini", Status: "online"}}}, nil
		case 4:
			return statusSnapshot{fleet: []machine{{Name: "Mac Mini", Status: "offline"}}}, nil
		default:
			cancel()
			return statusSnapshot{}, ctx.Err()
		}
	}
	if err := watchStatus(ctx, &out, time.Millisecond, refresh); err != nil {
		t.Fatal(err)
	}
	frames := strings.Split(strings.TrimSpace(out.String()), "\n\n")
	if len(frames) != 4 || !strings.Contains(frames[0], "Waiting for first refresh") ||
		!strings.Contains(frames[1], "online") || !strings.Contains(frames[2], "online") ||
		!strings.Contains(frames[2], "STALE") || !strings.Contains(frames[3], "offline") || strings.Contains(frames[3], "STALE") {
		t.Fatalf("unexpected watch frames: %q", out.String())
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("piped output contains terminal escapes")
	}
}

func TestWatchJSONStreamsNDJSONAndIsolatesTransientErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut bytes.Buffer
	step := 0
	refresh := func() (statusSnapshot, error) {
		step++
		switch step {
		case 1:
			return statusSnapshot{raw: json.RawMessage(`{"id":"dev-1","status":"online","metrics":{"uptimeSec":10}}`)}, nil
		case 2:
			return statusSnapshot{}, retryableRefresh{errors.New("temporary timeout")}
		case 3:
			return statusSnapshot{raw: json.RawMessage("{\n  \"id\": \"dev-1\",\n  \"status\": \"offline\"\n}")}, nil
		default:
			cancel()
			return statusSnapshot{}, ctx.Err()
		}
	}
	if err := watchStatusJSON(ctx, &out, &errOut, time.Millisecond, refresh); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d: %q", len(lines), out.String())
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d is not valid JSON: %v (%q)", i, err, line)
		}
	}
	if !strings.Contains(lines[0], `"online"`) || !strings.Contains(lines[1], `"offline"`) {
		t.Fatalf("unexpected NDJSON payloads: %v", lines)
	}
	if !strings.Contains(errOut.String(), "temporary timeout") {
		t.Fatalf("expected transient error on stderr, got %q", errOut.String())
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("json watch output contains terminal escapes")
	}
}
