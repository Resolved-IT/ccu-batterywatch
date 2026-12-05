// Package runner is the connector's loop (CONNECTORS.md "Timing and resilience"): inventory and all values at start
// and every 6 hours, cached CCU values every 2 minutes, changes batched (server config, default 5 min) but a new
// low-battery flag sent after 30 s, heartbeat every 15 min. With service messages switched on (D28, Plus) every poll
// also reads the maintenance channel of all devices (cached, no radio traffic) and the BidCos duty cycle, and sends
// the complete list when it changes and with every heartbeat. The queue survives restarts, is bounded (5000 events,
// 7 days) and collapses unchanged values. Offline means no data, never invented values. It sends no commands.
package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/collect"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/webui"
)

const (
	PollInterval      = 2 * time.Minute
	ReconcileInterval = 6 * time.Hour
	// RetryMissingAfter: next full sync when some listed devices had no cached values yet (e.g. right after a CCU
	// restart, before battery devices that report rarely, like smoke alarms, have sent anything)
	RetryMissingAfter = 10 * time.Minute
	PromptDelay       = 30 * time.Second
	QueueMaxEvents    = 5000
	QueueMaxAge       = 7 * 24 * time.Hour
	BackoffMin        = 30 * time.Second
	BackoffMax        = 30 * time.Minute
)

// Runner holds the state of one paired connector.
type Runner struct {
	CCU      *ccu.Client
	BW       *bw.Client
	Salt     string
	CCUUser  string
	CCUPass  string
	DataDir  string
	Log      *slog.Logger
	Now      func() time.Time
	Interval func(time.Duration) time.Duration // jitter hook for tests

	Devices map[string]collect.Device
	last    map[string]collect.Reading
	meta    map[string]ccu.Meta
	Queue   []bw.Event
	Dropped int64
	Stopped bool

	matchSecret string
	// known: addresses of devices seen as battery devices at least once (data/known.json, stays on the CCU).
	// A cache that lacks the low-battery flag for a moment does not turn them into mains devices.
	known             map[string]bool
	batch             time.Duration
	heartbeat         time.Duration
	maxEvents         int
	maxDevices        int
	backoff           int
	notBefore         time.Time
	promptAt          time.Time
	nextPoll          time.Time
	nextBatch         time.Time
	nextHeartbeat     time.Time
	nextReconcile     time.Time
	LastSuccess       time.Time
	LastError         string
	namesUnavailable  bool
	reconcileFailures int
	// partial: the last device list missed an interface, so the inventory is not complete (no removals)
	partial bool

	// Service messages (D28): all listed devices (also mains), the messages per device address ("hub" for the hub)
	allDevices      []ccu.Device
	svc             map[string]svcEntry
	serviceMessages bool // config says true
	svcFresh        bool // read all devices since service messages were switched on
	svcSent         string
}

type svcEntry struct {
	iface    string
	messages []bw.ServiceMessage
}

func New(c *ccu.Client, b *bw.Client, salt, dataDir string, log *slog.Logger) *Runner {
	return &Runner{
		CCU: c, BW: b, Salt: salt, DataDir: dataDir, Log: log, Now: time.Now,
		Interval: func(d time.Duration) time.Duration { return time.Duration(float64(d) * (0.8 + 0.4*mrand.Float64())) },
		Devices:  map[string]collect.Device{}, last: map[string]collect.Reading{}, meta: map[string]ccu.Meta{}, svc: map[string]svcEntry{},
		batch: 5 * time.Minute, heartbeat: 15 * time.Minute, maxEvents: 100, maxDevices: 500,
	}
}

// Run loops until ctx ends or the token is refused; the queue is saved on the way out.
func (r *Runner) Run(ctx context.Context) error {
	r.LoadQueue()
	r.LoadConfig(ctx)
	r.Reconcile(ctx)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			r.SaveQueue()
			return nil
		case <-tick.C:
			r.Tick(ctx)
			if r.Stopped {
				r.SaveQueue()
				return bw.ErrUnauthorized
			}
		}
	}
}

