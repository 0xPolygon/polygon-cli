package flag

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

type testSettings struct {
	verbosity string
	network   string
	runs      int
	sensorID  string
	rpc       string
	port      int
	forkID    []byte
	blocks    []uint
	nodes     []string
	writeTxs  bool
	ttl       time.Duration
	keyFile   string
	key       string
	chain     string
	mainnet   bool
}

// newTestCommand builds `polycli p2p sensor`, with the root hook applying cfg,
// and returns the settings its flags write to. p2p has a persistent --network
// and a local --runs.
func newTestCommand(cfg *Config) (*cobra.Command, *testSettings) {
	s := &testSettings{}
	root := &cobra.Command{
		Use: "polycli",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if SkipsConfig(cmd) {
				return nil
			}
			return ApplyConfig(cmd, cfg)
		},
	}
	root.PersistentFlags().String(ConfigFlag, "", "config file")
	root.PersistentFlags().StringVar(&s.verbosity, "verbosity", "info", "log level")

	p2p := &cobra.Command{Use: "p2p", RunE: func(*cobra.Command, []string) error { return nil }}
	p2p.PersistentFlags().StringVar(&s.network, "network", "mainnet", "network")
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
	f.StringVar(&s.keyFile, "key-file", "", "key file")
	f.StringVar(&s.key, "key", "", "key")
	sensor.MarkFlagsMutuallyExclusive("key-file", "key")
	f.Duration("old-ttl", 0, "old ttl")
	_ = f.MarkDeprecated("old-ttl", "use --ttl")
	f.StringSlice("old-nodes", []string{"old"}, "old nodes")
	_ = f.MarkDeprecated("old-nodes", "use --bootnodes")
	f.StringVar(&s.chain, "chain", "", "chain")
	f.BoolVar(&s.mainnet, "mainnet", false, "mainnet shortcut")
	MarkConfigExclusive(f, "chain", "mainnet")
	MarkConfigEnv(f, "TEST_SENSOR_CHAIN", "chain")
	_ = sensor.MarkFlagRequired("sensor-id")

	fund := &cobra.Command{Use: "fund", RunE: func(*cobra.Command, []string) error { return nil }}
	fund.Flags().Int("number", 0, "number")
	fund.Flags().String("seed", "", "seed")
	fund.MarkFlagsOneRequired("number", "seed")
	fund.Flags().StringSlice("addresses", nil, "addresses")
	fund.MarkFlagsMutuallyExclusive("addresses", "number")
	fund.Flags().Int("from", 0, "from")
	fund.Flags().Int("to", 0, "to")
	fund.MarkFlagsRequiredTogether("from", "to")

	p2p.AddCommand(sensor)
	root.AddCommand(p2p, fund, &cobra.Command{Use: "loadtest"})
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

func mustRun(t *testing.T, yaml string, args ...string) *testSettings {
	t.Helper()
	s, err := run(t, yaml, args...)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return s
}

