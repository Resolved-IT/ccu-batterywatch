package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/collect"
)

// Synthetic installation (never real addresses): HmIP window contact, BidCos thermostat (voltage on channel 4),
// HmIP plug (mains, no LOW_BAT) and a BidCos RGBW dimmer (mains although it reports LOWBAT).
const (
	window     = "0000000000AB01"
	thermostat = "TST0000001"
	plug       = "0000000000AB02"
	dimmer     = "TST0000002"
)

type fakeCCU struct {
	mu      sync.Mutex
	values  map[string]map[string]string // channel → param → XML value
	methods []string
}

func (f *fakeCCU) set(channel, param, xmlValue string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[channel][param] = xmlValue
}

func device(typ, address string) string {
	return fmt.Sprintf(`<value><struct><member><name>TYPE</name><value>%s</value></member><member><name>ADDRESS</name><value>%s</value></member><member><name>FIRMWARE</name><value>1.0.0</value></member></struct></value>`+
		`<value><struct><member><name>TYPE</name><value>MAINTENANCE</value></member><member><name>ADDRESS</name><value>%s:0</value></member></struct></value>`, typ, address, address)
}

var channelRe = regexp.MustCompile(`<value>([^<>]+:\d+)</value>`)

func (f *fakeCCU) xmlrpc(devices string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		method := regexp.MustCompile(`<methodName>([^<]+)</methodName>`).FindStringSubmatch(string(body))[1]
		f.mu.Lock()
		defer f.mu.Unlock()
		f.methods = append(f.methods, method)
		var out string
		switch method {
		case "listDevices":
			out = "<array><data>" + devices + "</data></array>"
		case "system.multicall":
			var b strings.Builder
			for _, m := range channelRe.FindAllStringSubmatch(string(body), -1) {
				vals, ok := f.values[m[1]]
				if !ok {
					b.WriteString(`<value><struct><member><name>faultCode</name><value><i4>-2</i4></value></member></struct></value>`)
					continue
				}
				b.WriteString("<value><struct>")
				for k, v := range vals {
					b.WriteString("<member><name>" + k + "</name><value>" + v + "</value></member>")
				}
				b.WriteString("</struct></value>")
			}
			out = "<array><data>" + b.String() + "</data></array>"
		default:
			http.Error(w, "unexpected", 500)
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?><methodResponse><params><param><value>` + out + `</value></param></params></methodResponse>`))
	}
}

func (f *fakeCCU) jsonrpc(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.methods = append(f.methods, req.Method)
	f.mu.Unlock()
	results := map[string]any{
		"Session.login":  "sess1",
		"Session.logout": true,
		"Device.listAllDetail": []any{
			map[string]any{"address": window, "name": "Fenster Küche", "channels": []any{map[string]any{"id": "11", "index": 0}, map[string]any{"id": "12", "index": 1}}},
			map[string]any{"address": thermostat, "name": "Thermostat Bad", "channels": []any{map[string]any{"id": "21", "index": 4}}},
		},
		"Room.getAll": []any{map[string]any{"name": "${roomKitchen}", "channelIds": []any{"12"}}, map[string]any{"name": "Bad oben", "channelIds": []any{"21"}}},
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": results[req.Method], "error": nil})
}

type fakeServer struct {
	mu          sync.Mutex
	inventories []map[string]any
	telemetry   []map[string]any
	status      int
	raw         []string
}

func (s *fakeServer) handler(t *testing.T, inventory, telemetry *jsonschema.Schema) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer bwc_test" {
			w.WriteHeader(401)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.raw = append(s.raw, string(body))
		if s.status != 0 && r.URL.Path == "/connector/v1/telemetry" {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(`{"code":"x"}`))
			return
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		inst, _ := jsonschema.UnmarshalJSON(strings.NewReader(string(body)))
		switch r.URL.Path {
		case "/connector/v1/config", "/connector/v1/heartbeat":
			_, _ = w.Write([]byte(`{"schema_version":1,"heartbeat_seconds":900,"batch_seconds":300,"max_events_per_batch":100,"max_devices_per_chunk":500,"match_secret":"test-secret-of-the-household"}`))
		case "/connector/v1/inventory":
			if err := inventory.Validate(inst); err != nil {
				t.Errorf("inventory violates schema: %v", err)
			}
			s.inventories = append(s.inventories, m)
			_, _ = w.Write([]byte(`{"devices_upserted":2,"devices_deactivated":0,"rejected":[]}`))
		case "/connector/v1/telemetry":
			if err := telemetry.Validate(inst); err != nil {
				t.Errorf("telemetry violates schema: %v", err)
			}
			s.telemetry = append(s.telemetry, m)
			_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"rejected":0,"results":[]}`))
		}
	}
}