// Tick runs whatever is due.
func (r *Runner) Tick(ctx context.Context) {
	now := r.Now()
	switch {
	case !now.Before(r.nextReconcile):
		r.Reconcile(ctx)
	case !now.Before(r.nextPoll):
		r.Poll(ctx)
	}
	if !r.promptAt.IsZero() && !now.Before(r.promptAt) || !now.Before(r.nextBatch) {
		r.promptAt = time.Time{}
		r.nextBatch = now.Add(r.batch)
		r.Flush(ctx)
	}
	if !now.Before(r.nextHeartbeat) {
		r.nextHeartbeat = now.Add(r.heartbeat)
		r.Heartbeat(ctx)
	}
}

// LoadConfig applies the server's config; errors other than a refused token keep the defaults.
func (r *Runner) LoadConfig(ctx context.Context) {
	cfg, err := r.BW.Config(ctx)
	if err != nil {
		if errors.Is(err, bw.ErrUnauthorized) {
			r.handle(err, nil)
		}
		r.Log.Debug("config not loaded, using defaults", "err", err)
		return
	}
	r.apply(cfg)
}

func (r *Runner) apply(cfg *bw.Config) {
	sec := func(v int, def time.Duration) time.Duration {
		if v >= 30 && v <= 86400 {
			return time.Duration(v) * time.Second
		}
		return def
	}
	r.batch = sec(cfg.BatchSeconds, r.batch)
	r.heartbeat = sec(cfg.HeartbeatSeconds, r.heartbeat)
	if cfg.MaxEventsPerBatch > 0 {
		r.maxEvents = cfg.MaxEventsPerBatch
	}
	if cfg.MaxDevicesPerChunk > 0 {
		r.maxDevices = cfg.MaxDevicesPerChunk
	}
	if cfg.ServiceMessages != r.serviceMessages {
		// Switched on: read all devices at the next poll before the first list goes out. Switched off: send nothing;
		// when it comes back, the list goes out again in full.
		r.serviceMessages, r.svcFresh, r.svcSent = cfg.ServiceMessages, false, ""
		if cfg.ServiceMessages && r.nextPoll.After(r.Now()) {
			r.nextPoll = r.Now()
		}
	}
	if l := len(cfg.MatchSecret); l >= 16 && l <= 64 && cfg.MatchSecret != r.matchSecret {
		hadDevices := r.matchSecret != "" || len(r.Devices) > 0
		r.matchSecret = cfg.MatchSecret
		if hadDevices {
			r.nextReconcile = r.Now() // keys change: new inventory soon
		}
	}
}

