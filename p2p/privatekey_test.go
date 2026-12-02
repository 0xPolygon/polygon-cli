package p2p

import (
	"crypto/ecdsa"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func TestParsePrivateKeyCreatesSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	dir := t.TempDir()
	volume := filepath.Join(dir, "volume")
	if err := os.Mkdir(volume, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "nodekey")
	if err := os.Symlink(filepath.Join("volume", "nodekey"), file); err != nil {
		t.Fatal(err)
	}

	created, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced")
	}
	atTarget, err := crypto.LoadECDSA(filepath.Join(volume, "nodekey"))
	if err != nil {
		t.Fatalf("no key at the symlink target: %v", err)
	}
	if !created.Equal(atTarget) {
		t.Fatal("the key at the target differs from the one returned")
	}
	loaded, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey through the symlink: %v", err)
	}
	if !created.Equal(loaded) {
		t.Fatal("second run loaded a different key")
	}
}

func TestParsePrivateKeyResolvesRelativeSymlinkFromRealDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "real", "sub")
	data := filepath.Join(root, "real", "data")
	for _, dir := range []string{sub, data} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(sub, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "data", "nodekey"), filepath.Join(sub, "nodekey")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "alias", "nodekey")

	created, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	atTarget, err := crypto.LoadECDSA(filepath.Join(data, "nodekey"))
	if err != nil {
		t.Fatalf("no key where the kernel resolves the symlink: %v", err)
	}
	if !created.Equal(atTarget) {
		t.Fatal("the key at the target differs from the one returned")
	}
	loaded, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey through the symlinks: %v", err)
	}
	if !created.Equal(loaded) {
		t.Fatal("second run loaded a different key")
	}
}

func TestParsePrivateKeyCreatesLongNamedFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), strings.Repeat("k", 250))

	created, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	loaded, err := ParsePrivateKey(file, "")
	if err != nil {
		t.Fatalf("ParsePrivateKey on the created file: %v", err)
	}
	if !created.Equal(loaded) {
		t.Fatal("second run loaded a different key")
	}
}

func TestParsePrivateKeyRejectsSymlinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}

	if _, err := ParsePrivateKey(a, ""); err == nil {
		t.Fatal("expected an error for a symlink loop")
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

func TestParsePrivateKeyRejectsOversizedFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")
	content := []byte(strings.Repeat("a", maxKeyFileSize+1))
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ParsePrivateKey(file, "")
	if err == nil || !strings.Contains(err.Error(), "not a key file") {
		t.Fatalf("expected a size error, got %v", err)
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(content) {
		t.Fatal("key file was overwritten")
	}
}

func TestParsePrivateKeyLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := ParsePrivateKey(filepath.Join(dir, "nodekey"), ""); err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "nodekey" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory holds %v, want only nodekey", names)
	}
}

func TestParsePrivateKeyConcurrentCreateAgrees(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(probe, probe+"-link"); err != nil {
		t.Skipf("no hard links here, so creation is not atomic: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(probe + "-link"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "nodekey")
	const n = 16
	keys := make([]*ecdsa.PrivateKey, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i], errs[i] = ParsePrivateKey(file, "")
		}()
	}
	wg.Wait()

	onDisk, err := crypto.LoadECDSA(file)
	if err != nil {
		t.Fatalf("key file does not load: %v", err)
	}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if !onDisk.Equal(keys[i]) {
			t.Fatalf("call %d returned a key that is not the one on disk", i)
		}
	}
}

func TestCreateKeyFileExclusiveNeverReplaces(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")
	first, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	created, err := createKeyFileExclusive(file, first)
	if err != nil || !created {
		t.Fatalf("first create: created=%v err=%v", created, err)
	}

	second, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	created, err = createKeyFileExclusive(file, second)
	if err != nil || created {
		t.Fatalf("second create: created=%v err=%v", created, err)
	}
	got, err := crypto.LoadECDSA(file)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Equal(got) {
		t.Fatal("existing key file was replaced")
	}
}

func TestParsePrivateKeyRejectsNonRegularFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nodekey")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := ParsePrivateKey(dir, "")
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected an is-a-directory error, got %v", err)
	}
}
