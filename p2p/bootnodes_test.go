package p2p

import (
	"strings"
	"testing"
)

const (
	testBootnodeA = "enode://b8f1cc9c5d4403703fbf377116469667d2b1823c0daf16b7250aa576bacf399e42c3930ccfcb02c5df6879565a2b8931335565f0e8d3f8e72385ecf4a4bf160a@3.36.224.80:30303"
	testBootnodeB = "enode://8729e0c825f3d9cad382555f3e46dcff21af323e89025a0e6312df541f4a9e73abfa562d64906f5e59c51fe6f0501b3e61b07979606c56329c020ed739910759@54.194.245.5:30303"
)

func TestParseBootnodes(t *testing.T) {
	nodes, err := ParseBootnodes([]string{testBootnodeA, "", " ", testBootnodeB})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2 with the empty records skipped", len(nodes))
	}
	if nodes, err := ParseBootnodes(nil); err != nil || len(nodes) != 0 {
		t.Errorf("no bootnodes: %d nodes, %v", len(nodes), err)
	}
	if _, err := ParseBootnodes([]string{testBootnodeA, "enode://bad"}); err == nil || !strings.Contains(err.Error(), "invalid bootstrap node") {
		t.Errorf("bad record: err = %v", err)
	}
}
