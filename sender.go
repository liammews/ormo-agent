package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

type ingestHTTPError struct {
	Status int
	Body   string
	// From a Retry-After header, if any.
	RetryAfter time.Duration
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

// isAuthRejected: Ormo doesn't accept this machine's token (deleted, revoked).
func isAuthRejected(err error) bool {
	var httpErr *ingestHTTPError
	return errors.As(err, &httpErr) && (httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden)
}

// isRetryableDelivery: the heartbeat may well go through later (no connection, a rate
// limit or a server error), so its check results are kept for the next one.
func isRetryableDelivery(err error) bool {
	if err == nil || errors.Is(err, errUnreadableReply) {
		return false
	}
	var httpErr *ingestHTTPError
	if !errors.As(err, &httpErr) {
		return true
	}
	return httpErr.Status == http.StatusTooManyRequests || httpErr.Status >= 500
}

// errUnreadableReply: Ormo took the heartbeat (2xx) but its reply was too big or not
// JSON. The heartbeat counts as delivered; the settings and checks it would have
// carried aren't applied, so assigned checks stop when their lease runs out.
var errUnreadableReply = errors.New("reply unreadable")

// Ormo keeps a reply well under this: the check assignment alone is capped at 64 KiB.
const maxReplyBytes = 256 * 1024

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
	// Absent from servers that don't assign checks to this agent.
	ChecksV2 *CheckAssignment `json:"checksV2"`
	// The server's clock from the Date header (zero if missing), so a lease is measured
	// against the clock that set it.
	ServerTime time.Time `json:"-"`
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
		return nil, &ingestHTTPError{
			Status:     resp.StatusCode,
			Body:       string(msg),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	return decodeReply(resp)
}

func decodeReply(resp *http.Response) (*HeartbeatReply, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnreadableReply, err)
	}
	if len(raw) > maxReplyBytes {
		return nil, fmt.Errorf("%w: larger than %d KiB", errUnreadableReply, maxReplyBytes/1024)
	}
	var reply HeartbeatReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("%w: %v", errUnreadableReply, err)
	}
	if t, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		reply.ServerTime = t
	}
	return &reply, nil
}

// parseRetryAfter reads seconds or an HTTP date.
func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(n)*time.Second, 0)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}