func schema(t *testing.T, name string) *jsonschema.Schema {
	path, _ := filepath.Abs(filepath.Join("testdata", "schemas", name+"-v1.schema.json"))
	c := jsonschema.NewCompiler()
	s, err := c.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func port(u string) int {
	p, _ := url.Parse(u)
	n, _ := strconv.Atoi(p.Port())
	return n
}

type setup struct {
	r      *Runner
	ccu    *fakeCCU
	server *fakeServer
	now    time.Time
}

func newSetup(t *testing.T) *setup {
	f := &fakeCCU{values: map[string]map[string]string{
		window + ":0":     {"LOW_BAT": "<boolean>0</boolean>", "UNREACH": "<boolean>0</boolean>", "OPERATING_VOLTAGE": "<double>1.3</double>"},
		thermostat + ":0": {"LOWBAT": "<boolean>0</boolean>", "UNREACH": "<boolean>0</boolean>"},
		thermostat + ":4": {"BATTERY_STATE": "<double>2.6</double>"},
		plug + ":0":       {"UNREACH": "<boolean>0</boolean>", "DUTY_CYCLE": "<boolean>0</boolean>"},
		dimmer + ":0":     {"LOWBAT": "<boolean>0</boolean>", "UNREACH": "<boolean>0</boolean>"},
	}}
	hmip := httptest.NewServer(f.xmlrpc(device("HmIP-SWDO", window) + device("HmIP-PSM", plug)))
	bidcos := httptest.NewServer(f.xmlrpc(device("HM-CC-RT-DN", thermostat) + device("HM-LC-RGBW-WM", dimmer)))
	web := httptest.NewServer(http.HandlerFunc(f.jsonrpc))
	s := &fakeServer{}
	srv := httptest.NewServer(s.handler(t, schema(t, "inventory"), schema(t, "telemetry")))
	t.Cleanup(func() { hmip.Close(); bidcos.Close(); web.Close(); srv.Close() })

	c := ccu.New("127.0.0.1")
	c.Ports = map[string]int{"HmIP-RF": port(hmip.URL), "BidCos-RF": port(bidcos.URL)}
	c.HTTPPort = port(web.URL)
	st := &setup{ccu: f, server: s, now: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)}
	r := New(c, bw.New(srv.URL, "bwc_test", "0.1.0-test"), "salt", t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.CCUUser = "guest"
	r.Now = func() time.Time { return st.now }
	r.Interval = func(d time.Duration) time.Duration { return d }
	st.r = r
	return st
}

func (s *setup) advance(d time.Duration) { s.now = s.now.Add(d) }

func TestFirstSyncSendsInventoryAndValues(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)

	if len(s.server.inventories) != 1 {
		t.Fatalf("inventories %d", len(s.server.inventories))
	}
	inv := s.server.inventories[0]
	devices := inv["devices"].([]any)
	if len(devices) != 2 || inv["final"] != true {
		t.Fatalf("battery devices only (no plug, no mains dimmer): %v", devices)
	}
	byName := map[string]map[string]any{}
	for _, d := range devices {
		m := d.(map[string]any)
		byName[m["name"].(string)] = m
	}
	w := byName["Fenster Küche"]
	if w["room"] != "Küche" || w["model"] != "HmIP-SWDO" || w["manufacturer"] != "eQ-3" {
		t.Fatalf("window %v", w)
	}
	if w["match_key"] != collect.MatchKey("test-secret-of-the-household", window) || len(w["match_key"].(string)) != 64 {
		t.Fatalf("match key %v", w["match_key"])
	}
	if byName["Thermostat Bad"]["room"] != "Bad oben" {
		t.Fatalf("thermostat %v", byName["Thermostat Bad"])
	}

	events := s.server.telemetry[0]["events"].([]any)
	if len(events) != 2 {
		t.Fatalf("events %v", events)
	}
	voltages := map[string]any{}
	for _, e := range events {
		m := e.(map[string]any)
		voltages[m["external_id"].(string)] = m["battery"].(map[string]any)["voltage"]
	}
	if voltages[w["external_id"].(string)] != 1.3 || voltages[byName["Thermostat Bad"]["external_id"].(string)] != 2.6 {
		t.Fatalf("voltages %v", voltages)
	}

	// Addresses never leave the CCU; only read methods were used
	for _, raw := range s.server.raw {
		for _, a := range []string{window, thermostat, plug, dimmer} {
			if strings.Contains(raw, a) {
				t.Fatalf("address %s sent: %s", a, raw)
			}
		}
	}
	allowed := map[string]bool{"listDevices": true, "system.multicall": true, "Session.login": true, "Device.listAllDetail": true, "Room.getAll": true, "Session.logout": true}
	for _, m := range s.ccu.methods {
		if !allowed[m] {
			t.Fatalf("CCU method %s", m)
		}
	}
}

