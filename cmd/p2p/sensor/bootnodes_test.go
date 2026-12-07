package sensor

import (
	"testing"

	"github.com/spf13/pflag"
)

// TestBootnodesIsAListFlag keeps --bootnodes a list flag, so a config file can
// give the bootnodes as a YAML list.
func TestBootnodesIsAListFlag(t *testing.T) {
	if _, ok := SensorCmd.Flags().Lookup("bootnodes").Value.(pflag.SliceValue); !ok {
		t.Error("--bootnodes is not a list flag")
	}
}