func TestApplyConfigSetsFlagsFromTheCommandSection(t *testing.T) {
	s := mustRun(t, `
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
	s := mustRun(t, "p2p:\n  sensor:\n    sensor-id: 007\n    rpc: 2024-01-01\n    fork-id: 01000000\n")
	if s.sensorID != "007" || s.rpc != "2024-01-01" {
		t.Errorf("sensor-id = %q, rpc = %q, want the text as written", s.sensorID, s.rpc)
	}
	if string(s.forkID) != "\x01\x00\x00\x00" {
		t.Errorf("fork-id = %x, want 01000000", s.forkID)
	}
}

func TestApplyConfigCommandLineWins(t *testing.T) {
	s := mustRun(t, `
p2p:
  sensor:
    sensor-id: from-config
    rpc: https://config
    fork-blocks: [1, 2]
`, "--rpc", "https://flag", "--fork-blocks", "7")
	if s.rpc != "https://flag" || len(s.blocks) != 1 || s.blocks[0] != 7 {
		t.Errorf("command line should win: rpc %q, fork-blocks %v", s.rpc, s.blocks)
	}
	if s.sensorID != "from-config" {
		t.Errorf("sensor-id = %q, want the config value", s.sensorID)
	}
}

func TestApplyConfigValuesAreDefaultsNotCommandLine(t *testing.T) {
	root, _ := newTestCommand(loadConfig(t, "p2p:\n  sensor:\n    sensor-id: x\n    rpc: https://config\n    fork-blocks: [1, 2]\n"))
	sensor, _, err := root.Find([]string{"p2p", "sensor"})
	if err != nil {
		t.Fatal(err)
	}
	var changed []string
	sensor.RunE = func(cmd *cobra.Command, _ []string) error {
		for _, name := range []string{"sensor-id", "rpc", "fork-blocks"} {
			if cmd.Flags().Changed(name) {
				changed = append(changed, name)
			}
		}
		return nil
	}
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(changed, ","); got != "sensor-id" {
		t.Errorf("changed flags %q, want only the required sensor-id", got)
	}
}

func TestApplyConfigMutuallyExclusiveFlags(t *testing.T) {
	s := mustRun(t, "p2p:\n  sensor:\n    sensor-id: x\n    key-file: /keys/a\n    chain: amoy\n", "--key", "0xabc", "--mainnet")
	if s.key != "0xabc" || s.keyFile != "" {
		t.Errorf("key = %q, key-file = %q: the command line flag should replace its group's config value", s.key, s.keyFile)
	}
	if !s.mainnet || s.chain != "" {
		t.Errorf("mainnet = %v, chain = %q: a MarkConfigExclusive group should work the same", s.mainnet, s.chain)
	}
	s = mustRun(t, "p2p:\n  sensor:\n    sensor-id: x\n    key-file: /keys/a\n")
	if s.keyFile != "/keys/a" {
		t.Errorf("key-file = %q without --key, want the config value", s.keyFile)
	}
}

func TestApplyConfigExclusiveFlagsBothInTheFile(t *testing.T) {
	for _, yaml := range []string{
		"p2p:\n  sensor:\n    sensor-id: x\n    key-file: /keys/a\n    key: 0xabc\n",
		"p2p:\n  sensor:\n    sensor-id: x\n    chain: amoy\n    mainnet: true\n",
	} {
		if _, err := run(t, yaml); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("%q: err = %v, want a mutually exclusive error", yaml, err)
		}
	}
	if _, err := run(t, "p2p:\n  sensor:\n    sensor-id: x\n    key-file: /keys/a\n    key: 0xabc\n", "--key", "0xdef"); err != nil {
		t.Errorf("with --key given, both config values are skipped, got %v", err)
	}
}

func TestApplyConfigFalseBoolDoesNotTripExclusiveGroups(t *testing.T) {
	s, err := run(t, "p2p:\n  sensor:\n    sensor-id: x\n    chain: amoy\n    mainnet: false\n")
	if err != nil || s.chain != "amoy" || s.mainnet {
		t.Errorf("chain = %q, mainnet = %v, err = %v: mainnet: false should not conflict with chain", s.chain, s.mainnet, err)
	}
}

func TestApplyConfigFillsRequiredTogetherGroups(t *testing.T) {
	if _, err := runCommand(t, "fund:\n  number: 1\n  from: 1\n", "fund"); err == nil || !strings.Contains(err.Error(), "must all be set") {
		t.Errorf("from without to: err = %v, want cobra's required-together error", err)
	}
	if _, err := runCommand(t, "fund:\n  number: 1\n  from: 1\n", "fund", "--to", "2"); err != nil {
		t.Errorf("from in the file with --to: %v", err)
	}
}

func TestApplyConfigWarnsAboutDeprecatedFlags(t *testing.T) {
	root, _ := newTestCommand(loadConfig(t, "p2p:\n  sensor:\n    sensor-id: x\n    old-ttl: 1h\n"))
	stderr := new(bytes.Buffer)
	root.SetErr(stderr)
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "Flag --old-ttl has been deprecated, use --ttl") {
		t.Errorf("stderr = %q, want the deprecation warning", stderr.String())
	}
}

func TestApplyConfigClearsListsGivenAsEmptyWithAWarning(t *testing.T) {
	root, s := newTestCommand(loadConfig(t, "p2p:\n  sensor:\n    sensor-id: x\n    bootnodes: []\n"))
	stderr := new(bytes.Buffer)
	root.SetErr(stderr)
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if len(s.nodes) != 0 {
		t.Errorf("bootnodes = %q, want the default cleared", s.nodes)
	}
	if want := "config p2p.sensor.bootnodes: empty list, so --bootnodes has no values instead of its default [default]"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}

	root, _ = newTestCommand(loadConfig(t, "fund:\n  addresses: []\n  number: 3\n"))
	stderr.Reset()
	root.SetErr(stderr)
	root.SetArgs([]string{"fund"})
	if err := root.Execute(); err != nil {
		t.Errorf("an empty list next to its mutually exclusive partner: %v", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want no warning when the default is already empty", stderr.String())
	}

	root, _ = newTestCommand(loadConfig(t, "p2p:\n  sensor:\n    sensor-id: x\n    old-nodes: []\n"))
	stderr.Reset()
	root.SetErr(stderr)
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "deprecated") || !strings.Contains(stderr.String(), "--old-nodes has no values") {
		t.Errorf("stderr = %q, want the cleared-default warning and no deprecation notice for an empty list", stderr.String())
	}

	required := &cobra.Command{Use: "tool", RunE: func(*cobra.Command, []string) error { return nil }}
	required.Flags().StringSlice("names", []string{"a"}, "names")
	_ = required.MarkFlagRequired("names")
	cfg := loadConfig(t, "tool:\n  names: []\n")
	root = &cobra.Command{Use: "polycli", PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return ApplyConfig(cmd, cfg) }}
	root.AddCommand(required)
	root.SetOut(new(bytes.Buffer))
	stderr.Reset()
	root.SetErr(stderr)
	root.SetArgs([]string{"tool"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--names is required: give at least one item") {
		t.Errorf("empty list for a required flag: err = %v, want the required-list error", err)
	}
	if strings.Contains(stderr.String(), "has no values") {
		t.Errorf("stderr = %q, want no cleared-default warning for a required flag that isn't cleared", stderr.String())
	}
	merged := "x-d: &d\n  bootnodes: [enode://a]\np2p:\n  sensor:\n    <<: *d\n    sensor-id: x\n    bootnodes: []\n"
	if s := mustRun(t, merged); len(s.nodes) != 0 {
		t.Errorf("bootnodes = %q, want an explicit empty list to override the merged one", s.nodes)
	}
	if _, err := run(t, "p2p:\n  sensor:\n    sensor-id: x\n    port: []\n"); err == nil || !strings.Contains(err.Error(), "takes a single value") {
		t.Errorf("empty list for a single-value flag: err = %v, want an error", err)
	}
}

func TestApplyConfigFillsOneRequiredGroups(t *testing.T) {
	if _, err := runCommand(t, "", "fund"); err == nil {
		t.Fatal("fund ran without any flag of its one-required group")
	}
	if _, err := runCommand(t, "fund:\n  number: 2\n", "fund"); err != nil {
		t.Errorf("fund with number from the config file: %v", err)
	}
}

func TestIsSet(t *testing.T) {
	root, _ := newTestCommand(loadConfig(t, "verbosity: debug\np2p:\n  sensor:\n    sensor-id: x\n    rpc: https://config\n    bootnodes: []\n"))
	sensor, _, err := root.Find([]string{"p2p", "sensor"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	sensor.RunE = func(cmd *cobra.Command, _ []string) error {
		for _, name := range []string{"verbosity", "sensor-id", "rpc", "port", "ttl", "bootnodes", "missing"} {
			got[name] = IsSet(cmd, name)
		}
		return nil
	}
	root.SetArgs([]string{"p2p", "sensor", "--port", "1"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"verbosity": true, "sensor-id": true, "rpc": true, "port": true, "ttl": false, "bootnodes": false, "missing": false}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("IsSet(%s) = %v, want %v", name, got[name], w)
		}
	}
}

func TestApplyConfigMarkConfigEnv(t *testing.T) {
	yaml := "p2p:\n  sensor:\n    sensor-id: x\n    chain: from-config\n"
	if s := mustRun(t, yaml); s.chain != "from-config" {
		t.Errorf("chain = %q, want the config value", s.chain)
	}
	t.Setenv("TEST_SENSOR_CHAIN", "from-env")
	if s := mustRun(t, yaml); s.chain != "" {
		t.Errorf("chain = %q with its environment variable set, want the flag left for the environment", s.chain)
	}
}

func TestApplyConfigParentSections(t *testing.T) {
	yaml := `
verbosity: warn
p2p:
  runs: 3
  network: amoy
  sensor:
    sensor-id: x
`
	s := mustRun(t, yaml)
	if s.network != "amoy" || s.verbosity != "warn" {
		t.Errorf("network = %q, verbosity = %q: parent and top-level sections should apply to subcommands", s.network, s.verbosity)
	}
	if s.runs != 1 {
		t.Errorf("runs = %d: p2p's local flag should not apply to p2p sensor", s.runs)
	}

	root, s := newTestCommand(loadConfig(t, yaml))
	root.SetArgs([]string{"p2p"})
	if err := root.Execute(); err != nil {
		t.Fatalf("parent command: %v", err)
	}
	if s.runs != 3 {
		t.Errorf("runs = %d running p2p, want 3", s.runs)
	}

	s = mustRun(t, "p2p:\n  network: amoy\n  sensor:\n    sensor-id: x\n    network: devnet\n")
	if s.network != "devnet" {
		t.Errorf("network = %q, want the deeper section to win", s.network)
	}
}

func TestApplyConfigIgnoresOtherSectionsAndEnvironment(t *testing.T) {
	t.Setenv("P2P", "1.2.3")
	t.Setenv("SENSOR", "x")
	s := mustRun(t, "loadtest:\n  rpc: https://loadtest\n", "--sensor-id", "x")
	if s.rpc != "https://default" {
		t.Errorf("rpc = %q, want the default", s.rpc)
	}
}

func TestApplyConfigYAMLFeatures(t *testing.T) {
	s := mustRun(t, `
x-defaults: &defaults
  rpc: https://shared
  port: 1
x-id: &id from-alias
p2p:
  sensor:
    <<: *defaults
    port: 2
    sensor-id: *id
`[1:])
	if s.rpc != "https://shared" || s.port != 2 || s.sensorID != "from-alias" {
		t.Errorf("rpc = %q, port = %d, sensor-id = %q: merge keys, explicit keys over merged ones, and aliases", s.rpc, s.port, s.sensorID)
	}
	if s, err := run(t, "p2p:\n  sensor:\n    # sensor-id: a\n", "--sensor-id", "x"); err != nil || s.rpc != "https://default" {
		t.Errorf("a section with every key commented out should be empty, got %v", err)
	}
}

func TestApplyConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"required flag missing", "p2p:\n  sensor:\n    rpc: https://config\n", `required flag(s) "sensor-id" not set`},
		{"unknown key", "p2p:\n  sensor:\n    sensor-id: x\n    fork-block: 5\n    rcp: y\n", "unknown keys: p2p.sensor.fork-block, p2p.sensor.rcp"},
		{"misspelt section", "p2p:\n  senor:\n    sensor-id: x\n", "unknown keys: p2p.senor"},
		{"unknown top-level key", "p2pp:\n  sensor: {}\n", "unknown keys: p2pp"},
		{"config key", "p2p:\n  sensor:\n    sensor-id: x\n    config: other.yaml\n", "unknown keys: p2p.sensor.config"},
		{"duplicate key", "p2p:\n  sensor:\n    sensor-id: a\n    sensor-id: b\n", `"sensor-id" twice in section "p2p.sensor"`},
		{"duplicate section", "p2p:\n  sensor:\n    sensor-id: a\np2p:\n  sensor:\n    port: 1\n", `"p2p" twice in the top level`},
		{"map value", "p2p:\n  sensor:\n    sensor-id: x\n    rpc:\n      url: y\n", "config p2p.sensor.rpc: must be a value or a list, not a map"},
		{"list for a single value", "p2p:\n  sensor:\n    sensor-id: x\n    port: [1, 2]\n", "takes a single value"},
		{"bad value", "p2p:\n  sensor:\n    sensor-id: x\n    port: abc\n", "config p2p.sensor.port"},
		{"null value", "p2p:\n  sensor:\n    sensor-id: x\n    rpc:\n", "config p2p.sensor.rpc: has no value"},
		{"null list item", "p2p:\n  sensor:\n    sensor-id: x\n    bootnodes: [enode://a, ~]\n", "list items must be values"},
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
		root.AddCommand(cmd, &cobra.Command{Use: map[string]string{"tool": "other", "other": "tool"}[name]})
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

func TestSkipsConfig(t *testing.T) {
	root, _ := newTestCommand(nil)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	root.AddCommand(&cobra.Command{Use: cobra.ShellCompRequestCmd})
	for _, args := range [][]string{{"help"}, {"completion", "bash"}, {cobra.ShellCompRequestCmd}} {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		if !SkipsConfig(cmd) {
			t.Errorf("%v should skip the config file", args)
		}
	}
	sensor, _, _ := root.Find([]string{"p2p", "sensor"})
	if SkipsConfig(sensor) {
		t.Error("p2p sensor should read the config file")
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
	for _, yaml := range []string{"", "# only a comment\n"} {
		if cfg, err := LoadConfig(writeConfig(t, yaml)); err != nil || cfg == nil {
			t.Errorf("file %q should load, got %v, %v", yaml, cfg, err)
		}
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
		t.Errorf("root section = %q, want the top level", got)
	}
}

func TestApplyConfigWarnsAboutUnknownKeys(t *testing.T) {
	yaml := `
config:
  unknown-keys: warn
future-flag: 1
p2p:
  new-command:
    a: 1
  sensor:
    sensor-id: x
    port: 1
    newer-flag: true
`
	root, s := newTestCommand(loadConfig(t, yaml))
	stderr := new(bytes.Buffer)
	root.SetErr(stderr)
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unknown keys with unknown-keys: warn: %v", err)
	}
	if s.sensorID != "x" || s.port != 1 {
		t.Errorf("sensor-id = %q, port = %d: known keys should still apply", s.sensorID, s.port)
	}
	want := "ignoring unknown keys: future-flag, p2p.new-command, p2p.sensor.newer-flag"
	if !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}
}

func TestApplyConfigUnknownKeysSetting(t *testing.T) {
	if _, err := run(t, "config:\n  unknown-keys: error\np2p:\n  sensor:\n    sensor-id: x\n    newer-flag: true\n"); err == nil || !strings.Contains(err.Error(), "unknown keys: p2p.sensor.newer-flag") {
		t.Errorf("unknown-keys: error: err = %v, want the unknown key error", err)
	}
	if _, err := run(t, "p2p:\n  config:\n    unknown-keys: warn\n  sensor:\n    sensor-id: x\n"); err == nil || !strings.Contains(err.Error(), "p2p.config") {
		t.Errorf("config section below the top level: err = %v, want an unknown key error", err)
	}
	for _, yaml := range []string{
		"config:\n  unknown-keys: warn\np2p:\n  sensor:\n    sensor-id: x\n    port: abc\n",
		"config:\n  unknown-keys: warn\np2p:\n  sensor:\n    sensor-id: x\n    key: 0xabc\n    key-file: /x\n",
		"config:\n  unknown-keys: warn\np2p:\n  sensor:\n    sensor-id: x\n    port: 1\n    port: 2\n",
	} {
		if _, err := run(t, yaml); err == nil {
			t.Errorf("%q: unknown-keys: warn should not hide errors in known keys", yaml)
		}
	}
}

func TestLoadConfigSettings(t *testing.T) {
	for yaml, want := range map[string]string{
		"config:\n  unknown-keys: ignore\n": "config.unknown-keys must be error or warn",
		"config:\n  unknown-keys: [warn]\n": "config.unknown-keys must be error or warn",
		"config:\n  strict: true\n":         "unknown setting config.strict",
		"config: warn\n":                    `config section "config" must be a map`,
	} {
		if _, err := LoadConfig(writeConfig(t, yaml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want one containing %q", yaml, err, want)
		}
	}
	if _, err := LoadConfig(writeConfig(t, "config:\n  # nothing set\n")); err != nil {
		t.Errorf("empty config section: %v", err)
	}
}

func TestApplyConfigWarnCoversConfigSettings(t *testing.T) {
	root, _ := newTestCommand(loadConfig(t, "config:\n  future-setting: true\n  unknown-keys: warn\np2p:\n  sensor:\n    sensor-id: x\n"))
	stderr := new(bytes.Buffer)
	root.SetErr(stderr)
	root.SetArgs([]string{"p2p", "sensor"})
	if err := root.Execute(); err != nil {
		t.Fatalf("an unknown config setting with unknown-keys: warn: %v", err)
	}
	if !strings.Contains(stderr.String(), "ignoring unknown keys: config.future-setting") {
		t.Errorf("stderr = %q, want the unknown setting listed", stderr.String())
	}
}

func TestLoadConfigReadsMergedSettings(t *testing.T) {
	yaml := "x-base: &base\n  config:\n    unknown-keys: warn\n<<: *base\np2p:\n  sensor:\n    sensor-id: x\n    newer-flag: true\n"
	if _, err := run(t, yaml); err != nil {
		t.Errorf("unknown-keys: warn from a merged config section: %v", err)
	}
}

func TestLoadConfigIgnoresExtensionSettings(t *testing.T) {
	if _, err := LoadConfig(writeConfig(t, "config:\n  x-note: shared by every deployment\n")); err != nil {
		t.Errorf("x- key in the config section: %v", err)
	}
}
