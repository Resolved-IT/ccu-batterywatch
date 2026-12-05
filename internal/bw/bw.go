// Package bw is the client for the BatteryWatch connector protocol v1 (docs/integrations/CONNECTORS.md): outbound
// HTTPS only, identity from the bearer token, errors classified so the runner knows what to retry.
package bw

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

const (
	Platform      = "ccu"
	SchemaVersion = 1
)

// InventoryDevice is one device of inventory-v1.
type InventoryDevice struct {
	ExternalID   string `json:"external_id"`
	Name         string `json:"name,omitempty"`
	Room         string `json:"room,omitempty"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model,omitempty"`
	HwVersion    string `json:"hw_version,omitempty"`
	MatchKey     string `json:"match_key,omitempty"`
	Slots        []Slot `json:"slots"`
}

type Slot struct {
	SlotKey string `json:"slot_key"`
}

// Battery values of telemetry-v1; nil = not reported.
type Battery struct {
	Percentage *float64 `json:"percentage"`
	Voltage    *float64 `json:"voltage"`
	LowBattery *bool    `json:"low_battery"`
	Charging   *bool    `json:"charging"`
}

type Event struct {
	EventID    string  `json:"event_id"`
	ExternalID string  `json:"external_id"`
	SlotKey    string  `json:"slot_key"`
	ObservedAt string  `json:"observed_at"`
	Battery    Battery `json:"battery"`
	Available  bool    `json:"available"`
}

// Config as the server sends it in pair, heartbeat and config answers.
type Config struct {
	HeartbeatSeconds   int    `json:"heartbeat_seconds"`
	BatchSeconds       int    `json:"batch_seconds"`
	MaxEventsPerBatch  int    `json:"max_events_per_batch"`
	MaxDevicesPerChunk int    `json:"max_devices_per_chunk"`
	MatchSecret        string `json:"match_secret"`
	// ServiceMessages: the household has Plus and wants the hub's service messages (D28)
	ServiceMessages bool `json:"service_messages"`
}

// Service message codes of service-messages-v1.
const (
	CodeUnreachable   = "unreachable"
	CodeConfigPending = "config_pending"
	CodeUpdatePending = "update_pending"
	CodeSabotage      = "sabotage"
	CodeDutyCycle     = "duty_cycle"
	CodeError         = "error"
)

// MaxServiceMessages per request (service-messages-v1).
const MaxServiceMessages = 1000

// ServiceMessage is one entry of service-messages-v1; empty strings are left out.
type ServiceMessage struct {
	ExternalID string `json:"external_id"`
	Code       string `json:"code"`
	Name       string `json:"name,omitempty"`
	Room       string `json:"room,omitempty"`
	Model      string `json:"model,omitempty"`
	Since      string `json:"since,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type PairResult struct {
	ConnectorID string `json:"connector_id"`
	Token       string `json:"token"`
	Config      Config `json:"config"`
}

type ItemResult struct {
	ID     string `json:"id"`
	Result string `json:"result"`
	Reason string `json:"reason"`
}

type TelemetryResult struct {
	Accepted int          `json:"accepted"`
	Rejected int          `json:"rejected"`
	Results  []ItemResult `json:"results"`
}

// Error kinds: the runner stops on Unauthorized, waits on RateLimited, drops on Rejected, retries everything else.
var (
	ErrUnauthorized       = errors.New("connector token refused: pair again")
	ErrPairingCodeInvalid = errors.New("pairing code is invalid or expired")
	ErrRejected           = errors.New("request rejected: sending it again would fail again")
	// ErrServiceMessagesDisabled: 409 service_messages_disabled, the household has no Plus or switched it off
	ErrServiceMessagesDisabled = errors.New("service messages are switched off for this household")
)

type RateLimited struct{ RetryAfter time.Duration }

func (r *RateLimited) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", r.RetryAfter)
}

// Client of one BatteryWatch server.
type Client struct {
	BaseURL string
	Token   string
	Version string
	HTTP    *http.Client
}

func New(baseURL, token, version string) *Client {
	return &Client{BaseURL: baseURL, Token: token, Version: version, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) Pair(ctx context.Context, code, name string) (*PairResult, error) {
	var out PairResult
	body := map[string]any{"code": code, "platform": Platform, "name": name, "connector_version": c.Version}
	return &out, c.do(ctx, http.MethodPost, "/connector/v1/pair", body, &out, false)
}

func (c *Client) Config(ctx context.Context) (*Config, error) {
	var out Config
	return &out, c.do(ctx, http.MethodGet, "/connector/v1/config", nil, &out, true)
}

func (c *Client) Heartbeat(ctx context.Context, queueLength int, dropped int64) (*Config, error) {
	var out Config
	body := map[string]any{"schema_version": SchemaVersion, "connector_version": c.Version, "queue_length": queueLength, "dropped_events": dropped}
	return &out, c.do(ctx, http.MethodPost, "/connector/v1/heartbeat", body, &out, true)
}

func (c *Client) Inventory(ctx context.Context, snapshotID string, chunk int, final bool, devices []InventoryDevice) error {
	if devices == nil {
		devices = []InventoryDevice{}
	}
	body := map[string]any{"schema_version": SchemaVersion, "snapshot_id": snapshotID, "chunk_index": chunk, "final": final, "devices": devices}
	return c.do(ctx, http.MethodPost, "/connector/v1/inventory", body, nil, true)
}

func (c *Client) Telemetry(ctx context.Context, events []Event) (*TelemetryResult, error) {
	var out TelemetryResult
	return &out, c.do(ctx, http.MethodPost, "/connector/v1/telemetry", map[string]any{"schema_version": SchemaVersion, "events": events}, &out, true)
}

// ServiceMessages sends the complete current list of the hub's service messages (service-messages-v1).
func (c *Client) ServiceMessages(ctx context.Context, observedAt time.Time, messages []ServiceMessage) error {
	if messages == nil {
		messages = []ServiceMessage{}
	}
	body := map[string]any{"schema_version": SchemaVersion, "observed_at": observedAt.UTC().Format(time.RFC3339), "messages": messages}
	return c.do(ctx, http.MethodPost, "/connector/v1/service-messages", body, nil, true)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any, auth bool) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach BatteryWatch: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		var problem struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(data, &problem)
		switch {
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			return ErrUnauthorized
		case problem.Code == "pairing_code_invalid":
			return ErrPairingCodeInvalid
		case resp.StatusCode == 409 && problem.Code == "service_messages_disabled":
			return ErrServiceMessagesDisabled
		case resp.StatusCode == 429:
			seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
			if err != nil || seconds <= 0 {
				seconds = 60
			}
			return &RateLimited{RetryAfter: time.Duration(seconds) * time.Second}
		case resp.StatusCode == 409 || resp.StatusCode >= 500:
			return fmt.Errorf("server answered %d %s", resp.StatusCode, problem.Code)
		default:
			return fmt.Errorf("%w: %d %s", ErrRejected, resp.StatusCode, problem.Code)
		}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}
