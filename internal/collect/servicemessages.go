package collect

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
)

// HubExternalID is the external id of the hub itself in service messages (BidCos interface duty cycle).
const HubExternalID = "hub"

// StickyDetail marks an unreachable message that is only sticky: the device answers again, but the CCU keeps showing
// "communication was disturbed" until someone confirms it in the WebUI. Shown, not warned about (server).
const StickyDetail = "STICKY_UNREACH"

// HubDutyCycleLimit: from this duty cycle (percent) the hub reports a duty cycle problem; at 100 % it stops sending.
const HubDutyCycleLimit = 98

// flagCodes: maintenance channel (:0) parameters that are a service message of their own when set.
var flagCodes = map[string]string{
	"UNREACH":        bw.CodeUnreachable,
	"CONFIG_PENDING": bw.CodeConfigPending,
	"UPDATE_PENDING": bw.CodeUpdatePending,
	"SABOTAGE":       bw.CodeSabotage,
	"ERROR_SABOTAGE": bw.CodeSabotage,
	"DUTY_CYCLE":     bw.CodeDutyCycle,
}

// ServiceMessages derives the hub's service messages of one device (battery or mains) from the cached values of its
// maintenance channel :0 (D28). Other ERROR_* parameters that are set (true or non-zero) become one "error" message
// whose detail names them (one message per device and code). Name and room come from the CCU's names; without them
// only the model is sent. Addresses and serials never leave the CCU: the external id is the inventory's pseudonym.
func ServiceMessages(d ccu.Device, meta ccu.Meta, salt string, maintenance map[string]any) []bw.ServiceMessage {
	codes := map[string]bool{}
	var errorParams []string
	for param, v := range maintenance {
		if !active(v) {
			continue
		}
		if code, ok := flagCodes[param]; ok {
			codes[code] = true
		} else if strings.HasPrefix(param, "ERROR_") {
			errorParams = append(errorParams, param)
		}
	}
	sticky := !codes[bw.CodeUnreachable] && active(maintenance["STICKY_UNREACH"])
	if sticky {
		codes[bw.CodeUnreachable] = true
	}
	if len(codes) == 0 && len(errorParams) == 0 {
		return nil
	}
	base := bw.ServiceMessage{
		ExternalID: ExternalID(salt, d.Interface, d.Address),
		Name:       clip(meta.Name, 200),
		Room:       clip(meta.Room, 100),
		Model:      clip(d.Type, 100),
	}
	var out []bw.ServiceMessage
	for code := range codes {
		m := base
		m.Code = code
		if code == bw.CodeUnreachable && sticky {
			m.Detail = StickyDetail
		}
		out = append(out, m)
	}
	if len(errorParams) > 0 {
		sort.Strings(errorParams)
		m := base
		m.Code, m.Detail = bw.CodeError, clip(strings.Join(errorParams, ","), 100)
		out = append(out, m)
	}
	SortServiceMessages(out)
	return out
}

// HubDutyCycle: the message for the hub's BidCos duty cycle, nil below HubDutyCycleLimit.
func HubDutyCycle(percent int) *bw.ServiceMessage {
	if percent < HubDutyCycleLimit {
		return nil
	}
	return &bw.ServiceMessage{ExternalID: HubExternalID, Code: bw.CodeDutyCycle, Detail: fmt.Sprintf("BidCos-RF %d %%", percent)}
}

// SortServiceMessages orders by external id and code, so equal lists compare equal.
func SortServiceMessages(list []bw.ServiceMessage) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].ExternalID != list[j].ExternalID {
			return list[i].ExternalID < list[j].ExternalID
		}
		return list[i].Code < list[j].Code
	})
}

// active: a flag that is set (true) or an error code that is not zero.
func active(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case float64:
		return x != 0
	case string:
		s := strings.TrimSpace(x)
		if strings.EqualFold(s, "true") {
			return true
		}
		f, ok := number(s)
		return ok && f != 0
	}
	return false
}
