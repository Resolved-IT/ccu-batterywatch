// Package collect turns what the CCU reports into BatteryWatch inventory and readings. Battery-powered devices are
// those whose maintenance channel (:0) has LOW_BAT (HmIP) or LOWBAT (BidCos). Values: low flag, OPERATING_VOLTAGE
// (HmIP) or BATTERY_STATE (some BidCos thermostats) in volts — never converted to a percentage — and UNREACH as
// availability. Device addresses are pseudonymized in external ids and only leave the CCU as HMAC match keys (D20).
package collect

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
)

// VoltageChannel: BidCos models that report the battery voltage on a channel other than :0 (BATTERY_STATE, V).
var VoltageChannel = map[string]int{"HM-CC-RT-DN": 4, "HM-TC-IT-WM-W-EU": 2}

// Device is one battery-powered CCU device as the server knows it.
type Device struct {
	CCU        ccu.Device
	ExternalID string
	Name       string
	Room       string
	MatchKey   string
}

// Reading of the main slot; nil = not reported.
type Reading struct {
	Voltage    *float64
	LowBattery *bool
	Available  bool
}

func (r Reading) Same(o *Reading) bool {
	return o != nil && eqF(r.Voltage, o.Voltage) && eqB(r.LowBattery, o.LowBattery) && r.Available == o.Available
}

func (r Reading) HasValue() bool { return r.Voltage != nil || r.LowBattery != nil }

// ExternalID is a stable pseudonym of interface + address; the server never sees the address.
func ExternalID(salt, iface, address string) string {
	sum := sha256.Sum256([]byte(salt + ":" + iface + ":" + strings.ToUpper(address)))
	return "ccu_" + hex.EncodeToString(sum[:])[:32]
}

var (
	hmAddress = regexp.MustCompile(`^(?:[0-9A-F]{14}|[A-Z]{3}[0-9]{7})$`)
	hmipSgtin = regexp.MustCompile(`^3014F711A0([0-9A-F]{14})$`)
)

// HomematicAddress normalizes like the HA connector (collector.homematic_address): upper case, no channel or
// separators, SGTIN → 14-digit address; virtual devices (INT…, CUX…) are unique only per CCU and get none.
func HomematicAddress(value string) string {
	a := strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.SplitN(value, ":", 2)[0]))
	if m := hmipSgtin.FindStringSubmatch(a); m != nil {
		a = m[1]
	}
	if !hmAddress.MatchString(a) || strings.HasPrefix(a, "INT") || strings.HasPrefix(a, "CUX") {
		return ""
	}
	return a
}

// MatchKey = hex HMAC-SHA256(secret, "homematic:<ADDRESS>") — the same as Home Assistant computes for the device.
func MatchKey(secret, address string) string {
	a := HomematicAddress(address)
	if secret == "" || a == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("homematic:" + a))
	return hex.EncodeToString(mac.Sum(nil))
}

// MainsPowered: models that report LOWBAT although they run on mains (checked on a real CCU 30.11.2026).
var MainsPowered = map[string]bool{"HM-LC-RGBW-WM": true}

// IsBatteryDevice: a battery model whose maintenance channel reports a low-battery flag.
func IsBatteryDevice(d ccu.Device, values map[string]any) bool {
	return !MainsPowered[d.Type] && IsBatteryPowered(values)
}

// IsBatteryPowered: the maintenance channel reports a low-battery flag.
func IsBatteryPowered(values map[string]any) bool {
	_, hmip := values["LOW_BAT"]
	_, bidcos := values["LOWBAT"]
	return hmip || bidcos
}

// Build makes the device for the inventory; meta may be empty (no JSON-RPC access): name = type + short address.
func Build(d ccu.Device, meta ccu.Meta, salt, secret string) Device {
	name := meta.Name
	if name == "" {
		short := d.Address
		if len(short) > 6 {
			short = short[len(short)-6:]
		}
		name = fmt.Sprintf("%s %s", d.Type, short)
	}
	return Device{CCU: d, ExternalID: ExternalID(salt, d.Interface, d.Address), Name: name, Room: meta.Room, MatchKey: MatchKey(secret, d.Address)}
}

// Inventory entry (inventory-v1). Manufacturer eQ-3, model = CCU device type (matches the battery catalog).
func (d Device) Inventory() bw.InventoryDevice {
	return bw.InventoryDevice{
		ExternalID:   d.ExternalID,
		Name:         clip(d.Name, 200),
		Room:         clip(d.Room, 100),
		Manufacturer: "eQ-3",
		Model:        clip(d.CCU.Type, 200),
		HwVersion:    clip(d.CCU.Firmware, 100),
		MatchKey:     d.MatchKey,
		Slots:        []bw.Slot{{SlotKey: "main"}},
	}
}

// Read combines the maintenance channel and, for some BidCos thermostats, the voltage channel.
func Read(maintenance, voltageChannel map[string]any) Reading {
	r := Reading{Available: !boolOf(maintenance["UNREACH"])}
	if v, ok := maintenance["LOW_BAT"]; ok {
		b := boolOf(v)
		r.LowBattery = &b
	} else if v, ok := maintenance["LOWBAT"]; ok {
		b := boolOf(v)
		r.LowBattery = &b
	}
	if v := volts(maintenance["OPERATING_VOLTAGE"]); v != nil {
		r.Voltage = v
	} else if voltageChannel != nil {
		r.Voltage = volts(voltageChannel["BATTERY_STATE"])
	}
	return r
}

// volts: 0 means "not known" on the CCU (a device cannot report at 0 V); outside 0–60 V is not a battery value.
func volts(v any) *float64 {
	f, ok := number(v)
	if !ok || f <= 0 || f > 60 || math.IsNaN(f) {
		return nil
	}
	f = math.Round(f*1000) / 1000
	return &f
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

func boolOf(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	}
	return false
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func eqF(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func eqB(a, b *bool) bool    { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
