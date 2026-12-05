package bw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestErrorClasses(t *testing.T) {
	cases := []struct {
		status int
		body   string
		header string
		check  func(error) bool
	}{
		{401, `{"code":"connector_unauthorized"}`, "", func(e error) bool { return errors.Is(e, ErrUnauthorized) }},
		{400, `{"code":"pairing_code_invalid"}`, "", func(e error) bool { return errors.Is(e, ErrPairingCodeInvalid) }},
		{429, `{}`, "120", func(e error) bool {
			var r *RateLimited
			return errors.As(e, &r) && r.RetryAfter == 2*time.Minute
		}},
		{409, `{"code":"concurrent_delivery"}`, "", func(e error) bool {
			return e != nil && !errors.Is(e, ErrRejected) && !errors.Is(e, ErrServiceMessagesDisabled)
		}},
		{409, `{"code":"service_messages_disabled"}`, "", func(e error) bool { return errors.Is(e, ErrServiceMessagesDisabled) }},
		{503, ``, "", func(e error) bool { return e != nil && !errors.Is(e, ErrRejected) }},
		{413, `{"code":"payload_too_large"}`, "", func(e error) bool { return errors.Is(e, ErrRejected) }},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.header != "" {
				w.Header().Set("Retry-After", c.header)
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := New(srv.URL, "bwc_x", "0.1").Telemetry(context.Background(), nil)
		srv.Close()
		if !c.check(err) {
			t.Errorf("%d: %v", c.status, err)
		}
	}
}

func TestPairSendsPlatformWithoutToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.URL.Path != "/connector/v1/pair" {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(`{"connector_id":"c1","token":"bwc_new","config":{"match_secret":"s"}}`))
	}))
	defer srv.Close()
	res, err := New(srv.URL, "", "0.1").Pair(context.Background(), "ABCD-EFGH", "CCU")
	if err != nil || res.Token != "bwc_new" || res.Config.MatchSecret != "s" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestServiceMessagesBody(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/v1/service-messages" || r.Header.Get("Authorization") != "Bearer bwc_x" {
			w.WriteHeader(400)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	if err := New(srv.URL, "bwc_x", "0.1").ServiceMessages(context.Background(), at, nil); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["observed_at"] != "2026-12-05T09:00:00Z" || len(got["messages"].([]any)) != 0 {
		t.Fatalf("%v", got)
	}
}

func TestConfigReadsServiceMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"heartbeat_seconds":900,"service_messages":true}`))
	}))
	defer srv.Close()
	cfg, err := New(srv.URL, "bwc_x", "0.1").Config(context.Background())
	if err != nil || !cfg.ServiceMessages {
		t.Fatalf("%+v %v", cfg, err)
	}
}
