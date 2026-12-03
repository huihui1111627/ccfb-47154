// Package deviceclient is the device-side client library used by real
// controllers and by the in-process simulated controllers. It pulls signed
// configuration bundles over HTTP, caches the last bundle so the controller
// keeps switching by its own table while the network is down, and reports
// status/sensor samples.
package deviceclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"streetlight/internal/domain"
)

// Client talks to the configuration center's device API.
type Client struct {
	BaseURL string
	LampID  string
	HTTP    *http.Client

	offline atomic.Bool

	mu     sync.RWMutex
	cached *domain.DeviceBundle
}

// NewClient creates a client for one lamp. BaseURL must not have a trailing
// slash (or it is trimmed).
func NewClient(baseURL, lampID string) *Client {
	return &Client{
		BaseURL: trimRight(baseURL),
		LampID:  lampID,
		HTTP:    &http.Client{Timeout: 10 * time.Second},
	}
}

func trimRight(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// SetOffline simulates a network outage: all subsequent requests fail fast
// without touching the network. The cached bundle remains usable.
func (c *Client) SetOffline(off bool) { c.offline.Store(off) }

// Offline reports the simulated link state.
func (c *Client) Offline() bool { return c.offline.Load() }

// Bundle returns the last successfully pulled bundle (may be nil).
func (c *Client) Bundle() *domain.DeviceBundle {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cached
}

func (c *Client) setCache(b *domain.DeviceBundle) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = b
}

// Sync pulls the latest bundle for the given plan week (Monday YYYY-MM-DD;
// empty lets the server choose the current week) and updates the cache.
func (c *Client) Sync(ctx context.Context, weekStart string) (*domain.DeviceBundle, error) {
	return c.SyncAt(ctx, weekStart, time.Now())
}

// SyncAt is Sync with an explicit resolution instant (used by deterministic
// simulations so the server resolves dynamic groups at the virtual clock).
func (c *Client) SyncAt(ctx context.Context, weekStart string, at time.Time) (*domain.DeviceBundle, error) {
	if c.offline.Load() {
		return nil, fmt.Errorf("deviceclient: offline (simulated)")
	}
	q := url.Values{}
	if weekStart != "" {
		q.Set("week", weekStart)
	}
	if !at.IsZero() {
		q.Set("at", at.Format(time.RFC3339))
	}
	u := c.BaseURL + "/api/device/" + url.PathEscape(c.LampID) + "/bundle"
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("deviceclient: bundle GET %s -> %d: %s", c.LampID, resp.StatusCode, truncate(string(body), 200))
	}
	var b domain.DeviceBundle
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("deviceclient: decode bundle: %w", err)
	}
	c.setCache(&b)
	return &b, nil
}

// ReportStatus uploads the controller's current meter/output state.
func (c *Client) ReportStatus(ctx context.Context, st domain.DeviceStatus) error {
	if c.offline.Load() {
		return fmt.Errorf("deviceclient: offline (simulated)")
	}
	return c.postJSON(ctx, "/api/device/"+url.PathEscape(c.LampID)+"/status", st)
}

// ReportSensor uploads a batch of ambient-light samples.
func (c *Client) ReportSensor(ctx context.Context, samples []domain.LuxSample) error {
	if c.offline.Load() || len(samples) == 0 {
		if len(samples) == 0 {
			return nil
		}
		return fmt.Errorf("deviceclient: offline (simulated)")
	}
	return c.postJSON(ctx, "/api/device/"+url.PathEscape(c.LampID)+"/sensor", map[string]any{"samples": samples})
}

func (c *Client) postJSON(ctx context.Context, path string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("deviceclient: POST %s -> %d: %s", path, resp.StatusCode, string(body))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
