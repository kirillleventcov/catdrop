package invite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Broker is a client for the invitation broker.
//
// The broker is on the control path for delivery of the invitation only. It
// never touches file data, and by construction it cannot read what it stores.
type Broker struct {
	// BaseURL is the broker's origin, e.g. "https://catdrop.example".
	BaseURL string

	// HTTPClient, if nil, is a client with a short timeout.
	HTTPClient *http.Client
}

func (b *Broker) client() *http.Client {
	if b.HTTPClient != nil {
		return b.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// PutRequest is the body of POST /api/i.
type PutRequest struct {
	// Ciphertext is the sealed invitation, base64url encoded.
	Ciphertext string `json:"c"`
	// TTLSeconds is how long the broker should keep it.
	TTLSeconds int `json:"ttl"`
	// MaxUses is how many times it may be fetched before deletion.
	MaxUses int `json:"max_uses"`
}

// PutResponse is the reply to POST /api/i.
type PutResponse struct {
	// ID is the opaque invitation identifier.
	ID string `json:"id"`
	// DeleteToken authorises DELETE /api/i/:id.
	DeleteToken string `json:"delete_token"`
	// TTLSeconds is how long the broker will keep it, which may be less than
	// was asked for. A broker from before it said so leaves it 0.
	TTLSeconds int `json:"ttl,omitempty"`
}

// DefaultMaxTTL is the longest both of catdrop's brokers keep an invitation
// unless their operator chose otherwise.
const DefaultMaxTTL = 24 * time.Hour

// Kept returns how long the broker will keep an invitation it was asked to
// keep for want. A broker that does not say is taken to have the usual cap.
func (r *PutResponse) Kept(want time.Duration) time.Duration {
	if r.TTLSeconds > 0 {
		return time.Duration(r.TTLSeconds) * time.Second
	}
	return min(want, DefaultMaxTTL)
}

// GetResponse is the reply to GET /api/i/:id.
type GetResponse struct {
	Ciphertext    string `json:"c"`
	UsesRemaining int    `json:"uses_remaining"`
}

// Put stores a sealed invitation and returns its id and delete token.
func (b *Broker) Put(ctx context.Context, c []byte, ttl time.Duration, maxUses int) (*PutResponse, error) {
	if len(c) > MaxCiphertext {
		return nil, fmt.Errorf("invite: sealed invitation is %d bytes, broker cap is %d", len(c), MaxCiphertext)
	}
	body, err := json.Marshal(PutRequest{
		Ciphertext: b64.EncodeToString(c),
		TTLSeconds: int(ttl.Seconds()),
		MaxUses:    maxUses,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url("/api/i"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("invite: reaching the broker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, brokerError(resp)
	}
	var out PutResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out); err != nil {
		return nil, fmt.Errorf("invite: broker reply: %w", err)
	}
	if out.ID == "" {
		return nil, fmt.Errorf("invite: broker returned no id")
	}
	return &out, nil
}

// Get fetches a sealed invitation, which also consumes one use.
func (b *Broker) Get(ctx context.Context, id string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url("/api/i/"+id), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := b.client().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("invite: reaching the broker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, 0, fmt.Errorf("invite: this invitation is gone: it expired, or it had already been opened")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, brokerError(resp)
	}
	var out GetResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil {
		return nil, 0, fmt.Errorf("invite: broker reply: %w", err)
	}
	c, err := b64.DecodeString(out.Ciphertext)
	if err != nil {
		return nil, 0, fmt.Errorf("invite: broker returned malformed ciphertext: %w", err)
	}
	return c, out.UsesRemaining, nil
}

// Delete cancels an invitation.
func (b *Broker) Delete(ctx context.Context, id, deleteToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, b.url("/api/i/"+id), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+deleteToken)
	resp, err := b.client().Do(req)
	if err != nil {
		return fmt.Errorf("invite: reaching the broker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return brokerError(resp)
	}
	return nil
}

func (b *Broker) url(path string) string {
	return strings.TrimSuffix(b.BaseURL, "/") + path
}

func brokerError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = resp.Status
	}
	// Quoted: a link names its own broker, so the body is the link author's
	// text, and %q keeps any terminal escapes in it inert.
	return fmt.Errorf("invite: broker returned %d: %q", resp.StatusCode, msg)
}
