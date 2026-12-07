package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/0xPolygon/polygon-cli/flag"
)

// resolveWithPolycliConfig runs `polycli heimdall` with polycli's config file
// applied, then resolves heimdall's settings.
func resolveWithPolycliConfig(t *testing.T, yaml string, args ...string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "polycli.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := flag.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	f := &Flags{ConfigPath: filepath.Join(t.TempDir(), "missing.toml")}
	var resolved *Config
	var resolveErr error
	root := &cobra.Command{
		Use:               "polycli",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return flag.ApplyConfig(cmd, cfg) },
	}
	heimdall := &cobra.Command{
		Use: "heimdall",
		RunE: func(*cobra.Command, []string) error {
			resolved, resolveErr = Resolve(f)
			return nil
		},
	}
	f.Register(heimdall)
	_ = heimdall.PersistentFlags().Set("heimdall-config", f.ConfigPath)
	root.AddCommand(heimdall)
	root.SetArgs(append([]string{"heimdall"}, args...))
	if err := root.Execute(); err != nil {
		return nil, err
	}
	return resolved, resolveErr
}

func TestPolycliConfigKeepsHeimdallEnvironmentFirst(t *testing.T) {
	yaml := "heimdall:\n  rest-url: http://from-config\n"
	cfg, err := resolveWithPolycliConfig(t, yaml)
	if err != nil || cfg.RESTURL != "http://from-config" {
		t.Fatalf("without %s: %v, %v", EnvRESTURL, cfg, err)
	}
	t.Setenv(EnvRESTURL, "http://from-env")
	cfg, err = resolveWithPolycliConfig(t, yaml)
	if err != nil || cfg.RESTURL != "http://from-env" {
		t.Errorf("with %s set, REST URL = %v (%v), want the environment value", EnvRESTURL, cfg, err)
	}
}

func TestPolycliConfigNetworkGivesWayToTheCommandLine(t *testing.T) {
	cfg, err := resolveWithPolycliConfig(t, "heimdall:\n  amoy: true\n", "--mainnet")
	if err != nil {
		t.Fatalf("config amoy with --mainnet: %v", err)
	}
	if cfg.Network != "mainnet" {
		t.Errorf("network = %q, want mainnet from the command line", cfg.Network)
	}
}
