package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

type ingestHTTPError struct {
	Status int
	Body   string
}

func (e *ingestHTTPError) Error() string {
	return fmt.Sprintf("ingest returned HTTP %d: %s", e.Status, e.Body)
}

// isRejectedPayload: Ormo refused this heartbeat's content (400, 413), so sending the
// same again won't help. Unlike a rejected token (401) or a rate limit (429).
func isRejectedPayload(err error) bool {
	var httpErr *ingestHTTPError
	return errors.As(err, &httpErr) && (httpErr.Status == 400 || httpErr.Status == 413)
}

func isPermanentHTTPError(err error) bool {
	var httpErr *ingestHTTPError
	return errors.As(err, &httpErr) && httpErr.Status >= 400 && httpErr.Status < 500
}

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

// SetToken switches to a new token, after enrolling again.
func (s *Sender) SetToken(token string) { s.token = token }

type HeartbeatReply struct {
	IntervalSec int                 `json:"intervalSec"`
	Collect     *CollectionSettings `json:"collect"`
	Checks      []AssignedCheck     `json:"checks"`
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
		return nil, &ingestHTTPError{Status: resp.StatusCode, Body: string(msg)}
	}
	var reply HeartbeatReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&reply); err != nil {
		return nil, nil
	}
	return &reply, nil
}
