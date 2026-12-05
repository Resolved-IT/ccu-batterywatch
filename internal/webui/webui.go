// Package webui is the add-on's settings page in the CCU WebUI (Einstellungen → Systemsteuerung → Zusatzsoftware →
// BatteryWatch → Einstellen). It runs as a CGI program under the CCU's own web server: no extra port. Access needs
// a valid CCU WebUI session — the one the WebUI passes as ?sid=, or a login with a CCU user on this page — checked
// against the CCU's JSON-RPC on every request. Forms carry a CSRF token bound to the session. The page pairs the
// connector, stores an optional CCU user for names and rooms and shows the status; it never shows the token or a
// stored password.
package webui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/config"
)

//go:embed page.html
var files embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"t":             func(m map[string]string, k string) string { return m[k] },
	"replaceServer": func(server, text string) string { return strings.ReplaceAll(text, "{server}", server) },
}).ParseFS(files, "page.html"))

const cookieName = "bw_sid"

var (
	sessionRe = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	codeRe    = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{8}$`)
)

// Handler serves the settings page.
type Handler struct {
	ConfigPath string
	DataDir    string
	CCU        *ccu.Client
	// NewBW creates the protocol client for pairing (tests point it to a fake server)
	NewBW func(server string) *bw.Client
	// Restart restarts the add-on service after the config changed
	Restart func() error
	Now     func() time.Time
}

type view struct {
	T           map[string]string
	Lang        string
	LoggedIn    bool
	CSRF        string
	Message     string
	Error       string
	Paired      bool
	ConnectorID string
	Server      string
	Custom      bool
	CCUUser     string
	PasswordSet bool
	Status      *Status
	Version     string
	// Silent: paired, but the service has not written its status for StaleAfter (not running or hanging)
	Silent bool
}

// StaleAfter: the service writes its status at least with every heartbeat (15 minutes)
const StaleAfter = 30 * time.Minute

// Status is what the service writes to data/status.json: counts and times only.
type Status struct {
	Devices        int       `json:"devices"`
	WithMatchKey   int       `json:"devices_with_match_key"`
	QueueLength    int       `json:"queue_length"`
	DroppedEvents  int64     `json:"dropped_events"`
	Stopped        bool      `json:"stopped"`
	NamesAvailable bool      `json:"names_available"`
	LastSuccess    time.Time `json:"last_success"`
	LastError      string    `json:"last_error"`
	// Service messages (D28, Plus): switched on by BatteryWatch, and how many the hub shows right now
	ServiceMessagesEnabled bool      `json:"service_messages_enabled"`
	ServiceMessages        int       `json:"service_messages"`
	UpdatedAt              time.Time `json:"updated_at"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; form-action 'self'; frame-ancestors 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	ctx := r.Context()
	v := &view{Lang: "de", T: de, Version: config.Version}
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Accept-Language")), "en") {
		v.Lang, v.T = "en", en
	}

	// The WebUI opens the page with ?sid=@…@; afterwards the session lives in a cookie for this path only
	sid := ""
	if q := strings.Trim(r.URL.Query().Get("sid"), "@"); sessionRe.MatchString(q) {
		sid = q
	} else if c, err := r.Cookie(cookieName); err == nil && sessionRe.MatchString(c.Value) {
		sid = c.Value
	}
	if sid != "" && !h.CCU.ValidSession(ctx, sid) {
		sid = ""
	}

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		action := r.PostForm.Get("action")
		if action == "login" {
			s, err := h.CCU.Login(ctx, strings.TrimSpace(r.PostForm.Get("user")), r.PostForm.Get("password"))
			if err != nil {
				v.Error = v.T["loginFailed"]
				h.render(w, v, http.StatusUnauthorized)
				return
			}
			sid = s
		} else {
			if sid == "" || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(h.csrf(sid))) {
				v.Error = v.T["sessionExpired"]
				h.render(w, v, http.StatusForbidden)
				return
			}
			v.Message, v.Error = h.act(ctx, action, r, sid, v.T)
			if action == "logout" {
				h.CCU.Logout(ctx, sid)
				http.SetCookie(w, &http.Cookie{Name: cookieName, Path: cookiePath(r), MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
				h.render(w, v, http.StatusOK)
				return
			}
		}
	}

	if sid == "" {
		h.render(w, v, http.StatusOK)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: sid, Path: cookiePath(r), HttpOnly: true, SameSite: http.SameSiteStrictMode})
	v.LoggedIn, v.CSRF = true, h.csrf(sid)
	cfg, err := config.Load(h.ConfigPath)
	if err != nil {
		v.Error = v.T["configBroken"]
		h.render(w, v, http.StatusInternalServerError)
		return
	}
	v.Paired, v.ConnectorID = cfg.Token != "", cfg.ConnectorID
	v.Server, _ = cfg.Server()
	v.Custom = v.Server != config.ProductionURL
	v.CCUUser, v.PasswordSet = cfg.CCUUser, cfg.CCUPassword != ""
	v.Status = h.status()
	v.Silent = v.Paired && v.Status != nil && !v.Status.Stopped && h.Now().Sub(v.Status.UpdatedAt) > StaleAfter
	h.render(w, v, http.StatusOK)
}

