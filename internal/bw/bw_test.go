package bw

import (
	"context"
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
		{409, `{"code":"concurrent_delivery"}`, "", func(e error) bool { return e != nil && !errors.Is(e, ErrRejected) }},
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
