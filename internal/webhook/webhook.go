// Package webhook notifies the onboarding platform when an application reaches
// a decision. Deliveries go through the durable job queue, so they survive
// restarts and are retried with backoff.
//
// Receivers verify:  hex(HMAC-SHA256(secret, timestamp + "." + body)) == X-Webhook-Signature (minus "sha256=")
// and should reject timestamps older than ~5 minutes and de-duplicate on X-Webhook-Id.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"verifiedpoc/internal/model"
)

type Event struct {
	EventID       string          `json:"event_id"`
	Type          string          `json:"type"` // application.approved | application.rejected | application.manual_review
	ApplicationID string          `json:"application_id"`
	Status        model.AppStatus `json:"status"`
	Reasons       []string        `json:"reasons,omitempty"`
	DecidedBy     string          `json:"decided_by"` // "auto" or reviewer name
	At            time.Time       `json:"at"`
}

func NewEvent(a *model.Application, decidedBy string) Event {
	e := Event{
		EventID:       fmt.Sprintf("%s:%s:%d", a.ID, a.Status, a.UpdatedAt.UnixNano()),
		Type:          "application." + string(a.Status),
		ApplicationID: a.ID, Status: a.Status, DecidedBy: decidedBy, At: a.UpdatedAt,
	}
	if a.Result != nil {
		e.Reasons = a.Result.Reasons
	}
	if a.Review != nil && a.Review.Note != "" {
		e.Reasons = append(e.Reasons, "reviewer: "+a.Review.Note)
	}
	return e
}

type Sender struct {
	URL    string
	Secret string
	HTTP   *http.Client
}

func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify checks a received signature; exported for receivers written in Go.
func Verify(secret, timestamp, signature string, body []byte, maxAge time.Duration) bool {
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || time.Since(time.Unix(ts, 0)).Abs() > maxAge {
		return false
	}
	return hmac.Equal([]byte(Sign(secret, timestamp, body)), []byte(signature))
}

func (s *Sender) Send(ctx context.Context, eventID string, body []byte) error {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Webhook-Id", eventID)
	req.Header.Set("X-Webhook-Timestamp", ts)
	req.Header.Set("X-Webhook-Signature", Sign(s.Secret, ts, body))
	c := s.HTTP
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("webhook receiver returned HTTP %d", res.StatusCode)
	}
	return nil
}
