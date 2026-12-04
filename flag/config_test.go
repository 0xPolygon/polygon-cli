package flag

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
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
}

// newTestCommand builds `polycli p2p sensor` with the root hook that applies
// the config, and returns the settings its flags write to.
func newTestCommand(v *viper.Viper) (*cobra.Command, *testSettings) {
	s := &testSettings{}
	root := &cobra.Command{
		Use: "polycli",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return ApplyConfig(cmd, v)
		},
	}
	root.PersistentFlags().String(ConfigFlag, "", "config file")
	root.PersistentFlags().StringVar(&s.verbosity, "verbosity", "info", "log level")

	p2p := &cobra.Command{Use: "p2p"}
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

func readConfig(t *testing.T, yaml string) *viper.Viper {
	t.Helper()
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(yaml)); err != nil {
		t.Fatalf("reading config: %v", err)
	}
	return v
}

func run(t *testing.T, yaml string, args ...string) (*testSettings, error) {
	t.Helper()
	root, s := newTestCommand(readConfig(t, yaml))
	root.SetArgs(append([]string{"p2p", "sensor"}, args...))
	return s, root.Execute()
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
      - enode://b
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
	if got := strings.Join(s.nodes, " "); got != "enode://a enode://b" {
		t.Errorf("bootnodes = %q, want the config list replacing the default", got)
	}
	if s.writeTxs || s.ttl != 10*time.Minute {
		t.Errorf("write-txs = %v, ttl = %v", s.writeTxs, s.ttl)
	}
	if s.verbosity != "debug" {
		t.Errorf("inherited verbosity = %q, want debug", s.verbosity)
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

func TestApplyConfigKeepsEnvironmentFallbacks(t *testing.T) {
	v := readConfig(t, "tool:\n  rpc-url: https://config\n")
	newTool := func() *cobra.Command {
		root := &cobra.Command{
			Use:               "polycli",
			PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return ApplyConfig(cmd, v) },
		}
		tool := &cobra.Command{Use: "tool", RunE: func(*cobra.Command, []string) error { return nil }}
		tool.Flags().String(RPCURL, DefaultRPCURL, "RPC URL")
		root.AddCommand(tool)
		root.SetArgs([]string{"tool"})
		return tool
	}

	tool := newTool()
	if err := tool.Root().Execute(); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetRPCURL(tool); got != "https://config" {
		t.Errorf("without %s, rpc-url = %q, want the config value", RPCURLEnvVar, got)
	}

	t.Setenv(RPCURLEnvVar, "https://env")
	tool = newTool()
	if err := tool.Root().Execute(); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetRPCURL(tool); got != "https://env" {
		t.Errorf("with %s set, rpc-url = %q, want the environment value", RPCURLEnvVar, got)
	}
}

func TestApplyConfigIgnoresOtherSections(t *testing.T) {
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

func TestApplyConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"required flag missing", "p2p:\n  sensor:\n    rpc: https://config\n", `required flag(s) "sensor-id" not set`},
		{"unknown key", "p2p:\n  sensor:\n    sensor-id: x\n    fork-block: 5\n    rcp: y\n", `config section "p2p.sensor" has unknown keys: fork-block, rcp`},
		{"config key", "p2p:\n  sensor:\n    sensor-id: x\n    config: other.yaml\n", "unknown keys: config"},
		{"map value", "p2p:\n  sensor:\n    sensor-id: x\n    rpc:\n      url: y\n", "config p2p.sensor.rpc: must be a value, not a map"},
		{"list for a single value", "p2p:\n  sensor:\n    sensor-id: x\n    port: [1, 2]\n", "takes a single value"},
		{"bad value", "p2p:\n  sensor:\n    sensor-id: x\n    port: abc\n", "config p2p.sensor.port"},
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

func TestConfigSection(t *testing.T) {
	root, _ := newTestCommand(viper.New())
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
