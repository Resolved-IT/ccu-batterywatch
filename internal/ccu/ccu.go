// Package ccu reads a CCU3/OpenCCU strictly read-only: device lists and cached values over the interface processes'
// XML-RPC (listDevices, getParamset VALUES, listBidcosInterfaces), names and rooms over the WebUI's JSON-RPC (Session.login,
// Device.listAllDetail, Room.getAll, Session.logout). It never calls setValue, putParamset, programs or scripts:
// the only methods it can send are listed in readMethods.
package ccu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/xmlrpc"
)

// Interface is one radio interface process of the CCU. Wired (2000) and virtual devices have no batteries.
type Interface struct {
	Name string
	Port int
}

// Interfaces read by the connector.
var Interfaces = []Interface{{"HmIP-RF", 2010}, {"BidCos-RF", 2001}}

// GroupInterface: heating groups ("INT000…") of the CCU's VirtualDevices process. No batteries; read only for service
// messages (a group reports its own unreachable/config pending), so its absence never makes an inventory partial.
const GroupInterface = "VirtualDevices"

// groupPort and groupPath: the VirtualDevices XML-RPC endpoint on the CCU (OpenCCU and CCU3)
const (
	groupPort = 9292
	groupPath = "/groups"
)

// readMethods is everything this package ever sends; tests assert it (no writing methods).
var readMethods = map[string]bool{
	"listDevices": true, "getParamset": true, "system.multicall": true, "listBidcosInterfaces": true,
	"Session.login": true, "Session.logout": true, "Session.renew": true, "Device.listAllDetail": true, "Room.getAll": true,
}

// Device is a top-level device (not a channel) of one interface.
type Device struct {
	Interface string
	Address   string
	Type      string
	Firmware  string
}

// Client talks to one CCU.
type Client struct {
	Host string
	// Ports per interface name; defaults from Interfaces (tests point them to fakes)
	Ports map[string]int
	// Paths per interface name (VirtualDevices listens on /groups); default "/"
	Paths    map[string]string
	HTTPPort int
	HTTP     *http.Client
}

// New returns a client for the CCU at host (127.0.0.1 on the CCU itself).
func New(host string) *Client {
	ports := map[string]int{}
	for _, i := range Interfaces {
		ports[i.Name] = i.Port
	}
	ports[GroupInterface] = groupPort
	return &Client{Host: host, Ports: ports, Paths: map[string]string{GroupInterface: groupPath}, HTTPPort: 80,
		HTTP: &http.Client{Timeout: 60 * time.Second}}
}

func (c *Client) xml(iface string) *xmlrpc.Client {
	path := c.Paths[iface]
	if path == "" {
		path = "/"
	}
	x := xmlrpc.New(fmt.Sprintf("http://%s:%d%s", c.Host, c.Ports[iface], path))
	x.HTTP = c.HTTP
	return x
}

func (c *Client) call(ctx context.Context, iface, method string, params ...any) (any, error) {
	if !readMethods[method] {
		return nil, fmt.Errorf("ccu: method %s is not a read method", method)
	}
	return c.xml(iface).Call(ctx, method, params...)
}

// ListDevices returns the top-level devices of every interface that answers; an interface that is not installed
// (e.g. no BidCos radio) is skipped, its error returned only if no interface answered.
func (c *Client) ListDevices(ctx context.Context) ([]Device, error) {
	list, _, err := c.ListDevicesPartial(ctx)
	return list, err
}