func TestChangesAreCollapsedAndANewLowFlagGoesOutPromptly(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	sent := len(s.server.telemetry)

	s.advance(PollInterval)
	s.r.Poll(ctx)
	if len(s.r.Queue) != 0 {
		t.Fatalf("unchanged values queued: %d", len(s.r.Queue))
	}

	s.ccu.set(window+":0", "LOW_BAT", "<boolean>1</boolean>")
	s.advance(PollInterval)
	s.r.Tick(ctx) // polls
	if len(s.r.Queue) != 1 || s.r.promptAt.IsZero() {
		t.Fatalf("queue %d prompt %v", len(s.r.Queue), s.r.promptAt)
	}
	s.advance(PromptDelay)
	s.r.Tick(ctx)
	if len(s.server.telemetry) != sent+1 || len(s.r.Queue) != 0 {
		t.Fatalf("prompt flush: %d %d", len(s.server.telemetry), len(s.r.Queue))
	}
	ev := s.server.telemetry[len(s.server.telemetry)-1]["events"].([]any)[0].(map[string]any)
	if ev["battery"].(map[string]any)["low_battery"] != true {
		t.Fatalf("%v", ev)
	}
}

func TestServerErrorsKeepEventsAndRevokeStops(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.server.status = 503
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	if len(s.r.Queue) != 2 || s.r.notBefore.Sub(s.now) != BackoffMin {
		t.Fatalf("queue %d backoff %v", len(s.r.Queue), s.r.notBefore.Sub(s.now))
	}
	// Survives a restart
	s.r.SaveQueue()
	again := New(s.r.CCU, s.r.BW, "salt", s.r.DataDir, s.r.Log)
	again.Now = s.r.Now
	again.LoadQueue()
	if len(again.Queue) != 2 {
		t.Fatalf("stored queue %d", len(again.Queue))
	}

	s.server.status = 0
	s.advance(BackoffMin)
	s.r.Flush(ctx)
	if len(s.r.Queue) != 0 {
		t.Fatal("retry sent nothing")
	}

	s.r.BW.Token = "bwc_revoked"
	s.r.Heartbeat(ctx)
	if !s.r.Stopped {
		t.Fatal("401 must stop the connector")
	}
}

func TestQueueIsBounded(t *testing.T) {
	s := newSetup(t)
	d := collect.Device{ExternalID: "ccu_x"}
	low := true
	for i := 0; i < QueueMaxEvents+10; i++ {
		v := float64(i%50) / 10
		s.r.enqueue(d, collect.Reading{Voltage: &v, LowBattery: &low, Available: true}, false)
	}
	if len(s.r.Queue) != QueueMaxEvents || s.r.Dropped != 10 {
		t.Fatalf("%d %d", len(s.r.Queue), s.r.Dropped)
	}
	s.advance(QueueMaxAge + time.Minute)
	s.r.prune()
	if len(s.r.Queue) != 0 {
		t.Fatal("old events kept")
	}
	_ = os.Remove(filepath.Join(s.r.DataDir, "queue.json"))
}