// act changes the config; returns a message or an error text (never a secret).
func (h *Handler) act(ctx context.Context, action string, r *http.Request, sid string, t map[string]string) (string, string) {
	cfg, err := config.Load(h.ConfigPath)
	if err != nil {
		return "", t["configBroken"]
	}
	switch action {
	case "pair":
		code := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(r.PostForm.Get("code")))
		if !codeRe.MatchString(code) {
			return "", t["codeFormat"]
		}
		server, err := cfg.Server()
		if err != nil {
			return "", t["serverInvalid"]
		}
		name := strings.TrimSpace(r.PostForm.Get("name"))
		if name == "" || len([]rune(name)) > 100 {
			name = "CCU"
		}
		res, err := h.NewBW(server).Pair(ctx, code[:4]+"-"+code[4:], name)
		switch {
		case errors.Is(err, bw.ErrPairingCodeInvalid):
			return "", t["codeInvalid"]
		case err != nil:
			return "", t["serverUnreachable"]
		}
		cfg.Token, cfg.ConnectorID = res.Token, res.ConnectorID
		return h.save(cfg, t["paired"], t)
	case "restart":
		if h.Restart == nil || h.Restart() != nil {
			return "", t["restartFailed"]
		}
		return t["restarted"], ""
	case "unpair":
		if r.PostForm.Get("confirm") == "" {
			return "", t["unpairNotConfirmed"]
		}
		cfg.Token, cfg.ConnectorID = "", ""
		_ = os.Remove(filepath.Join(h.DataDir, "status.json"))
		return h.save(cfg, t["unpaired"], t)
	case "ccuUser":
		user := strings.TrimSpace(r.PostForm.Get("ccu_user"))
		password := r.PostForm.Get("ccu_password")
		if r.PostForm.Get("clear") != "" || user == "" {
			cfg.CCUUser, cfg.CCUPassword = "", ""
			return h.save(cfg, t["ccuUserRemoved"], t)
		}
		if password == "" && user == cfg.CCUUser {
			password = cfg.CCUPassword // unchanged password field stays empty in the form
		}
		// Checked once with the CCU before it is stored
		s, err := h.CCU.Login(ctx, user, password)
		if err != nil {
			return "", t["ccuUserInvalid"]
		}
		h.CCU.Logout(ctx, s)
		cfg.CCUUser, cfg.CCUPassword = user, password
		return h.save(cfg, t["ccuUserSaved"], t)
	case "server":
		server, err := config.NormalizeServerURL(r.PostForm.Get("server_url"))
		if err != nil {
			return "", t["serverInvalid"]
		}
		if server == config.ProductionURL {
			server = ""
		}
		if server != cfg.ServerURL {
			// Another server knows neither this token nor the connector: pair again there
			cfg.ServerURL, cfg.Token, cfg.ConnectorID = server, "", ""
		}
		return h.save(cfg, t["serverSaved"], t)
	case "logout":
		return t["loggedOut"], ""
	}
	return "", t["unknownAction"]
}

func (h *Handler) save(cfg *config.Config, ok string, t map[string]string) (string, string) {
	if err := cfg.Save(h.ConfigPath); err != nil {
		return "", t["configBroken"]
	}
	if h.Restart != nil {
		if err := h.Restart(); err != nil {
			return ok, t["restartFailed"]
		}
	}
	return ok, ""
}

func (h *Handler) status() *Status {
	data, err := os.ReadFile(filepath.Join(h.DataDir, "status.json"))
	if err != nil {
		return nil
	}
	var s Status
	if json.Unmarshal(data, &s) != nil {
		return nil
	}
	return &s
}

// csrf token bound to the CCU session and this installation's salt. The salt must be on disk: each request is its own
// CGI process, and a salt created per request would never match the token of the page before.
func (h *Handler) csrf(sid string) string {
	cfg, _ := config.LoadSaved(h.ConfigPath)
	salt := ""
	if cfg != nil {
		salt = cfg.Salt
	}
	mac := hmac.New(sha256.New, []byte("csrf:"+salt))
	mac.Write([]byte(sid))
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handler) render(w http.ResponseWriter, v *view, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = page.Execute(w, v)
}

func cookiePath(r *http.Request) string {
	p := r.URL.Path
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i+1]
	}
	return "/"
}

// WriteStatus is called by the service: counts and times for the page.
func WriteStatus(dataDir string, s Status) {
	data, _ := json.Marshal(s)
	if os.MkdirAll(dataDir, 0o700) != nil {
		return
	}
	tmp := filepath.Join(dataDir, "status.json.tmp")
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dataDir, "status.json"))
	}
}