// Reconcile lists the CCU's devices, sends a complete inventory and the current value of every battery device.
func (r *Runner) Reconcile(ctx context.Context) {
	if r.Stopped {
		return
	}
	now := r.Now()
	r.nextPoll = now.Add(PollInterval)
	// Reconcile sends everything itself; the regular batch and heartbeat follow from here
	r.nextBatch = now.Add(r.batch)
	if r.nextHeartbeat.IsZero() {
		r.nextHeartbeat = now.Add(r.heartbeat)
	}
	list, failed, err := r.CCU.ListDevicesPartial(ctx)
	if err != nil {
		r.reconcileFailures++
		r.nextReconcile = now.Add(min(time.Duration(r.reconcileFailures)*time.Minute, 30*time.Minute))
		r.Log.Warn("CCU not readable", "err", err)
		return
	}
	r.reconcileFailures = 0
	r.nextReconcile = now.Add(ReconcileInterval)

	if names, err := r.CCU.Names(ctx, r.CCUUser, r.CCUPass); err == nil {
		r.meta, r.namesUnavailable = names, false
	} else if !r.namesUnavailable {
		// Keep the last known names; without access the inventory uses type + short address
		r.namesUnavailable = true
		r.Log.Warn("CCU names and rooms not readable (set ccu_user/ccu_password for a read-only CCU user)", "err", err)
	}

	values, valueFailed := r.readValues(ctx, list)
	r.updateDeviceList(list, failed)
	r.updateServiceMessages(ctx, list, values)
	unreachable := map[string]bool{}
	for _, iface := range append(failed, valueFailed...) {
		unreachable[iface] = true
	}
	devices := map[string]collect.Device{}
	missing := 0
	r.loadKnown()
	for _, d := range list {
		v, ok := values[d.Address+":0"]
		battery := ok && collect.IsBatteryDevice(d, v)
		if !battery && !unreachable[d.Interface] && (!ok || r.known[d.Address]) {
			// No cached values yet, or a known battery device whose cache lacks the low-battery flag right now:
			// unknown, not "no battery". Known devices stay; the next full sync comes soon.
			missing++
			if prev, had := r.byAddress(d.Address); had {
				devices[prev.ExternalID] = prev
			} else if r.known[d.Address] {
				dev := collect.Build(d, r.meta[d.Address], r.Salt, r.matchSecret)
				devices[dev.ExternalID] = dev
			}
			continue
		}
		if !battery {
			continue
		}
		r.known[d.Address] = true
		dev := collect.Build(d, r.meta[d.Address], r.Salt, r.matchSecret)
		devices[dev.ExternalID] = dev
	}
	// An interface that did not answer keeps its devices: missing from this round is not gone from the CCU
	for id, d := range r.Devices {
		if _, seen := devices[id]; !seen && unreachable[d.CCU.Interface] {
			devices[id] = d
		}
	}
	if len(unreachable) > 0 {
		r.Log.Warn("CCU interface not reachable, inventory sent as partial", "interfaces", len(unreachable))
	}
	if missing > 0 {
		r.Log.Info("CCU has no cached values for some devices yet, inventory sent as partial", "devices", missing)
		r.nextReconcile = now.Add(RetryMissingAfter)
	}
	r.Devices = devices
	r.saveKnown()
	// Partial snapshot: the server must not take devices of an unreachable interface, or devices without values yet,
	// as removed
	r.partial = len(unreachable) > 0 || missing > 0
	if !r.sendInventory(ctx) {
		return
	}
	for _, d := range r.Devices {
		if _, ok := values[d.CCU.Address+":0"]; ok {
			r.enqueue(d, r.read(d, values), false)
		}
	}
	r.Flush(ctx)
	r.sendServiceMessages(ctx, false)
}

// updateDeviceList keeps all listed devices for service messages; an interface that did not answer keeps its
// devices and their messages (missing from this round is not gone from the CCU).
func (r *Runner) updateDeviceList(list []ccu.Device, failed []string) {
	down := map[string]bool{}
	for _, iface := range failed {
		down[iface] = true
	}
	all := append([]ccu.Device(nil), list...)
	listed := map[string]bool{}
	for _, d := range list {
		listed[d.Address] = true
	}
	for _, d := range r.allDevices {
		if down[d.Interface] && !listed[d.Address] {
			all = append(all, d)
			listed[d.Address] = true
		}
	}
	r.allDevices = all
	for address, e := range r.svc {
		// Groups and the hub are kept up to date in updateServiceMessages
		if address != collect.HubExternalID && e.iface != ccu.GroupInterface && !listed[address] && !down[e.iface] {
			delete(r.svc, address)
		}
	}
}

// updateServiceMessages takes the messages of every device that answered; a device without values this time keeps
// its last messages (no data is not "fixed"). The hub's duty cycle is read only while service messages are on.
func (r *Runner) updateServiceMessages(ctx context.Context, list []ccu.Device, values map[string]map[string]any) {
	for _, d := range list {
		if v, ok := values[d.Address+":0"]; ok {
			r.svc[d.Address] = svcEntry{iface: d.Interface, messages: collect.ServiceMessages(d, r.meta[d.Address], r.Salt, v)}
		}
	}
	if !r.serviceMessages {
		return
	}
	r.updateGroupMessages(ctx)
	if percent, ok, err := r.CCU.BidcosDutyCycle(ctx); err == nil {
		delete(r.svc, collect.HubExternalID)
		if m := collect.HubDutyCycle(percent); ok && m != nil {
			r.svc[collect.HubExternalID] = svcEntry{iface: "BidCos-RF", messages: []bw.ServiceMessage{*m}}
		}
	} // not readable (no BidCos radio, rfd busy): keep the last state
	r.svcFresh = true
}

