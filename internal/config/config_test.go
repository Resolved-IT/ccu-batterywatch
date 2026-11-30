package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServerURL(t *testing.T) {
	ok := map[string]string{
		"":                                     ProductionURL,
		"https://batterywatch.resolved-it.de/": ProductionURL,
		"http://192.168.178.50:8088":           "http://192.168.178.50:8088",
		"http://bw.home.arpa":                  "http://bw.home.arpa",
		"http://localhost:5173":                "http://localhost:5173",
	}
	for in, want := range ok {
		if got, err := NormalizeServerURL(in); err != nil || got != want {
			t.Errorf("%q → %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"https://evil.example", "ftp://192.168.1.2", "http://user:pw@192.168.1.2", "http://192.168.1.2/x", "http://8.8.8.8"} {
		if _, err := NormalizeServerURL(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestCCUHostOnlyLocal(t *testing.T) {
	c := &Config{}
	if h, _ := c.CCU(); h != "127.0.0.1" {
		t.Fatal(h)
	}
	c.CCUHost = "ccu3-webui.example.com"
	if _, err := c.CCU(); err == nil {
		t.Fatal("public host accepted")
	}
}

func TestSaveLoadKeepsSaltAndIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "config.json")
	c, err := Load(path)
	if err != nil || len(c.Salt) != 32 {
		t.Fatalf("%v %q", err, c.Salt)
	}
	c.Token = "bwc_x"
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	again, _ := Load(path)
	if again.Salt != c.Salt || again.Token != "bwc_x" {
		t.Fatalf("%+v", again)
	}
}
