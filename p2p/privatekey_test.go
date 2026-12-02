package p2p

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestParsePrivateKeyCreatesMissingFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")

	created, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	loaded, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey on the created file: %v", err)
	}
	if !created.Equal(loaded) {
		t.Fatal("second run loaded a different key than the first run saved")
	}
}

func TestParsePrivateKeyLoadsExistingFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")
	want, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := crypto.SaveECDSA(file, want); err != nil {
		t.Fatal(err)
	}

	got, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	if !want.Equal(got) {
		t.Fatal("loaded a different key than the one in the file")
	}
}

func TestParsePrivateKeyKeepsUnparsableFile(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"0x prefix": []byte("0x" + hex.EncodeToString(crypto.FromECDSA(key))),
		"corrupt":   []byte("not a key"),
		"empty":     {},
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "nodekey")
			if err := os.WriteFile(file, content, 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := ParsePrivateKey(file, ""); err == nil {
				t.Fatal("expected an error for an unparsable key file")
			}
			after, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(content) {
				t.Fatal("key file was overwritten")
			}
		})
	}
}

func TestParsePrivateKeyKeepsUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	file := filepath.Join(t.TempDir(), "nodekey")
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := crypto.SaveECDSA(file, key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o600) })

	if _, err := ParsePrivateKey(file, ""); err == nil {
		t.Fatal("expected an error for an unreadable key file")
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := crypto.LoadECDSA(file)
	if err != nil {
		t.Fatalf("key file no longer loads: %v", err)
	}
	if !key.Equal(got) {
		t.Fatal("key file was overwritten")
	}
}