// updateGroupMessages reads the heating groups (VirtualDevices) and their cached maintenance values. Not readable now
// (no such process, busy): keep the last state. A group that is gone loses its messages.
func (r *Runner) updateGroupMessages(ctx context.Context) {
	groups, err := r.CCU.ListGroups(ctx)
	if err != nil {
		return
	}
	listed := map[string]bool{}
	channels := make([]string, 0, len(groups))
	for _, g := range groups {
		listed[g.Address] = true
		channels = append(channels, g.Address+":0")
	}
	for address, e := range r.svc {
		if e.iface == ccu.GroupInterface && !listed[address] {
			delete(r.svc, address)
		}
	}
	if len(groups) == 0 {
		return
	}
	values, err := r.CCU.Values(ctx, ccu.GroupInterface, channels)
	if err != nil {
		return
	}
	for _, g := range groups {
		if v, ok := values[g.Address+":0"]; ok {
			r.svc[g.Address] = svcEntry{iface: g.Interface, messages: collect.ServiceMessages(g, r.meta[g.Address], r.Salt, v)}
		}
	}
}

// currentServiceMessages is the complete list, sorted, at most bw.MaxServiceMessages.
func (r *Runner) currentServiceMessages() []bw.ServiceMessage {
	list := []bw.ServiceMessage{}
	for _, e := range r.svc {
		list = append(list, e.messages...)
	}
	collect.SortServiceMessages(list)
	if len(list) > bw.MaxServiceMessages {
		list = list[:bw.MaxServiceMessages]
	}
	return list
}

// sendServiceMessages sends the complete list when it changed, or always (heartbeat), while the config says so.
func (r *Runner) sendServiceMessages(ctx context.Context, always bool) {
	if !r.serviceMessages || !r.svcFresh || !r.maySend() {
		return
	}
	list := r.currentServiceMessages()
	data, _ := json.Marshal(list)
	if !always && string(data) == r.svcSent {
		return
	}
	err := r.BW.ServiceMessages(ctx, r.Now(), list)
	switch {
	case err == nil:
		r.svcSent = string(data)
		r.succeeded()
	case errors.Is(err, bw.ErrServiceMessagesDisabled):
		// No Plus or switched off in the app: stop until the config says true again
		r.Log.Info("service messages switched off by BatteryWatch")
		r.serviceMessages, r.svcFresh, r.svcSent = false, false, ""
	case errors.Is(err, bw.ErrRejected):
		r.svcSent = string(data) // the same list would be refused again; the next change is sent
		r.handle(err, nil)
	default:
		r.handle(err, nil)
	}
}

func (r *Runner) knownPath() string { return filepath.Join(r.DataDir, "known.json") }

func (r *Runner) loadKnown() {
	if r.known != nil {
		return
	}
	r.known = map[string]bool{}
	if data, err := os.ReadFile(r.knownPath()); err == nil {
		var list []string
		if json.Unmarshal(data, &list) == nil {
			for _, a := range list {
				r.known[a] = true
			}
		}
	}
}

func (r *Runner) saveKnown() {
	list := make([]string, 0, len(r.known))
	for a := range r.known {
		list = append(list, a)
	}
	sort.Strings(list)
	data, _ := json.Marshal(list)
	if err := os.MkdirAll(r.DataDir, 0o700); err != nil {
		return
	}
	tmp := r.knownPath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, r.knownPath())
	}
}

// byAddress finds a known device by its CCU address (the external id is a salted pseudonym).
func (r *Runner) byAddress(address string) (collect.Device, bool) {
	for _, d := range r.Devices {
		if d.CCU.Address == address {
			return d, true
		}
	}
	return collect.Device{}, false
}

// Poll reads the cached values of the known devices and queues what changed; with service messages on, it reads all
// devices (still cached values only) and sends the service messages when they changed.
func (r *Runner) Poll(ctx context.Context) {
	r.nextPoll = r.Now().Add(PollInterval)
	withMessages := r.serviceMessages && len(r.allDevices) > 0
	if r.Stopped || len(r.Devices) == 0 && !withMessages {
		return
	}
	list := make([]ccu.Device, 0, len(r.Devices))
	for _, d := range r.Devices {
		list = append(list, d.CCU)
	}
	if withMessages {
		list = r.allDevices
	}
	values, _ := r.readValues(ctx, list)
	if withMessages {
		r.updateServiceMessages(ctx, list, values)
		defer r.sendServiceMessages(ctx, false)
	}
	for _, d := range r.Devices {
		if _, ok := values[d.CCU.Address+":0"]; !ok {
			continue // not answered this time: no data, nothing invented
		}
		previous, had := r.last[d.ExternalID]
		reading := r.read(d, values)
		if r.enqueue(d, reading, true) && reading.LowBattery != nil && *reading.LowBattery &&
			(!had || previous.LowBattery == nil || !*previous.LowBattery) && r.promptAt.IsZero() {
			r.promptAt = r.Now().Add(PromptDelay)
		}
	}
}

