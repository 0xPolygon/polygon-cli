package flag

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type testSettings struct {
	verbosity string
	sensorID  string
	rpc       string
	port      int
	forkID    []byte
	blocks    []uint
	nodes     []string
	writeTxs  bool
	ttl       time.Duration
	runs      int
}

// newTestCommand builds `polycli p2p sensor`, with the root hook applying cfg,
// and returns the settings its flags write to.
func newTestCommand(cfg *Config) (*cobra.Command, *testSettings) {
	s := &testSettings{}
	root := &cobra.Command{
		Use: "polycli",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return ApplyConfig(cmd, cfg)
		},
	}
	root.PersistentFlags().String(ConfigFlag, "", "config file")
	root.PersistentFlags().StringVar(&s.verbosity, "verbosity", "info", "log level")

	p2p := &cobra.Command{Use: "p2p", RunE: func(*cobra.Command, []string) error { return nil }}
	p2p.Flags().IntVar(&s.runs, "runs", 1, "runs")
	sensor := &cobra.Command{Use: "sensor", RunE: func(*cobra.Command, []string) error { return nil }}
	f := sensor.Flags()
	f.StringVar(&s.sensorID, "sensor-id", "", "sensor ID")
	f.StringVar(&s.rpc, "rpc", "https://default", "RPC")
	f.IntVar(&s.port, "port", 30303, "port")
	f.BytesHexVar(&s.forkID, "fork-id", []byte{0x22, 0xd5, 0x23, 0xb2}, "fork ID")
	f.UintSliceVar(&s.blocks, "fork-blocks", nil, "fork blocks")
	f.StringSliceVar(&s.nodes, "bootnodes", []string{"default"}, "bootnodes")
	f.BoolVar(&s.writeTxs, "write-txs", true, "write txs")
	f.DurationVar(&s.ttl, "ttl", time.Hour, "ttl")
	_ = sensor.MarkFlagRequired("sensor-id")

	p2p.AddCommand(sensor)
	root.AddCommand(p2p)
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	return root, s
}

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadConfig(t *testing.T, yaml string) *Config {
	t.Helper()
	cfg, err := LoadConfig(writeConfig(t, yaml))
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}
	return cfg
}

func runCommand(t *testing.T, yaml string, args ...string) (*testSettings, error) {
	t.Helper()
	root, s := newTestCommand(loadConfig(t, yaml))
	root.SetArgs(args)
	return s, root.Execute()
}

func run(t *testing.T, yaml string, args ...string) (*testSettings, error) {
	t.Helper()
	return runCommand(t, yaml, append([]string{"p2p", "sensor"}, args...)...)
}

