package fuel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonConfig(t *testing.T) {
	c, err := ParseDaemonConfig([]byte("# fueld\nlisten = \"127.0.0.1:1\" # here\ntoken = \"env:FUEL_TOKEN\"\nfood_log_var = \"Fuel e2e food log\"\ntest_mode = true\n"))
	if err != nil || c.Listen != "127.0.0.1:1" || !c.TestMode || c.FoodLogVar != "Fuel e2e food log" || c.StateDir != "~/.local/state/fueld" || c.BodyVar != "Body composition" {
		t.Fatalf("%+v %v", c, err)
	}
	if d := DefaultDaemonConfig(); d.Listen != "100.120.65.8:8796" {
		t.Fatal(d.Listen)
	}
	for _, bad := range []string{"bogus = \"x\"\n", "[fuel]\n", "token = SECRET-XYZ\n", "test_mode = SECRET-XYZ\n", "model_provider = \"anthropic\"\n", "token\n"} {
		if _, err := ParseDaemonConfig([]byte(bad)); err == nil || strings.Contains(err.Error(), "SECRET-XYZ") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	_ = os.WriteFile(p, []byte("listen = \"127.0.0.1:1\"\n"), 0o644)
	if _, err := LoadDaemonConfig(p); err == nil {
		t.Fatal("group/world-readable config accepted")
	}
	for _, m := range []os.FileMode{0o400, 0o700, 0o640} {
		_ = os.Chmod(p, m)
		if _, err := LoadDaemonConfig(p); err == nil {
			t.Fatalf("mode %o accepted", m)
		}
	}
	if _, err := LoadDaemonConfig(dir); err == nil {
		t.Fatal("a directory accepted")
	}
	_ = os.Chmod(p, 0o600)
	if _, err := LoadDaemonConfig(p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FUELD_X", "v")
	if ResolveSecret("env:FUELD_X") != "v" || ResolveSecret("lit") != "lit" {
		t.Fatal("ResolveSecret")
	}
}

func TestTurnProtocolConfigGate(t *testing.T) {
	for _, tc := range []struct {
		name, raw      string
		enabled, valid bool
	}{
		{"default", "", false, true},
		{"explicit off", "turn_protocol_enabled = false", false, true},
		{"no consumer", "turn_protocol_enabled = true", true, false},
		{"local alone", "turn_protocol_enabled = true\nstore_mode = \"local\"", true, true},
		{"account", "turn_protocol_enabled = true\naccounts_enabled = true\naccounts_root = \"/tmp/fuel-account-test\"\napple_audience = \"fuel\"\napple_team_id = \"team\"\napple_key_id = \"key\"\napple_private_key = \"secret\"", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseDaemonConfig([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if err == nil && cfg.TurnProtocolEnabled != tc.enabled {
				t.Fatal(cfg.TurnProtocolEnabled)
			}
		})
	}
}

func TestTurnProtocolOptionsGate(t *testing.T) {
	for _, mode := range []string{"valid", "consumer", "local", "transport", "provider", "model", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			opts := Options{Token: "test", DisableRemote: true, Model: &fakeModel{}, FoodVar: "Food", BodyVar: "Body", StateDir: t.TempDir(), Consumer: true, StoreMode: "local", TurnProtocolEnabled: true, ProtocolProvider: "fake", ProtocolModel: "test", ProtocolTransport: protocolTransportFunc(nil)}
			switch mode {
			case "consumer":
				opts.Consumer = false
			case "local":
				opts.StoreMode = "off"
			case "transport":
				opts.ProtocolTransport = nil
			case "provider":
				opts.ProtocolProvider = ""
			case "model":
				opts.ProtocolModel = ""
			case "disabled":
				opts.TurnProtocolEnabled, opts.Consumer, opts.ProtocolTransport = false, false, nil
			}
			if err := opts.Validate(); (err == nil) != (mode == "valid" || mode == "disabled") {
				t.Fatal(err)
			}
		})
	}
}

func TestConsumerEnabledConfig(t *testing.T) {
	for _, tc := range []struct {
		name, raw                 string
		consumer, protocol, valid bool
	}{
		{"defaults", "", false, false, true},
		{"both off", "consumer_enabled = false\nturn_protocol_enabled = false", false, false, true},
		{"consumer only", "consumer_enabled = true\nstore_mode = \"local\"", true, false, true},
		{"both on", "consumer_enabled = true\nturn_protocol_enabled = true\nstore_mode = \"local\"", true, true, true},
		{"nonlocal consumer", "consumer_enabled = true", true, false, true},
		{"invalid boolean", "consumer_enabled = \"true\"", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseDaemonConfig([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if err == nil && (cfg.ConsumerEnabled != tc.consumer || cfg.TurnProtocolEnabled != tc.protocol) {
				t.Fatalf("%+v", cfg)
			}
		})
	}
}