func (r *Runner) readValues(ctx context.Context, list []ccu.Device) (map[string]map[string]any, []string) {
	byIface := map[string][]string{}
	for _, d := range list {
		byIface[d.Interface] = append(byIface[d.Interface], d.Address+":0")
		if ch, ok := collect.VoltageChannel[d.Type]; ok {
			byIface[d.Interface] = append(byIface[d.Interface], d.Address+":"+itoa(ch))
		}
	}
	out := map[string]map[string]any{}
	var failed []string
	for iface, channels := range byIface {
		v, err := r.CCU.Values(ctx, iface, channels)
		if err != nil {
			r.Log.Warn("CCU values not readable", "interface", iface, "err", err)
			failed = append(failed, iface)
			continue
		}
		for k, m := range v {
			out[k] = m
		}
	}
	return out, failed
}

func (r *Runner) read(d collect.Device, values map[string]map[string]any) collect.Reading {
	var voltage map[string]any
	if ch, ok := collect.VoltageChannel[d.CCU.Type]; ok {
		voltage = values[d.CCU.Address+":"+itoa(ch)]
	}
	return collect.Read(values[d.CCU.Address+":0"], voltage)
}

func (r *Runner) enqueue(d collect.Device, reading collect.Reading, collapse bool) bool {
	if previous, ok := r.last[d.ExternalID]; collapse && ok && reading.Same(&previous) {
		return false
	}
	if !reading.HasValue() && reading.Available {
		return false
	}
	r.last[d.ExternalID] = reading
	r.Queue = append(r.Queue, bw.Event{
		EventID:    d.ExternalID + "-" + randomHex(8),
		ExternalID: d.ExternalID,
		SlotKey:    "main",
		ObservedAt: r.Now().UTC().Format(time.RFC3339),
		Battery:    bw.Battery{Voltage: reading.Voltage, LowBattery: reading.LowBattery},
		Available:  reading.Available,
	})
	r.prune()
	return true
}