func TestApplyConfigSetsFlagsFromTheCommandSection(t *testing.T) {
	s, err := run(t, `
p2p:
  sensor:
    sensor-id: from-config
    rpc: https://config
    port: 30399
    fork-id: dbfe071c
    fork-blocks: [73100, 5423600, 22765056, 54483500]
    bootnodes:
      - enode://a
      - enode://b,with-comma
    write-txs: false
    ttl: 10m
    verbosity: debug
`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.sensorID != "from-config" || s.rpc != "https://config" || s.port != 30399 {
		t.Errorf("scalars: got %q %q %d", s.sensorID, s.rpc, s.port)
	}
	if string(s.forkID) != "\xdb\xfe\x07\x1c" {
		t.Errorf("fork-id = %x, want dbfe071c", s.forkID)
	}
	if got := s.blocks; len(got) != 4 || got[0] != 73100 || got[3] != 54483500 {
		t.Errorf("fork-blocks = %v", got)
	}
	if got := strings.Join(s.nodes, " "); got != "enode://a enode://b,with-comma" {
		t.Errorf("bootnodes = %q, want the config list, items intact, replacing the default", got)
	}
	if s.writeTxs || s.ttl != 10*time.Minute {
		t.Errorf("write-txs = %v, ttl = %v", s.writeTxs, s.ttl)
	}
	if s.verbosity != "debug" {
		t.Errorf("inherited verbosity = %q, want debug", s.verbosity)
	}
}

func TestApplyConfigKeepsTheTextAsWritten(t *testing.T) {
	s, err := run(t, `
p2p:
  sensor:
    sensor-id: 007
    rpc: 2024-01-01
    fork-id: 01000000
`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.sensorID != "007" || s.rpc != "2024-01-01" {
		t.Errorf("sensor-id = %q, rpc = %q, want the text as written", s.sensorID, s.rpc)
	}
	if string(s.forkID) != "\x01\x00\x00\x00" {
		t.Errorf("fork-id = %x, want 01000000", s.forkID)
	}
}

func TestApplyConfigCommandLineWins(t *testing.T) {
	s, err := run(t, `
p2p:
  sensor:
    sensor-id: from-config
    rpc: https://config
    fork-blocks: [1, 2]
`, "--rpc", "https://flag", "--fork-blocks", "7")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.rpc != "https://flag" || len(s.blocks) != 1 || s.blocks[0] != 7 {
		t.Errorf("command line should win: rpc %q, fork-blocks %v", s.rpc, s.blocks)
	}
	if s.sensorID != "from-config" {
		t.Errorf("sensor-id = %q, want the config value", s.sensorID)
	}
}

func TestApplyConfigListFlagsAreVisited(t *testing.T) {
	root, _ := newTestCommand(loadConfig(t, "p2p:\n  sensor:\n    sensor-id: x\n    fork-blocks: [1, 2]\n"))
	var visited []string
	sensor, _, err := root.Find([]string{"p2p", "sensor"})
	if err != nil {
		t.Fatal(err)
	}
	sensor.RunE = func(cmd *cobra.Command, _ []string) error {
		cmd.Flags().Visit(func(f *pflag.Flag) { visited = append(visited, f.Name) })
		return nil
	}
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(visited, ","); !strings.Contains(got, "fork-blocks") || !strings.Contains(got, "sensor-id") {
		t.Errorf("visited flags %q, want fork-blocks and sensor-id", got)
	}
}

func TestApplyConfigParentAndSubcommandShareAFile(t *testing.T) {
	yaml := `
p2p:
  runs: 3
  sensor:
    sensor-id: x
`
	root, s := newTestCommand(loadConfig(t, yaml))
	root.SetArgs([]string{"p2p"})
	if err := root.Execute(); err != nil {
		t.Fatalf("parent command: %v", err)
	}
	if s.runs != 3 {
		t.Errorf("runs = %d, want 3", s.runs)
	}
	if _, err := run(t, yaml); err != nil {
		t.Fatalf("subcommand: %v", err)
	}
}

func TestApplyConfigIgnoresOtherSectionsAndEnvironment(t *testing.T) {
	t.Setenv("P2P", "1.2.3")
	t.Setenv("SENSOR", "x")
	s, err := run(t, `
rpc: https://top-level
loadtest:
  rpc: https://loadtest
`, "--sensor-id", "x")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.rpc != "https://default" {
		t.Errorf("rpc = %q, want the default", s.rpc)
	}
}

func TestApplyConfigEnvironmentFallbacks(t *testing.T) {
	cfg := loadConfig(t, "tool:\n  rpc-url: https://config\nother:\n  rpc-url: https://config\n")
	execute := func(name string, args ...string) *cobra.Command {
		t.Helper()
		root := &cobra.Command{
			Use:               "polycli",
			PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return ApplyConfig(cmd, cfg) },
		}
		cmd := &cobra.Command{Use: name, RunE: func(*cobra.Command, []string) error { return nil }}
		cmd.Flags().String(RPCURL, DefaultRPCURL, "RPC URL")
		root.AddCommand(cmd)
		root.SetArgs(append([]string{name}, args...))
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}

	if got, _ := GetRPCURL(execute("tool")); got != "https://config" {
		t.Errorf("without %s, rpc-url = %q, want the config value", RPCURLEnvVar, got)
	}

	t.Setenv(RPCURLEnvVar, "https://env")
	if got, _ := GetRPCURL(execute("tool")); got != "https://env" {
		t.Errorf("with %s set, rpc-url = %q, want the environment value", RPCURLEnvVar, got)
	}
	if got, _ := GetRPCURL(execute("tool", "--rpc-url", "https://flag")); got != "https://flag" {
		t.Errorf("with --rpc-url given, rpc-url = %q, want the command line value", got)
	}
	other := execute("other")
	if got := other.Flag(RPCURL).Value.String(); got != "https://config" {
		t.Errorf("a command that reads the flag directly got %q, want the config value", got)
	}
}

func TestApplyConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"required flag missing", "p2p:\n  sensor:\n    rpc: https://config\n", `required flag(s) "sensor-id" not set`},
		{"unknown key", "p2p:\n  sensor:\n    sensor-id: x\n    fork-block: 5\n    rcp: y\n", `config section "p2p.sensor" has unknown keys: fork-block, rcp`},
		{"config key", "p2p:\n  sensor:\n    sensor-id: x\n    config: other.yaml\n", "unknown keys: config"},
		{"map value", "p2p:\n  sensor:\n    sensor-id: x\n    rpc:\n      url: y\n", "config p2p.sensor.rpc: must be a value or a list, not a map"},
		{"list for a single value", "p2p:\n  sensor:\n    sensor-id: x\n    port: [1, 2]\n", "takes a single value"},
		{"bad value", "p2p:\n  sensor:\n    sensor-id: x\n    port: abc\n", "config p2p.sensor.port"},
		{"null value", "p2p:\n  sensor:\n    sensor-id: x\n    rpc:\n", "config p2p.sensor.rpc: has no value"},
		{"null list item", "p2p:\n  sensor:\n    sensor-id: x\n    bootnodes: [enode://a, ~]\n", "list items must be values"},
		{"empty list", "p2p:\n  sensor:\n    sensor-id: x\n    bootnodes: []\n", "is an empty list"},
		{"section is not a map", "p2p:\n  sensor: 5\n", `config section "p2p.sensor" must be a map`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, tt.yaml)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing --config file should be an error")
	}
	if _, err := LoadConfig(writeConfig(t, "p2p:\n  sensor: [\n")); err == nil {
		t.Error("invalid YAML should be an error")
	}
	if _, err := LoadConfig(writeConfig(t, "- a\n- b\n")); err == nil {
		t.Error("a file that is not a map should be an error")
	}
	if cfg, err := LoadConfig(writeConfig(t, "")); err != nil || cfg == nil {
		t.Errorf("an empty file should load, got %v, %v", cfg, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if cfg, err := LoadConfig(""); err != nil || cfg != nil {
		t.Errorf("a missing default file should give no config, got %v, %v", cfg, err)
	}
	if err := os.WriteFile(filepath.Join(home, DefaultConfigFile), []byte("p2p: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadConfig(""); err != nil || cfg == nil {
		t.Errorf("the default file should load, got %v, %v", cfg, err)
	}
}

func TestConfigSection(t *testing.T) {
	root, _ := newTestCommand(nil)
	sensor, _, err := root.Find([]string{"p2p", "sensor"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ConfigSection(sensor); got != "p2p.sensor" {
		t.Errorf("ConfigSection = %q, want p2p.sensor", got)
	}
	if got := ConfigSection(root); got != "" {
		t.Errorf("root section = %q, want none", got)
	}
}
