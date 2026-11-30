// batterywatch-ccu sends battery values of a CCU3/OpenCCU to BatteryWatch. It runs as a CCU add-on, reads the CCU
// read-only and talks to the BatteryWatch cloud over outbound HTTPS only. It never controls a device.
//
//	batterywatch-ccu run            loop (started by the add-on's rc.d script)
//	batterywatch-ccu pair CODE      pair with a code from the app (Settings → Connectors)
//	batterywatch-ccu scan           read-only check of the CCU: battery devices per type, names readable?
//	batterywatch-ccu cgi            settings page in the CCU WebUI (CGI, called by www/index.cgi)
//	batterywatch-ccu status         paired?, server, counts
//	batterywatch-ccu version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"log/syslog"
	"net/http/cgi"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/bw"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/ccu"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/collect"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/config"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/runner"
	"github.com/Resolved-IT/batterywatch/connectors/ccu/internal/webui"
)

const addonDir = "/usr/local/addons/batterywatch"

func main() {
	flags := flag.NewFlagSet("batterywatch-ccu", flag.ExitOnError)
	cfgPath := flags.String("config", addonDir+"/etc/config.json", "config file (contains the token, mode 0600)")
	dataDir := flags.String("data", addonDir+"/data", "directory for the event queue")
	name := flags.String("name", "CCU", "connector name suggestion when pairing (the name given in the app wins)")
	verbose := flags.Bool("v", false, "debug logging")
	toSyslog := flags.Bool("syslog", false, "log to the CCU's syslog (add-on service) instead of stderr")
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	_ = flags.Parse(args)

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	var out io.Writer = os.Stderr
	if *toSyslog {
		if w, err := syslog.New(syslog.LOG_INFO|syslog.LOG_DAEMON, "batterywatch"); err == nil {
			out = w
		}
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "run":
		err = run(ctx, *cfgPath, *dataDir, log)
	case "pair":
		err = pair(ctx, *cfgPath, flags.Arg(0), *name)
	case "scan":
		err = scan(ctx, *cfgPath)
	case "cgi":
		err = serveCGI(*cfgPath, *dataDir)
	case "status":
		err = status(*cfgPath)
	case "version":
		fmt.Println(config.Version)
	default:
		err = fmt.Errorf("unknown command %q (run, pair, scan, status, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "batterywatch-ccu:", err)
		os.Exit(1)
	}
}

// run waits until the connector is paired, then loops; a refused token waits for a new pairing.
func run(ctx context.Context, cfgPath, dataDir string, log *slog.Logger) error {
	refused := ""
	for {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return err
		}
		if cfg.Token == "" || cfg.Token == refused {
			if cfg.Token == "" {
				log.Info("not paired yet: batterywatch-ccu pair XXXX-XXXX (code from the app, Settings → Connectors)")
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Minute):
				continue
			}
		}
		server, err := cfg.Server()
		if err != nil {
			return err
		}
		host, err := cfg.CCU()
		if err != nil {
			return err
		}
		if err := cfg.Save(cfgPath); err != nil { // keeps a freshly created salt
			return err
		}
		r := runner.New(ccu.New(host), bw.New(server, cfg.Token, config.Version), cfg.Salt, dataDir, log)
		r.CCUUser, r.CCUPass = cfg.CCUUser, cfg.CCUPassword
		log.Info("BatteryWatch CCU connector started", "version", config.Version, "server", server)
		err = r.Run(ctx)
		if errors.Is(err, bw.ErrUnauthorized) {
			refused = cfg.Token
			continue
		}
		return err
	}
}

var pairingCode = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{8}$`)

func pair(ctx context.Context, cfgPath, code, name string) error {
	normalized := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
	if !pairingCode.MatchString(normalized) {
		return errors.New("pairing code looks like XXXX-XXXX (from the app: Settings → Connectors)")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	server, err := cfg.Server()
	if err != nil {
		return err
	}
	result, err := bw.New(server, "", config.Version).Pair(ctx, normalized[:4]+"-"+normalized[4:], name)
	if err != nil {
		return err
	}
	cfg.Token, cfg.ConnectorID = result.Token, result.ConnectorID
	if err := cfg.Save(cfgPath); err != nil {
		return err
	}
	fmt.Println("Paired. The connector starts sending within a minute.")
	return nil
}

// scan reads the CCU like the connector does and prints counts only (no addresses, no names): nothing is sent.
func scan(ctx context.Context, cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	host, err := cfg.CCU()
	if err != nil {
		return err
	}
	c := ccu.New(host)
	list, err := c.ListDevices(ctx)
	if err != nil {
		return err
	}
	byIface := map[string][]string{}
	for _, d := range list {
		byIface[d.Interface] = append(byIface[d.Interface], d.Address+":0")
		if ch, ok := collect.VoltageChannel[d.Type]; ok {
			byIface[d.Interface] = append(byIface[d.Interface], fmt.Sprintf("%s:%d", d.Address, ch))
		}
	}
	values := map[string]map[string]any{}
	for iface, chans := range byIface {
		v, err := c.Values(ctx, iface, chans)
		if err != nil {
			return fmt.Errorf("%s: %w", iface, err)
		}
		for k, m := range v {
			values[k] = m
		}
	}
	types := map[string][4]int{} // battery devices, with voltage, low now, with match key
	battery := 0
	for _, d := range list {
		v := values[d.Address+":0"]
		if !collect.IsBatteryDevice(d, v) {
			continue
		}
		battery++
		var volt map[string]any
		if ch, ok := collect.VoltageChannel[d.Type]; ok {
			volt = values[fmt.Sprintf("%s:%d", d.Address, ch)]
		}
		r := collect.Read(v, volt)
		t := types[d.Type]
		t[0]++
		if r.Voltage != nil {
			t[1]++
		}
		if r.LowBattery != nil && *r.LowBattery {
			t[2]++
		}
		if collect.MatchKey("scan", d.Address) != "" {
			t[3]++
		}
		types[d.Type] = t
	}
	fmt.Printf("CCU %s: %d devices, %d battery-powered\n", host, len(list), battery)
	keys := make([]string, 0, len(types))
	for k := range types {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t := types[k]
		fmt.Printf("  %-22s %2d  voltage %2d  low %2d  match key %2d\n", k, t[0], t[1], t[2], t[3])
	}
	if _, err := c.Names(ctx, cfg.CCUUser, cfg.CCUPassword); err != nil {
		fmt.Println("Names and rooms: not readable (set ccu_user/ccu_password of a read-only CCU user):", err)
	} else {
		fmt.Println("Names and rooms: readable")
	}
	return nil
}

// serveCGI answers one request of the settings page (called by the CCU web server through www/index.cgi).
func serveCGI(cfgPath, dataDir string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	host, err := cfg.CCU()
	if err != nil {
		return err
	}
	return cgi.Serve(&webui.Handler{
		ConfigPath: cfgPath,
		DataDir:    dataDir,
		CCU:        ccu.New(host),
		NewBW:      func(server string) *bw.Client { return bw.New(server, "", config.Version) },
		Restart:    func() error { return exec.Command("/usr/local/etc/config/rc.d/batterywatch", "restart").Run() },
		Now:        time.Now,
	})
}

func status(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	server, _ := cfg.Server()
	fmt.Printf("version %s, server %s, paired %v\n", config.Version, server, cfg.Token != "")
	return nil
}
