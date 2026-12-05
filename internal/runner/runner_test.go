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
	// dutyCycle of the BidCos interface (listBidcosInterfaces)
	dutyCycle int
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
		case "listBidcosInterfaces":
			out = fmt.Sprintf(`<array><data><value><struct><member><name>ADDRESS</name><value>TST9999999</value></member><member><name>CONNECTED</name><value><boolean>1</boolean></value></member><member><name>DUTY_CYCLE</name><value><i4>%d</i4></value></member></struct></value></data></array>`, f.dutyCycle)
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
	// service messages: what the config says, whether the endpoint answers 409 service_messages_disabled
	svcOn    bool
	svc409   bool
	services []map[string]any
}

func (s *fakeServer) handler(t *testing.T, inventory, telemetry, services *jsonschema.Schema) http.HandlerFunc {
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
			_, _ = fmt.Fprintf(w, `{"schema_version":1,"heartbeat_seconds":900,"batch_seconds":300,"max_events_per_batch":100,"max_devices_per_chunk":500,"match_secret":"test-secret-of-the-household","service_messages":%v}`, s.svcOn)
		case "/connector/v1/service-messages":
			if err := services.Validate(inst); err != nil {
				t.Errorf("service messages violate schema: %v", err)
			}
			if s.svc409 {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"code":"service_messages_disabled"}`))
				return
			}
			s.services = append(s.services, m)
			w.WriteHeader(204)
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
	srv := httptest.NewServer(s.handler(t, schema(t, "inventory"), schema(t, "telemetry"), schema(t, "service-messages")))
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
	allowed := map[string]bool{"listBidcosInterfaces": true, "listDevices": true, "system.multicall": true, "Session.login": true, "Device.listAllDetail": true, "Room.getAll": true, "Session.logout": true}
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
	for _, name := range []string{"inventory", "telemetry", "service-messages"} {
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

func (s *setup) lastServices(t *testing.T) []map[string]any {
	t.Helper()
	if len(s.server.services) == 0 {
		t.Fatal("no service messages sent")
	}
	out := []map[string]any{}
	for _, m := range s.server.services[len(s.server.services)-1]["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

// D28: with service messages on, the maintenance channel of every device (also mains devices) and the BidCos duty
// cycle become the complete list, sent when it changes and with every heartbeat; addresses never leave the CCU.
func TestServiceMessagesSentOnChangeAndWithHeartbeat(t *testing.T) {
	s := newSetup(t)
	s.server.svcOn = true
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	if len(s.server.services) != 1 || len(s.lastServices(t)) != 0 {
		t.Fatalf("first (empty) list expected: %v", s.server.services)
	}

	s.advance(PollInterval)
	s.r.Poll(ctx)
	if len(s.server.services) != 1 {
		t.Fatal("unchanged list sent again")
	}

	s.ccu.set(plug+":0", "UNREACH", "<boolean>1</boolean>")
	s.advance(PollInterval)
	s.r.Poll(ctx)
	got := s.lastServices(t)
	if len(got) != 1 || got[0]["code"] != "unreachable" || got[0]["external_id"] != collect.ExternalID("salt", "HmIP-RF", plug) ||
		got[0]["model"] != "HmIP-PSM" || got[0]["name"] != nil {
		t.Fatalf("mains plug unreachable expected: %v", got)
	}

	s.ccu.set(dimmer+":0", "CONFIG_PENDING", "<boolean>1</boolean>")
	s.ccu.set(window+":0", "ERROR_CODE", "<i4>3</i4>")
	s.ccu.mu.Lock()
	s.ccu.dutyCycle = 99
	s.ccu.mu.Unlock()
	s.advance(PollInterval)
	s.r.Poll(ctx)
	codes := map[string]string{}
	for _, m := range s.lastServices(t) {
		codes[m["external_id"].(string)] += m["code"].(string)
	}
	byAddress := func(iface, a string) string { return codes[collect.ExternalID("salt", iface, a)] }
	if len(codes) != 4 || codes["hub"] != "duty_cycle" || byAddress("BidCos-RF", dimmer) != "config_pending" ||
		byAddress("HmIP-RF", window) != "error" || byAddress("HmIP-RF", plug) != "unreachable" {
		t.Fatalf("codes %v", codes)
	}
	for _, m := range s.lastServices(t) {
		if m["external_id"] == collect.ExternalID("salt", "HmIP-RF", window) && (m["name"] != "Fenster Küche" || m["room"] != "Küche" || m["detail"] != "ERROR_CODE") {
			t.Fatalf("window message %v", m)
		}
	}

	sent := len(s.server.services)
	s.r.Heartbeat(ctx)
	if len(s.server.services) != sent+1 || len(s.lastServices(t)) != 4 {
		t.Fatalf("heartbeat must send the list: %d", len(s.server.services))
	}
	if s.r.Status()["service_messages"] != 4 {
		t.Fatalf("status %v", s.r.Status())
	}

	for _, raw := range s.server.raw {
		for _, a := range []string{window, thermostat, plug, dimmer, "TST9999999"} {
			if strings.Contains(raw, a) {
				t.Fatalf("address %s sent: %s", a, raw)
			}
		}
	}
}

func TestServiceMessagesNotSentWhenSwitchedOff(t *testing.T) {
	s := newSetup(t)
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	s.ccu.set(plug+":0", "UNREACH", "<boolean>1</boolean>")
	s.advance(PollInterval)
	s.r.Poll(ctx)
	s.r.Heartbeat(ctx)
	if len(s.server.services) != 0 || s.r.Status()["service_messages"] != 0 {
		t.Fatalf("sent while off: %v", s.server.services)
	}
	for _, m := range s.ccu.methods {
		if m == "listBidcosInterfaces" {
			t.Fatal("duty cycle read while off")
		}
	}

	// Switched on in the app: the next heartbeat brings the config, the next poll reads all devices and sends
	s.server.svcOn = true
	s.advance(time.Minute)
	s.r.Heartbeat(ctx)
	if len(s.server.services) != 0 {
		t.Fatal("list sent before all devices were read again")
	}
	s.r.Tick(ctx)
	if got := s.lastServices(t); len(got) != 1 || got[0]["code"] != "unreachable" {
		t.Fatalf("%v", got)
	}
}

func TestServiceMessagesDisabledAnswerStopsUntilConfigSaysTrue(t *testing.T) {
	s := newSetup(t)
	s.server.svcOn, s.server.svc409 = true, true
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	attempts := func() int { return len(s.server.raw) }
	if s.r.serviceMessages {
		t.Fatal("409 service_messages_disabled must switch sending off")
	}
	before := attempts()
	s.ccu.set(plug+":0", "UNREACH", "<boolean>1</boolean>")
	s.advance(PollInterval)
	s.r.Poll(ctx)
	if attempts() != before || s.r.LastError != "" {
		t.Fatalf("sent after 409 (%d → %d) or error shown: %q", before, attempts(), s.r.LastError)
	}

	s.server.svc409 = false
	s.advance(time.Minute)
	s.r.Heartbeat(ctx) // config still says true
	s.r.Tick(ctx)
	if got := s.lastServices(t); len(got) != 1 {
		t.Fatalf("%v", got)
	}
}

// An interface that does not answer, or a device without cached values, keeps its messages: no data is not "fixed".
func TestServiceMessagesKeptWhileAnInterfaceIsDown(t *testing.T) {
	s := newSetup(t)
	s.server.svcOn = true
	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.ccu.set(plug+":0", "UNREACH", "<boolean>1</boolean>")
	s.r.Reconcile(ctx)
	if len(s.lastServices(t)) != 1 {
		t.Fatal("plug message expected")
	}
	sent := len(s.server.services)

	hmipPort := s.r.CCU.Ports["HmIP-RF"]
	s.r.CCU.Ports["HmIP-RF"] = 1
	s.advance(ReconcileInterval)
	s.r.Reconcile(ctx)
	s.advance(PollInterval)
	s.r.Poll(ctx)
	if len(s.server.services) != sent {
		t.Fatalf("list changed while HmIP-RF was down: %v", s.lastServices(t))
	}

	s.r.CCU.Ports["HmIP-RF"] = hmipPort
	s.ccu.mu.Lock()
	delete(s.ccu.values, plug+":0")
	s.ccu.mu.Unlock()
	s.advance(PollInterval)
	s.r.Poll(ctx)
	s.r.Heartbeat(ctx)
	if got := s.lastServices(t); len(got) != 1 || got[0]["code"] != "unreachable" {
		t.Fatalf("%v", got)
	}
}

// Heating groups of the VirtualDevices process report their own service messages; their process being absent changes
// nothing else (no partial inventory).
func TestGroupServiceMessagesFromVirtualDevices(t *testing.T) {
	s := newSetup(t)
	s.server.svcOn = true
	const group = "INT0000099"
	s.ccu.mu.Lock()
	s.ccu.values[group+":0"] = map[string]string{"UNREACH": "<boolean>1</boolean>"}
	s.ccu.mu.Unlock()
	groups := httptest.NewServer(s.ccu.xmlrpc(device("HmIP-HEATING", group)))
	t.Cleanup(groups.Close)
	s.r.CCU.Ports[ccu.GroupInterface] = port(groups.URL)

	ctx := context.Background()
	s.r.LoadConfig(ctx)
	s.r.Reconcile(ctx)
	got := s.lastServices(t)
	if len(got) != 1 || got[0]["code"] != "unreachable" || got[0]["external_id"] != collect.ExternalID("salt", ccu.GroupInterface, group) {
		t.Fatalf("group message expected: %v", got)
	}
	if inv := s.server.inventories[0]; inv["final"] != true {
		t.Fatalf("groups must not touch the inventory: %v", inv)
	}

	// Sticky after it answers again; then confirmed in the CCU: gone
	s.ccu.set(group+":0", "UNREACH", "<boolean>0</boolean>")
	s.ccu.set(group+":0", "STICKY_UNREACH", "<boolean>1</boolean>")
	s.advance(PollInterval)
	s.r.Poll(ctx)
	if got := s.lastServices(t); len(got) != 1 || got[0]["detail"] != collect.StickyDetail {
		t.Fatalf("sticky expected: %v", got)
	}
	s.ccu.set(group+":0", "STICKY_UNREACH", "<boolean>0</boolean>")
	s.advance(PollInterval)
	s.r.Poll(ctx)
	if got := s.lastServices(t); len(got) != 0 {
		t.Fatalf("confirmed: no message expected: %v", got)
	}
}
