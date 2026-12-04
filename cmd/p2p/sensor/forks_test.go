package sensor

import (
	"strings"
	"testing"
)

const amoyGenesisHash = "0x7202b2b53c5a0836e773e319d18922cc756dd67432f9a1f65352b61f4406c697"

var amoyForkBlocks = []uint{73100, 5423600, 22765056, 54483500}

func TestNewForkSchedule(t *testing.T) {
	tests := []struct {
		name      string
		params    sensorParams
		forkIDSet bool
		wantErr   string
		wantIDs   string
	}{
		{
			name:    "fork ID alone",
			params:  sensorParams{ForkID: []byte{0x8b, 0x7e, 0x41, 0x75}},
			wantIDs: "8b7e4175",
		},
		{
			name:    "short fork ID",
			params:  sensorParams{ForkID: []byte{0xab, 0xcd}},
			wantErr: "fork ID must be 4 bytes, got 2",
		},
		{
			name: "schedule with the default fork ID unset",
			params: sensorParams{
				ForkID:      []byte{0x22, 0xd5, 0x23, 0xb2},
				GenesisHash: amoyGenesisHash,
				ForkBlocks:  amoyForkBlocks,
			},
			wantIDs: "be06a477,",
		},
		{
			name: "schedule with a fork ID from it",
			params: sensorParams{
				ForkID:      []byte{0x8b, 0x7e, 0x41, 0x75},
				GenesisHash: amoyGenesisHash,
				ForkBlocks:  amoyForkBlocks,
			},
			forkIDSet: true,
			wantIDs:   "8b7e4175,dbfe071c",
		},
		{
			name: "schedule with a wrong fork block",
			params: sensorParams{
				ForkID:      []byte{0x8b, 0x7e, 0x41, 0x75},
				GenesisHash: amoyGenesisHash,
				ForkBlocks:  []uint{73100, 5423600, 22765057, 54483500},
			},
			forkIDSet: true,
			wantErr:   "fork ID 8b7e4175 is not in the fork schedule",
		},
		{
			name: "schedule with a bad genesis hash",
			params: sensorParams{
				ForkID:      []byte{0x8b, 0x7e, 0x41, 0x75},
				GenesisHash: "0x7202",
				ForkBlocks:  amoyForkBlocks,
			},
			wantErr: "genesis hash must be 32 hex encoded bytes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			forks, err := newForkSchedule(tt.params, tt.forkIDSet)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(forks.String(), tt.wantIDs) {
				t.Errorf("fork IDs %s, want them to contain %s", forks, tt.wantIDs)
			}
		})
	}
}
