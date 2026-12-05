package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/config"
)

type env struct {
	h        *Handler
	restarts int
	pairs    []map[string]any
}

func newEnv(t *testing.T) *env {
	e := &env{}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any
		ok := true
		switch req.Method {
		case "Session.login":
			ok = req.Params["username"] == "guest" && req.Params["password"] == "pw"
			result = "sess1"
		case "Session.renew":
			ok = req.Params["_session_id_"] == "sess1"
			result = true
		case "Session.logout":
			result = true
		}
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": nil, "error": map[string]any{"message": "access denied"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil})
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.pairs = append(e.pairs, body)
		if body["code"] != "ABCD-EFGH" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"code":"pairing_code_invalid"}`))
			return
		}
		_, _ = w.Write([]byte(`{"connector_id":"c1","token":"bwc_secret_token","config":{}}`))
	}))
	t.Cleanup(func() { web.Close(); srv.Close() })
	u, _ := url.Parse(web.URL)
	c := ccu.New("127.0.0.1")
	c.HTTPPort, _ = strconv.Atoi(u.Port())
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "etc", "config.json")
	cfg, _ := config.Load(cfgPath)
	cfg.ServerURL = "http://127.0.0.1:1" // replaced by NewBW below
	_ = cfg.Save(cfgPath)
	e.h = &Handler{ConfigPath: cfgPath, DataDir: filepath.Join(dir, "data"), CCU: c, Now: time.Now,
		NewBW:   func(string) *bw.Client { return bw.New(srv.URL, "", "test") },
		Restart: func() error { e.restarts++; return nil }}
	return e
}

func (e *env) do(t *testing.T, method, target string, form url.Values, cookie string) (*http.Response, string) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Result(), rec.Body.String()
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func csrf(t *testing.T, html string) string {
	m := csrfRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatal("no csrf token in page")
	}
	return m[1]
}

func TestLoginIsRequired(t *testing.T) {
	e := newEnv(t)
	res, html := e.do(t, "GET", "/addons/batterywatch/index.cgi", nil, "")
	if res.StatusCode != 200 || !strings.Contains(html, `name="action" value="login"`) || strings.Contains(html, `value="pair"`) {
		t.Fatalf("anonymous page:\n%s", html)
	}
	// A forged session cookie or sid does not open the page
	_, html = e.do(t, "GET", "/addons/batterywatch/index.cgi?sid=@other@", nil, "forged")
	if strings.Contains(html, `value="pair"`) {
		t.Fatal("invalid session accepted")
	}
	res, html = e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"login"}, "user": {"guest"}, "password": {"wrong"}}, "")
	if res.StatusCode != 401 || !strings.Contains(html, "Anmeldung fehlgeschlagen") {
		t.Fatalf("%d %s", res.StatusCode, html)
	}
	res, html = e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"login"}, "user": {"guest"}, "password": {"pw"}}, "")
	if !strings.Contains(html, `value="pair"`) {
		t.Fatalf("after login:\n%s", html)
	}
	c := res.Cookies()[0]
	if c.Value != "sess1" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/addons/batterywatch/" {
		t.Fatalf("cookie %+v", c)
	}
	// The WebUI's own session (?sid=@…@) works too
	_, html = e.do(t, "GET", "/addons/batterywatch/index.cgi?sid=@sess1@", nil, "")
	if !strings.Contains(html, `value="pair"`) {
		t.Fatal("sid from the WebUI not accepted")
	}
}

func TestPairingNeedsCSRFAndNeverShowsTheToken(t *testing.T) {
	e := newEnv(t)
	_, html := e.do(t, "GET", "/addons/batterywatch/index.cgi", nil, "sess1")
	token := csrf(t, html)

	res, _ := e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"pair"}, "code": {"ABCD-EFGH"}}, "sess1")
	if res.StatusCode != 403 || len(e.pairs) != 0 {
		t.Fatal("pairing without csrf token")
	}
	_, html = e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"pair"}, "code": {"abcd efgh"}, "csrf": {token}, "name": {"CCU Keller"}}, "sess1")
	cfg, _ := config.Load(e.h.ConfigPath)
	if cfg.Token != "bwc_secret_token" || cfg.ConnectorID != "c1" || e.restarts != 1 {
		t.Fatalf("config %+v restarts %d", cfg, e.restarts)
	}
	if e.pairs[0]["platform"] != "ccu" || e.pairs[0]["name"] != "CCU Keller" {
		t.Fatalf("pair request %v", e.pairs[0])
	}
	if strings.Contains(html, "bwc_secret_token") || !strings.Contains(html, "Gekoppelt.") || !strings.Contains(html, `value="unpair"`) {
		t.Fatalf("page after pairing:\n%s", html)
	}

	// Disconnecting needs the confirmation box
	_, html = e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"unpair"}, "csrf": {token}}, "sess1")
	if cfg, _ = config.Load(e.h.ConfigPath); cfg.Token == "" || !strings.Contains(html, "Häkchen") {
		t.Fatal("unpair without confirmation")
	}
	_, html = e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"unpair"}, "csrf": {token}, "confirm": {"1"}}, "sess1")
	cfg, _ = config.Load(e.h.ConfigPath)
	if cfg.Token != "" || !strings.Contains(html, `value="pair"`) {
		t.Fatal("unpair")
	}
}

// Each request is a separate CGI process: before the first pairing there is no config file yet, and the CSRF token of
// the page must still match on the next request (bug in 0.2.2: "Sitzung abgelaufen" on every form).
func TestCSRFWorksBeforeTheConfigFileExists(t *testing.T) {
	e := newEnv(t)
	cfg, _ := config.Load(e.h.ConfigPath)
	if err := os.Remove(e.h.ConfigPath); err != nil {
		t.Fatal(err)
	}
	_, html := e.do(t, "GET", "/addons/batterywatch/index.cgi?sid=@sess1@", nil, "")
	token := csrf(t, html)
	_, again := e.do(t, "GET", "/addons/batterywatch/index.cgi", nil, "sess1")
	if csrf(t, again) != token {
		t.Fatal("csrf token changes between requests")
	}
	saved, err := config.Load(e.h.ConfigPath)
	if err != nil || saved.Salt == "" {
		t.Fatalf("salt not saved: %v", err)
	}
	// Point the fresh config at the fake server again (removed above), then pair through the form
	saved.ServerURL = cfg.ServerURL
	_ = saved.Save(e.h.ConfigPath)
	res, html := e.do(t, "POST", "/addons/batterywatch/index.cgi", url.Values{"action": {"pair"}, "code": {"ABCD-EFGH"}, "csrf": {token}}, "sess1")
	if res.StatusCode != 200 || strings.Contains(html, "Sitzung abgelaufen") || len(e.pairs) != 1 {
		t.Fatalf("%d pairs=%d\n%s", res.StatusCode, len(e.pairs), html)
	}
}

func TestPairingErrors(t *testing.T) {
	e := newEnv(t)
	_, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1")
	token := csrf(t, html)
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"pair"}, "code": {"12"}, "csrf": {token}}, "sess1")
	if !strings.Contains(html, "XXXX-XXXX.") || len(e.pairs) != 0 {
		t.Fatal("format")
	}
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"pair"}, "code": {"ZZZZ-ZZZZ"}, "csrf": {token}}, "sess1")
	if !strings.Contains(html, "ungültig oder abgelaufen") {
		t.Fatal("invalid code")
	}
}

func TestCCUUserIsCheckedAndPasswordNeverShown(t *testing.T) {
	e := newEnv(t)
	_, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1")
	token := csrf(t, html)
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"ccuUser"}, "ccu_user": {"guest"}, "ccu_password": {"nope"}, "csrf": {token}}, "sess1")
	if !strings.Contains(html, "klappt die Anmeldung") {
		t.Fatal("wrong password stored")
	}
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"ccuUser"}, "ccu_user": {"guest"}, "ccu_password": {"pw"}, "csrf": {token}}, "sess1")
	cfg, _ := config.Load(e.h.ConfigPath)
	if cfg.CCUUser != "guest" || cfg.CCUPassword != "pw" || strings.Contains(html, `value="pw"`) || !strings.Contains(html, "Passwort ist gespeichert") {
		t.Fatalf("%+v\n%s", cfg, html)
	}
	// Empty password field keeps the stored one
	e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"ccuUser"}, "ccu_user": {"guest"}, "ccu_password": {""}, "csrf": {token}}, "sess1")
	if cfg, _ = config.Load(e.h.ConfigPath); cfg.CCUPassword != "pw" {
		t.Fatal("password lost")
	}
	e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"ccuUser"}, "clear": {"1"}, "csrf": {token}}, "sess1")
	if cfg, _ = config.Load(e.h.ConfigPath); cfg.CCUUser != "" || cfg.CCUPassword != "" {
		t.Fatal("not removed")
	}
}

func TestServerOnlyLocalAndChangeUnpairs(t *testing.T) {
	e := newEnv(t)
	cfg, _ := config.Load(e.h.ConfigPath)
	cfg.Token = "bwc_x"
	_ = cfg.Save(e.h.ConfigPath)
	_, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1")
	token := csrf(t, html)
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"server"}, "server_url": {"https://evil.example"}, "csrf": {token}}, "sess1")
	if !strings.Contains(html, "Nur die BatteryWatch-Cloud") {
		t.Fatal("public server accepted")
	}
	e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"server"}, "server_url": {"http://192.168.178.50:8088"}, "csrf": {token}}, "sess1")
	cfg, _ = config.Load(e.h.ConfigPath)
	if cfg.ServerURL != "http://192.168.178.50:8088" || cfg.Token != "" {
		t.Fatalf("%+v", cfg)
	}
}

func TestStatusIsShownAndEnglishWorks(t *testing.T) {
	e := newEnv(t)
	cfg, _ := config.Load(e.h.ConfigPath)
	cfg.Token, cfg.ServerURL = "bwc_x", ""
	_ = cfg.Save(e.h.ConfigPath)
	WriteStatus(e.h.DataDir, Status{Devices: 32, WithMatchKey: 31, LastSuccess: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)})
	req := httptest.NewRequest("GET", "/x/index.cgi", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.AddCookie(&http.Cookie{Name: cookieName, Value: "sess1"})
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	html := rec.Body.String()
	if !strings.Contains(html, "<dd>32</dd>") || !strings.Contains(html, "<dd>31</dd>") || !strings.Contains(html, `Paired with <a href="https://batterywatch.resolved-it.de"`) ||
		!strings.Contains(html, `href="https://batterywatch.resolved-it.de/devices"`) ||
		!strings.Contains(html, `lang="en"`) || !strings.Contains(html, "Names and rooms are missing") {
		t.Fatalf("%s", html)
	}
	if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("security headers")
	}
}

// A service that stopped writing its status (e.g. not started again after an update) is shown as not running, and
// the page can restart it.
func TestSilentServiceIsShownAndCanBeRestarted(t *testing.T) {
	e := newEnv(t)
	cfg, _ := config.Load(e.h.ConfigPath)
	cfg.Token, cfg.ServerURL = "bwc_x", ""
	_ = cfg.Save(e.h.ConfigPath)
	WriteStatus(e.h.DataDir, Status{Devices: 9, LastSuccess: time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-45 * time.Minute)})
	_, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1")
	if !strings.Contains(html, "Dienst läuft nicht") || !strings.Contains(html, `value="restart"`) {
		t.Fatalf("silent service not shown:\n%s", html)
	}
	_, html = e.do(t, "POST", "/x/index.cgi", url.Values{"action": {"restart"}, "csrf": {csrf(t, html)}}, "sess1")
	if e.restarts != 1 || !strings.Contains(html, "Dienst neu gestartet") {
		t.Fatalf("restart %d\n%s", e.restarts, html)
	}

	WriteStatus(e.h.DataDir, Status{Devices: 9, UpdatedAt: time.Now()})
	if _, html = e.do(t, "GET", "/x/index.cgi", nil, "sess1"); strings.Contains(html, "Dienst läuft nicht") {
		t.Fatal("fresh status shown as silent")
	}
}

// D28: the number of open service messages is shown only while BatteryWatch has them switched on.
func TestServiceMessagesCountIsShownWhenSwitchedOn(t *testing.T) {
	e := newEnv(t)
	cfg, _ := config.Load(e.h.ConfigPath)
	cfg.Token, cfg.ServerURL = "bwc_x", ""
	_ = cfg.Save(e.h.ConfigPath)
	WriteStatus(e.h.DataDir, Status{Devices: 9, UpdatedAt: time.Now()})
	if _, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1"); strings.Contains(html, "Servicemeldungen") {
		t.Fatal("count shown while switched off")
	}
	WriteStatus(e.h.DataDir, Status{Devices: 9, ServiceMessagesEnabled: true, ServiceMessages: 3, UpdatedAt: time.Now()})
	if _, html := e.do(t, "GET", "/x/index.cgi", nil, "sess1"); !strings.Contains(html, "<dt>Offene Servicemeldungen</dt><dd>3</dd>") {
		t.Fatalf("count missing:\n%s", html)
	}
}