// An interface that does not answer (e.g. HmIP-RF still starting after an update) must not make its devices look
// removed: the device list keeps them and the inventory goes out as partial, so the server deactivates nothing.
func TestUnreachableInterfaceKeepsItsDevicesAndSendsAPartialInventory(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	hmipPort := s.r.CCU.Ports["HmIP-RF"]

	s.r.CCU.Ports["HmIP-RF"] = 1 // nothing listens there
	s.advance(ReconcileInterval)
	s.r.Reconcile(ctx)
	if len(s.server.inventories) != 2 {
		t.Fatalf("inventories %d", len(s.server.inventories))
	}
	inv := s.server.inventories[1]
	if inv["final"] != false || len(inv["devices"].([]any)) != 2 {
		t.Fatalf("partial inventory expected with both devices: %v", inv)
	}

	s.r.CCU.Ports["HmIP-RF"] = hmipPort
	s.advance(ReconcileInterval)
	s.r.Reconcile(ctx)
	if inv := s.server.inventories[2]; inv["final"] != true || len(inv["devices"].([]any)) != 2 {
		t.Fatalf("complete inventory again: %v", inv)
	}
}

// The protocol schemas in testdata are a copy for the public repository; inside the monorepo they must match the
// source of truth in docs/integrations/schemas (skipped where that folder does not exist).
func TestSchemaCopiesMatchTheMonorepo(t *testing.T) {
	for _, name := range []string{"inventory", "telemetry"} {
		source := filepath.Join("..", "..", "..", "..", "docs", "integrations", "schemas", name+"-v1.schema.json")
		want, err := os.ReadFile(source)
		if err != nil {
			t.Skip("not inside the monorepo")
		}
		got, err := os.ReadFile(filepath.Join("testdata", "schemas", name+"-v1.schema.json"))
		if err != nil || string(got) != string(want) {
			t.Fatalf("testdata/schemas/%s-v1.schema.json differs from %s: copy it again", name, source)
		}
	}
}

// Right after a CCU restart the interface lists a device but has no cached values for it yet. That is unknown, not
// "no battery": the inventory goes out as partial (the server removes nothing) and the next full sync comes soon.
func TestDeviceWithoutCachedValuesIsNotDroppedAndRetriedSoon(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)

	s.ccu.mu.Lock()
	saved := s.ccu.values[window+":0"]
	delete(s.ccu.values, window+":0")
	s.ccu.mu.Unlock()
	s.advance(ReconcileInterval)
	s.r.Reconcile(ctx)
	inv := s.server.inventories[1]
	if inv["final"] != false || len(inv["devices"].([]any)) != 2 {
		t.Fatalf("partial inventory with the known window contact expected: %v", inv)
	}
	if got := s.r.nextReconcile.Sub(s.now); got != RetryMissingAfter {
		t.Fatalf("next sync in %v", got)
	}

	s.ccu.mu.Lock()
	s.ccu.values[window+":0"] = saved
	s.ccu.mu.Unlock()
	s.advance(RetryMissingAfter)
	s.r.Reconcile(ctx)
	if inv := s.server.inventories[2]; inv["final"] != true || len(inv["devices"].([]any)) != 2 {
		t.Fatalf("complete inventory again: %v", inv)
	}
}

// A smoke alarm whose cached maintenance values lack the low-battery flag for a moment is still a battery device once
// it has been seen as one, also after a restart of the service (known.json in the data directory).
func TestKnownBatteryDeviceStaysWhenTheFlagIsMissingAfterARestart(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)

	// New runner on the same data directory = service restart; the cache now lacks LOW_BAT of the window contact
	s.ccu.mu.Lock()
	delete(s.ccu.values[window+":0"], "LOW_BAT")
	s.ccu.mu.Unlock()
	r2 := New(s.r.CCU, s.r.BW, "salt", s.r.DataDir, s.r.Log)
	r2.CCUUser, r2.Now, r2.Interval = "guest", s.r.Now, s.r.Interval
	r2.LoadConfig(ctx)
	r2.Reconcile(ctx)
	inv := s.server.inventories[len(s.server.inventories)-1]
	if inv["final"] != false || len(inv["devices"].([]any)) != 2 {
		t.Fatalf("known window contact must stay, inventory partial: %v", inv)
	}
}
