package collect

import (
	"strings"
	"testing"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
)

func TestServiceMessagesFromMaintenanceChannel(t *testing.T) {
	plug := ccu.Device{Interface: "HmIP-RF", Address: "0000000000AB02", Type: "HmIP-PSM"}
	got := ServiceMessages(plug, ccu.Meta{Name: "Steckdose", Room: "Küche"}, "salt", map[string]any{
		"UNREACH": true, "STICKY_UNREACH": true, "CONFIG_PENDING": false, "UPDATE_PENDING": true, "DUTY_CYCLE": true,
		"SABOTAGE": false, "ERROR_CODE": 0, "ERROR_OVERHEAT": true, "ERROR_OVERLOAD": "1", "ERROR_POWER": false,
		"LOW_BAT": true, "RSSI_DEVICE": -60,
	})
	codes := []string{}
	for _, m := range got {
		codes = append(codes, m.Code)
		if m.ExternalID != ExternalID("salt", "HmIP-RF", "0000000000AB02") || m.Name != "Steckdose" || m.Room != "Küche" || m.Model != "HmIP-PSM" {
			t.Fatalf("%+v", m)
		}
		if m.Code == bw.CodeError && m.Detail != "ERROR_OVERHEAT,ERROR_OVERLOAD" {
			t.Fatalf("detail %q", m.Detail)
		}
		if m.Code != bw.CodeError && m.Detail != "" {
			t.Fatalf("detail on %s", m.Code)
		}
	}
	if strings.Join(codes, " ") != "duty_cycle error unreachable update_pending" {
		t.Fatalf("codes %v", codes)
	}
}

func TestServiceMessagesSabotageAndQuietDevice(t *testing.T) {
	d := ccu.Device{Interface: "BidCos-RF", Address: "TST0000003", Type: "HM-Sec-SCo"}
	got := ServiceMessages(d, ccu.Meta{}, "salt", map[string]any{"ERROR_SABOTAGE": 1, "CONFIG_PENDING": "true", "LOWBAT": true})
	if len(got) != 2 || got[0].Code != bw.CodeConfigPending || got[1].Code != bw.CodeSabotage || got[0].Name != "" {
		t.Fatalf("%+v", got)
	}
	for _, m := range got {
		if strings.Contains(m.ExternalID+m.Name+m.Detail, "TST0000003") {
			t.Fatal("address sent")
		}
	}
	if ServiceMessages(d, ccu.Meta{}, "salt", map[string]any{"UNREACH": false, "ERROR_CODE": 0, "LOWBAT": true}) != nil {
		t.Fatal("no messages expected")
	}
}

// STICKY_UNREACH: the device answers again, but the CCU keeps the message until it is confirmed in the WebUI.
func TestStickyUnreachIsAnUnreachableMessageWithDetail(t *testing.T) {
	d := ccu.Device{Interface: "HmIP-RF", Address: "0000000000AB09", Type: "HmIP-SWDO"}
	got := ServiceMessages(d, ccu.Meta{}, "salt", map[string]any{"UNREACH": false, "STICKY_UNREACH": true})
	if len(got) != 1 || got[0].Code != bw.CodeUnreachable || got[0].Detail != StickyDetail {
		t.Fatalf("%+v", got)
	}
	// Unreachable right now wins: no sticky detail
	now := ServiceMessages(d, ccu.Meta{}, "salt", map[string]any{"UNREACH": true, "STICKY_UNREACH": true})
	if len(now) != 1 || now[0].Detail != "" {
		t.Fatalf("%+v", now)
	}
}

func TestHubDutyCycle(t *testing.T) {
	if HubDutyCycle(97) != nil {
		t.Fatal("97 % is fine")
	}
	m := HubDutyCycle(98)
	if m == nil || m.ExternalID != "hub" || m.Code != bw.CodeDutyCycle || m.Detail != "BidCos-RF 98 %" {
		t.Fatalf("%+v", m)
	}
}
