// Package config holds the add-on's local settings: server address (D19), pairing result and CCU access.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ProductionURL is the BatteryWatch cloud. Any other server must be on the local network (D19).
const ProductionURL = "https://batterywatch.resolved-it.de"

// Version of the connector; set at build time with -ldflags "-X .../config.Version=…".
var Version = "0.1.0-dev"

// Config is stored as JSON in the add-on's data directory with mode 0600. The token is a secret.
type Config struct {
	// ServerURL: empty = ProductionURL; otherwise only a local address (development, self-hosting)
	ServerURL   string `json:"server_url,omitempty"`
	Token       string `json:"token,omitempty"`
	ConnectorID string `json:"connector_id,omitempty"`
	// Salt pseudonymizes device addresses in external ids; created once, kept across re-pairing
	Salt string `json:"salt"`
	// CCUHost: the CCU's own address; 127.0.0.1 on the CCU itself (add-on). Only local addresses.
	CCUHost string `json:"ccu_host,omitempty"`
	// CCU user for names and rooms (JSON-RPC; a user with guest rights is enough). Empty = no login, names fall back
	// to device type + short address.
	CCUUser     string `json:"ccu_user,omitempty"`
	CCUPassword string `json:"ccu_password,omitempty"`
}

// Load reads the config or returns a new one with a fresh salt.
func Load(path string) (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c.Salt = newSalt()
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.Salt == "" {
		c.Salt = newSalt()
	}
	return c, nil
}

// LoadSaved is Load, but a freshly created salt is written to disk at once. Callers that derive something from the
// salt across processes (the settings page runs as one CGI process per request) must use it: otherwise every request
// of an unpaired add-on gets a new random salt.
func LoadSaved(path string) (*Config, error) {
	c, err := Load(path)
	if err != nil {
		return nil, err
	}
	var stored struct {
		Salt string `json:"salt"`
	}
	data, readErr := os.ReadFile(path)
	if readErr == nil {
		_ = json.Unmarshal(data, &stored)
	}
	if stored.Salt != c.Salt {
		if err := c.Save(path); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Save writes atomically with owner-only permissions.
func (c *Config) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Server returns the validated base URL of the BatteryWatch server.
func (c *Config) Server() (string, error) { return NormalizeServerURL(c.ServerURL) }

// CCU returns the validated CCU host (default 127.0.0.1).
func (c *Config) CCU() (string, error) {
	host := strings.TrimSpace(c.CCUHost)
	if host == "" {
		return "127.0.0.1", nil
	}
	if !IsLocalHost(host) {
		return "", fmt.Errorf("ccu_host %q is not a local address", host)
	}
	return host, nil
}

// NormalizeServerURL accepts the cloud or a server on the local network, never another internet address.
func NormalizeServerURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return ProductionURL, nil
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("server_url: http(s) URL required")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("server_url: only scheme, host and port")
	}
	base := u.Scheme + "://" + strings.ToLower(u.Host)
	if base == ProductionURL {
		return base, nil
	}
	if !IsLocalHost(strings.ToLower(u.Hostname())) {
		return "", errors.New("server_url: only the BatteryWatch cloud or a local address")
	}
	return base, nil
}

var localSuffixes = []string{".local", ".home.arpa", ".localhost", ".lan", ".internal"}

// IsLocalHost: this machine or the local network; names are judged by suffix (no DNS lookup).
func IsLocalHost(host string) bool {
	if host == "localhost" {
		return true
	}
	for _, s := range localSuffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())
}

func newSalt() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