// ListDevicesPartial is ListDevices plus the names of the interfaces that did not answer, so a caller can tell a
// device that is gone from one whose interface is just not reachable right now (e.g. HmIP-RF still starting).
func (c *Client) ListDevicesPartial(ctx context.Context) ([]Device, []string, error) {
	var out []Device
	var failed []string
	var errs []error
	answered := 0
	for _, iface := range Interfaces {
		v, err := c.call(ctx, iface.Name, "listDevices")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", iface.Name, err))
			failed = append(failed, iface.Name)
			continue
		}
		answered++
		out = append(out, topLevel(iface.Name, v)...)
	}
	if answered == 0 {
		return nil, failed, errors.Join(errs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, failed, nil
}

// ListGroups lists the heating groups of the VirtualDevices process (empty when the CCU has none). Only for service
// messages; an error means "not readable now", not "no groups".
func (c *Client) ListGroups(ctx context.Context) ([]Device, error) {
	v, err := c.call(ctx, GroupInterface, "listDevices")
	if err != nil {
		return nil, err
	}
	out := topLevel(GroupInterface, v)
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

// topLevel turns a listDevices answer into its top-level devices (channels left out).
func topLevel(iface string, v any) []Device {
	var out []Device
	list, _ := v.([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		address, _ := m["ADDRESS"].(string)
		if address == "" || strings.Contains(address, ":") {
			continue // channels
		}
		typ, _ := m["TYPE"].(string)
		fw, _ := m["FIRMWARE"].(string)
		out = append(out, Device{Interface: iface, Address: address, Type: typ, Firmware: fw})
	}
	return out
}

// Values reads the cached VALUES paramset of the given channels ("ADDRESS:0") of one interface in one
// system.multicall. These come from the interface process's cache: no radio traffic, no duty cycle.
// A channel that answers with a fault is missing from the result.
func (c *Client) Values(ctx context.Context, iface string, channels []string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	for start := 0; start < len(channels); start += 50 {
		end := min(start+50, len(channels))
		calls := make([]any, 0, end-start)
		for _, ch := range channels[start:end] {
			calls = append(calls, map[string]any{"methodName": "getParamset", "params": []any{ch, "VALUES"}})
		}
		v, err := c.call(ctx, iface, "system.multicall", calls)
		if err != nil {
			return nil, err
		}
		results, _ := v.([]any)
		for i, r := range results {
			if i >= end-start {
				break
			}
			// rfd wraps each result in a one-element array (as the spec says), HMIPServer does not; faults are
			// structs with faultCode
			if arr, ok := r.([]any); ok && len(arr) == 1 {
				r = arr[0]
			}
			if m, ok := r.(map[string]any); ok {
				if _, fault := m["faultCode"]; !fault {
					out[channels[start+i]] = m
				}
			}
		}
	}
	return out, nil
}

// BidcosDutyCycle reads the duty cycle (percent of the legal transmit time used) of the BidCos radio interfaces
// (listBidcosInterfaces of rfd, local, no radio traffic) and returns the highest; ok = false when BidCos is not
// installed or reports none. The interfaces' addresses (serials) are not returned.
func (c *Client) BidcosDutyCycle(ctx context.Context) (int, bool, error) {
	v, err := c.call(ctx, "BidCos-RF", "listBidcosInterfaces")
	if err != nil {
		return 0, false, err
	}
	list, _ := v.([]any)
	highest, ok := 0, false
	for _, e := range list {
		m, _ := e.(map[string]any)
		var dc int
		switch x := m["DUTY_CYCLE"].(type) {
		case int:
			dc = x
		case float64:
			dc = int(x)
		default:
			continue
		}
		if !ok || dc > highest {
			highest, ok = dc, true
		}
	}
	return highest, ok, nil
}

// Meta is what the WebUI knows about a device: the name a person gave it and its room.
type Meta struct {
	Name string
	Room string
}

// ErrLogin means the CCU refused the JSON-RPC login (user or password wrong, or no rights).
var ErrLogin = errors.New("ccu: login refused")

// ErrNoUser: no CCU user configured, so the connector does not log in at all (names fall back to type + address).
var ErrNoUser = errors.New("ccu: no user configured for names and rooms")

// Names reads device names and rooms over the WebUI's JSON-RPC with a read-only session, keyed by device address.
func (c *Client) Names(ctx context.Context, user, password string) (map[string]Meta, error) {
	if user == "" {
		return nil, ErrNoUser
	}
	session, err := c.Login(ctx, user, password)
	if err != nil {
		return nil, err
	}
	defer c.Logout(context.WithoutCancel(ctx), session)

	var devices []struct {
		Address  string `json:"address"`
		Name     string `json:"name"`
		Channels []struct {
			ID    string `json:"id"`
			Index int    `json:"index"`
		} `json:"channels"`
	}
	if err := c.jsonrpc(ctx, "Device.listAllDetail", map[string]any{"_session_id_": session}, &devices); err != nil {
		return nil, err
	}
	var rooms []struct {
		Name       string   `json:"name"`
		ChannelIDs []string `json:"channelIds"`
	}
	if err := c.jsonrpc(ctx, "Room.getAll", map[string]any{"_session_id_": session}, &rooms); err != nil {
		return nil, err
	}
	roomOf := map[string]string{}
	for _, r := range rooms {
		for _, id := range r.ChannelIDs {
			if _, taken := roomOf[id]; !taken {
				roomOf[id] = RoomName(r.Name)
			}
		}
	}
	out := map[string]Meta{}
	for _, d := range devices {
		meta := Meta{Name: strings.TrimSpace(d.Name)}
		// Room of the lowest channel that is in a room (channel 0 is rarely assigned)
		sort.Slice(d.Channels, func(i, j int) bool { return d.Channels[i].Index < d.Channels[j].Index })
		for _, ch := range d.Channels {
			if room := roomOf[ch.ID]; room != "" {
				meta.Room = room
				break
			}
		}
		out[strings.ToUpper(d.Address)] = meta
	}
	return out, nil
}

// Login opens a WebUI session (JSON-RPC Session.login) and returns its id.
func (c *Client) Login(ctx context.Context, user, password string) (string, error) {
	var session string
	if err := c.jsonrpc(ctx, "Session.login", map[string]any{"username": user, "password": password}, &session); err != nil || session == "" {
		return "", fmt.Errorf("%w: %v", ErrLogin, err)
	}
	return session, nil
}

// Logout ends a WebUI session.
func (c *Client) Logout(ctx context.Context, session string) {
	_ = c.jsonrpc(ctx, "Session.logout", map[string]any{"_session_id_": session}, nil)
}

// ValidSession: the CCU knows the WebUI session (Session.renew also keeps it alive).
func (c *Client) ValidSession(ctx context.Context, session string) bool {
	var ok bool
	return session != "" && c.jsonrpc(ctx, "Session.renew", map[string]any{"_session_id_": session}, &ok) == nil && ok
}

func (c *Client) jsonrpc(ctx context.Context, method string, params map[string]any, result any) error {
	if !readMethods[method] {
		return fmt.Errorf("ccu: method %s is not a read method", method)
	}
	body, _ := json.Marshal(map[string]any{"version": "1.1", "method": method, "params": params, "id": 1})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s:%d/api/homematic.cgi", c.Host, c.HTTPPort), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return fmt.Errorf("json-rpc %s: %w", method, err)
	}
	if answer.Error != nil {
		// Never log the CCU's message verbatim at higher levels: it may echo parameters
		return fmt.Errorf("json-rpc %s refused", method)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(answer.Result, result)
}

// RoomName turns the CCU's built-in room keys ("${roomKitchen}") into names; unknown keys become empty.
func RoomName(name string) string {
	name = strings.TrimSpace(name)
	if !strings.HasPrefix(name, "${") {
		return name
	}
	return builtinRooms[strings.TrimSuffix(strings.TrimPrefix(name, "${"), "}")]
}

var builtinRooms = map[string]string{
	"roomBathroom": "Bad", "roomBedroom": "Schlafzimmer", "roomChildrensRoom1": "Kinderzimmer 1",
	"roomChildrensRoom2": "Kinderzimmer 2", "roomGarage": "Garage", "roomGarden": "Garten", "roomGuestWC": "Gäste-WC",
	"roomHWR": "Hauswirtschaftsraum", "roomKitchen": "Küche", "roomLiving": "Wohnzimmer", "roomOffice": "Büro",
	"roomTerrace": "Terrasse", "roomCellar": "Keller", "roomDiningRoom": "Esszimmer", "roomHall": "Flur",
	"roomStaircase": "Treppenhaus", "roomGuestRoom": "Gästezimmer", "roomAttic": "Dachboden",
}
