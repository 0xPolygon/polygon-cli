package p2p

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/forkid"
)

func TestPassedNextFork(t *testing.T) {
	const fork = 54483500
	old, upgraded := [4]byte{0x8b, 0x7e, 0x41, 0x75}, [4]byte{0xdb, 0xfe, 0x07, 0x1c}
	local := forkid.ID{Hash: old, Next: fork}
	block := func(n uint64) *uint64 { return &n }

	tests := []struct {
		name   string
		local  forkid.ID
		remote forkid.ID
		head   *uint64
		reject bool
	}{
		{"same fork ID, stuck before the fork", local, forkid.ID{Hash: old}, block(fork - 1), false},
		{"same fork ID, past the fork", local, forkid.ID{Hash: old}, block(fork + 1), true},
		{"same fork ID, at the fork", local, forkid.ID{Hash: old}, block(fork), true},
		{"upgraded peer past the fork", local, forkid.ID{Hash: upgraded}, block(fork + 1), false},
		{"eth/68 peer, head unknown", local, forkid.ID{Hash: old}, nil, false},
		{"no next fork set", forkid.ID{Hash: old}, forkid.ID{Hash: old}, block(fork + 1), false},
		{"next fork is a timestamp", forkid.ID{Hash: old, Next: 1_800_000_000}, forkid.ID{Hash: old}, block(fork + 1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := passedNextFork(tt.local, tt.remote, tt.head); (err != nil) != tt.reject {
				t.Errorf("err = %v, want reject = %v", err, tt.reject)
			}
		})
	}
}

func TestNextForkDiffers(t *testing.T) {
	hash, other := [4]byte{0x22, 0xd5, 0x23, 0xb2}, [4]byte{0xa1, 0x9b, 0x27, 0xae}
	tests := []struct {
		name   string
		local  forkid.ID
		remote forkid.ID
		want   bool
	}{
		{"same next fork", forkid.ID{Hash: hash, Next: 98803800}, forkid.ID{Hash: hash, Next: 98803800}, false},
		{"wrong --fork-next", forkid.ID{Hash: hash, Next: 9880380}, forkid.ID{Hash: hash, Next: 98803800}, true},
		{"--fork-next unset", forkid.ID{Hash: hash}, forkid.ID{Hash: hash, Next: 98803800}, true},
		{"peer knows no next fork", forkid.ID{Hash: hash, Next: 98803800}, forkid.ID{Hash: hash}, false},
		{"peer on another fork ID", forkid.ID{Hash: hash, Next: 98803800}, forkid.ID{Hash: other}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextForkDiffers(tt.local, tt.remote); got != tt.want {
				t.Errorf("nextForkDiffers = %v, want %v", got, tt.want)
			}
		})
	}
}
