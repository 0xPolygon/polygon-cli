package p2p

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	geth, err := crypto.LoadECDSA(file)
	if err != nil || !created.Equal(geth) {
		t.Fatalf("created file does not load with crypto.LoadECDSA: %v", err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("created file mode is %v, want 0600", info.Mode().Perm())
	}
}

func TestParsePrivateKeyLoadsExistingFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")
	want, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = crypto.SaveECDSA(file, want); err != nil {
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

func TestParsePrivateKeyToleratesPrefixAndWhitespace(t *testing.T) {
	want, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	hexKey := hex.EncodeToString(crypto.FromECDSA(want))
	cases := map[string]string{
		"0x prefix":          "0x" + hexKey,
		"0X prefix":          "0X" + hexKey,
		"trailing newlines":  hexKey + "\n\n\n",
		"surrounding spaces": "  " + hexKey + " \n",
	}
	for name, content := range cases {
		t.Run("file "+name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "nodekey")
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			got, err := ParsePrivateKey(file, "")
			if err != nil {
				t.Fatalf("ParsePrivateKey: %v", err)
			}
			if !want.Equal(got) {
				t.Fatal("loaded a different key than the one in the file")
			}
		})
		t.Run("key "+name, func(t *testing.T) {
			got, err := ParsePrivateKey("", content)
			if err != nil {
				t.Fatalf("ParsePrivateKey: %v", err)
			}
			if !want.Equal(got) {
				t.Fatal("parsed a different key than the one given")
			}
		})
	}
}

func TestParsePrivateKeyKeepsUnparsableFile(t *testing.T) {
	cases := map[string][]byte{
		"corrupt": []byte("not a key"),
		"empty":   {},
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

func TestParsePrivateKeyKeepsDanglingSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	file := filepath.Join(dir, "nodekey")
	if err := os.Symlink(target, file); err != nil {
		t.Fatal(err)
	}

	_, err := ParsePrivateKey(file, "")
	if err == nil || !strings.Contains(err.Error(), "symlink to a missing file") {
		t.Fatalf("expected a symlink error, got %v", err)
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("a key was written through the symlink: %v", err)
	}
}

func TestParsePrivateKeyKeepsUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot remove read access on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	file := filepath.Join(t.TempDir(), "nodekey")
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = crypto.SaveECDSA(file, key); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(file, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o600) })

	if _, err = ParsePrivateKey(file, ""); err == nil {
		t.Fatal("expected an error for an unreadable key file")
	}
	if err = os.Chmod(file, 0o600); err != nil {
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
