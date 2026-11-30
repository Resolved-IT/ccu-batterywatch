package collect

import (
	"strings"
	"testing"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
)

// Reference vector shared with the server (DeviceMatching.Key) and the HA connector (collector.match_key)
const referenceKey = "5b214bbfe2360f595090511dd0e769cf065fbd6bab61058558b0138e6ac467d7"

func TestMatchKeyEqualsServerAndHomeAssistant(t *testing.T) {
	if got := MatchKey("test-secret", "000a1b2c3d4e5f:0"); got != referenceKey {
		t.Fatalf("got %s", got)
	}
	if MatchKey("test-secret", "3014F711A0000A1B2C3D4E5F") != referenceKey {
		t.Fatal("SGTIN must give the same key")
	}
	if MatchKey("", "000A1B2C3D4E5F") != "" || MatchKey("s", "INT0000001") != "" || MatchKey("s", "BidCoS-RF") != "" {
		t.Fatal("no key without secret or for virtual devices")
	}
	if MatchKey("s", "LEQ1234567") == "" {
		t.Fatal("BidCos address gets a key")
	}
}

func TestExternalIDIsPseudonymous(t *testing.T) {
	id := ExternalID("salt", "HmIP-RF", "000A1B2C3D4E5F")
	if !strings.HasPrefix(id, "ccu_") || len(id) != 36 || strings.Contains(strings.ToUpper(id), "000A1B2C3D4E5F") {
		t.Fatal(id)
	}
	if id == ExternalID("other", "HmIP-RF", "000A1B2C3D4E5F") || id != ExternalID("salt", "HmIP-RF", "000a1b2c3d4e5f") {
		t.Fatal("salted and case-insensitive")
	}
}

func TestReadHmIPAndBidCos(t *testing.T) {
	// HmIP window contact: values as the HMIPServer sends them
	r := Read(map[string]any{"LOW_BAT": false, "UNREACH": false, "OPERATING_VOLTAGE": 1.3, "RSSI_DEVICE": -94}, nil)
	if *r.LowBattery || !r.Available || *r.Voltage != 1.3 {
		t.Fatalf("%+v", r)
	}
	// BidCos thermostat: LOWBAT on :0, voltage on channel 4, unreachable
	r = Read(map[string]any{"LOWBAT": "1", "UNREACH": "1"}, map[string]any{"BATTERY_STATE": 2.2})
	if !*r.LowBattery || r.Available || *r.Voltage != 2.2 {
		t.Fatalf("%+v", r)
	}
	// Smoke alarm without voltage; 0 V means unknown
	r = Read(map[string]any{"LOW_BAT": 0, "UNREACH": 0, "OPERATING_VOLTAGE": 0.0}, nil)
	if r.Voltage != nil || *r.LowBattery || !r.HasValue() {
		t.Fatalf("%+v", r)
	}
	if !r.Same(&Reading{LowBattery: r.LowBattery, Available: true}) {
		t.Fatal("same values")
	}
}

func TestBatteryPoweredAndInventory(t *testing.T) {
	if IsBatteryPowered(map[string]any{"UNREACH": false, "DUTY_CYCLE": false}) {
		t.Fatal("mains device")
	}
	if !IsBatteryPowered(map[string]any{"LOWBAT": false}) || !IsBatteryPowered(map[string]any{"LOW_BAT": false}) {
		t.Fatal("battery device")
	}
	d := Build(ccu.Device{Interface: "HmIP-RF", Address: "000A1B2C3D4E5F", Type: "HmIP-SWDO", Firmware: "1.16.4"}, ccu.Meta{}, "salt", "test-secret")
	inv := d.Inventory()
	if inv.Name != "HmIP-SWDO 3D4E5F" {
		t.Fatalf("fallback name %q", inv.Name)
	}
	if inv.Manufacturer != "eQ-3" || inv.Model != "HmIP-SWDO" || inv.MatchKey != referenceKey || inv.Room != "" {
		t.Fatalf("%+v", inv)
	}
	named := Build(d.CCU, ccu.Meta{Name: "Fenster Küche", Room: "Küche"}, "salt", "")
	if named.Inventory().Name != "Fenster Küche" || named.Inventory().Room != "Küche" || named.Inventory().MatchKey != "" {
		t.Fatalf("%+v", named.Inventory())
	}
}
