package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type Sender struct {
	endpoint string
	token    string
	client   *http.Client
}

func NewSender(cfg Config) *Sender {
	return &Sender{
		endpoint: cfg.Endpoint,
		token:    cfg.Token,
		client: &http.Client{
			Timeout: 8 * time.Second,
		},
	}
}

type HeartbeatReply struct {
	Collect *CollectionSettings `json:"collect"`
	Checks  []AssignedCheck     `json:"checks"`
}

// Send posts a heartbeat and returns the server's collection settings and assigned checks.
func (s *Sender) Send(ctx context.Context, payload HeartbeatPayload) (*HeartbeatReply, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal heartbeat: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ormo-agent/"+AgentVersion)
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post heartbeat: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("ingest returned HTTP %d: %s", resp.StatusCode, string(msg))
	}
	var reply HeartbeatReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&reply); err != nil {
		return nil, nil
	}
	return &reply, nil
}