func (r *Runner) prune() {
	cutoff := r.Now().Add(-QueueMaxAge)
	kept := r.Queue[:0:0]
	for _, e := range r.Queue {
		if t, err := time.Parse(time.RFC3339, e.ObservedAt); err == nil && t.Before(cutoff) {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) > QueueMaxEvents {
		kept = kept[len(kept)-QueueMaxEvents:]
	}
	r.Dropped += int64(len(r.Queue) - len(kept))
	r.Queue = kept
}

func (r *Runner) sendInventory(ctx context.Context) bool {
	if !r.maySend() {
		return false
	}
	devices := make([]bw.InventoryDevice, 0, len(r.Devices))
	for _, d := range r.Devices {
		devices = append(devices, d.Inventory())
	}
	snapshot := randomHex(16)
	chunks := int(math.Max(1, math.Ceil(float64(len(devices))/float64(r.maxDevices))))
	for i := 0; i < chunks; i++ {
		part := devices[min(i*r.maxDevices, len(devices)):min((i+1)*r.maxDevices, len(devices))]
		if err := r.BW.Inventory(ctx, snapshot, i, i == chunks-1 && !r.partial, part); err != nil {
			r.handle(err, nil)
			return false
		}
	}
	r.succeeded()
	return true
}

// Flush sends queued events in batches and keeps them when a retry makes sense.
func (r *Runner) Flush(ctx context.Context) {
	for len(r.Queue) > 0 && r.maySend() {
		batch := r.Queue[:min(r.maxEvents, len(r.Queue))]
		result, err := r.BW.Telemetry(ctx, batch)
		if err != nil {
			r.handle(err, batch)
			break
		}
		r.succeeded()
		r.Queue = r.Queue[len(batch):]
		if result.Rejected > 0 {
			r.Log.Warn("BatteryWatch rejected events", "rejected", result.Rejected, "of", len(batch))
		}
	}
	r.SaveQueue()
}

func (r *Runner) Heartbeat(ctx context.Context) {
	if !r.maySend() {
		return
	}
	cfg, err := r.BW.Heartbeat(ctx, len(r.Queue), r.Dropped)
	if err != nil {
		r.handle(err, nil)
		return
	}
	r.succeeded()
	r.apply(cfg)
	r.sendServiceMessages(ctx, true)
	r.SaveQueue()
}

func (r *Runner) maySend() bool { return !r.Stopped && !r.Now().Before(r.notBefore) }

func (r *Runner) succeeded() {
	r.backoff, r.notBefore, r.LastSuccess, r.LastError = 0, time.Time{}, r.Now(), ""
}

func (r *Runner) handle(err error, batch []bw.Event) {
	r.LastError = err.Error()
	var limited *bw.RateLimited
	switch {
	case errors.Is(err, bw.ErrUnauthorized):
		r.Log.Error("BatteryWatch refused the connector token; pair again with a new code")
		r.Stopped = true
	case errors.Is(err, bw.ErrRejected):
		if batch != nil {
			r.Log.Error("BatteryWatch rejected a batch; dropped", "events", len(batch), "err", err)
			r.Queue = r.Queue[len(batch):]
			r.Dropped += int64(len(batch))
		}
	case errors.As(err, &limited):
		r.notBefore = r.Now().Add(limited.RetryAfter)
	default:
		r.backoff++
		delay := min(BackoffMax, BackoffMin*time.Duration(1<<min(r.backoff-1, 10)))
		r.notBefore = r.Now().Add(r.Interval(delay))
		r.Log.Debug("BatteryWatch not reachable", "err", err, "retry_in", delay)
	}
}

type stored struct {
	Queue   []bw.Event `json:"queue"`
	Dropped int64      `json:"dropped_events"`
}

func (r *Runner) queuePath() string { return filepath.Join(r.DataDir, "queue.json") }

func (r *Runner) LoadQueue() {
	data, err := os.ReadFile(r.queuePath())
	if err != nil {
		return
	}
	var s stored
	if json.Unmarshal(data, &s) == nil {
		r.Queue, r.Dropped = s.Queue, s.Dropped
		r.prune()
	}
}

// SaveQueue stores the queue and the status the settings page shows (counts and times only).
func (r *Runner) SaveQueue() {
	withKey := 0
	for _, d := range r.Devices {
		if d.MatchKey != "" {
			withKey++
		}
	}
	webui.WriteStatus(r.DataDir, webui.Status{Devices: len(r.Devices), WithMatchKey: withKey, QueueLength: len(r.Queue),
		DroppedEvents: r.Dropped, Stopped: r.Stopped, NamesAvailable: !r.namesUnavailable, LastSuccess: r.LastSuccess,
		LastError: r.LastError, ServiceMessagesEnabled: r.serviceMessages, ServiceMessages: r.openServiceMessages(),
		UpdatedAt: r.Now()})
	r.saveQueue()
}

func (r *Runner) saveQueue() {
	data, _ := json.Marshal(stored{Queue: r.Queue, Dropped: r.Dropped})
	if err := os.MkdirAll(r.DataDir, 0o700); err != nil {
		return
	}
	tmp := r.queuePath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, r.queuePath())
	}
}

// Status for the add-on's info output: counts only, never names, addresses or the token.
func (r *Runner) Status() map[string]any {
	withKey := 0
	for _, d := range r.Devices {
		if d.MatchKey != "" {
			withKey++
		}
	}
	return map[string]any{"devices": len(r.Devices), "devices_with_match_key": withKey, "queue_length": len(r.Queue),
		"dropped_events": r.Dropped, "stopped": r.Stopped, "last_error": r.LastError, "names_available": !r.namesUnavailable,
		"service_messages_enabled": r.serviceMessages, "service_messages": r.openServiceMessages()}
}

// openServiceMessages: number of current service messages, 0 while they are switched off.
func (r *Runner) openServiceMessages() int {
	if !r.serviceMessages {
		return 0
	}
	return len(r.currentServiceMessages())
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func itoa(i int) string { return strconv.Itoa(i) }
