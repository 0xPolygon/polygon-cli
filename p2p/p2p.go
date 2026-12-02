package p2p

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/rs/zerolog/log"
)

func Listen(ln *enode.LocalNode) (*net.UDPConn, error) {
	socket, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}

	// Configure UDP endpoint in ENR from listener address.
	usocket := socket.(*net.UDPConn)
	uaddr := socket.LocalAddr().(*net.UDPAddr)

	if uaddr.IP.IsUnspecified() {
		ln.SetFallbackIP(net.IP{127, 0, 0, 1})
	} else {
		ln.SetFallbackIP(uaddr.IP)
	}

	ln.SetFallbackUDP(uaddr.Port)

	return usocket, nil
}

func decodeRecordHex(b []byte) ([]byte, bool) {
	if bytes.HasPrefix(b, []byte("0x")) {
		b = b[2:]
	}

	dec := make([]byte, hex.DecodedLen(len(b)))
	_, err := hex.Decode(dec, b)

	return dec, err == nil
}

func decodeRecordBase64(b []byte) ([]byte, bool) {
	if bytes.HasPrefix(b, []byte("enr:")) {
		b = b[4:]
	}

	dec := make([]byte, base64.RawURLEncoding.DecodedLen(len(b)))
	n, err := base64.RawURLEncoding.Decode(dec, b)

	return dec[:n], err == nil
}

// parseRecord parses a node record from hex, base64, or raw binary input.
func parseRecord(source string) (*enr.Record, error) {
	bin := []byte(source)

	if d, ok := decodeRecordHex(bytes.TrimSpace(bin)); ok {
		bin = d
	} else if d, ok := decodeRecordBase64(bytes.TrimSpace(bin)); ok {
		bin = d
	}

	var r enr.Record
	err := rlp.DecodeBytes(bin, &r)

	return &r, err
}

// ParseNode parses a node record and verifies its signature.
func ParseNode(source string) (*enode.Node, error) {
	if strings.HasPrefix(source, "enode://") {
		return enode.ParseV4(source)
	}

	r, err := parseRecord(source)
	if err != nil {
		return nil, err
	}

	return enode.New(enode.ValidSchemes, r)
}

// ParseBootnodes parses the bootnodes string and returns a node slice.
func ParseBootnodes(bootnodes string) ([]*enode.Node, error) {
	s := strings.Split(bootnodes, ",")

	nodes := make([]*enode.Node, len(s))
	var err error
	for i, record := range s {
		nodes[i], err = ParseNode(record)
		if err != nil {
			return nil, fmt.Errorf("invalid bootstrap node: %v", err)
		}
	}

	return nodes, nil
}

// ParsePrivateKey loads a private key from a file path or hex string.
// Both accept the hex-encoded key with surrounding whitespace and an optional
// 0x prefix.
// If file is provided, it loads the key from it. If the file doesn't exist, it
// generates a new key and creates the file, never replacing one that already
// exists. Any other error (unreadable or unparsable file) is returned.
// If key is provided instead, it parses the hex-encoded private key string.
// If neither file nor key is provided, it generates and returns a new private key.
func ParsePrivateKey(file string, key string) (*ecdsa.PrivateKey, error) {
	if len(file) > 0 {
		return loadOrCreateKeyFile(file)
	}

	if len(key) > 0 {
		privateKey, err := parseHexKey(key)
		if err != nil {
			return nil, fmt.Errorf("unable to parse private key: %w", err)
		}
		return privateKey, nil
	}

	return crypto.GenerateKey()
}

func parseHexKey(s string) (*ecdsa.PrivateKey, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	return crypto.HexToECDSA(s)
}

// maxKeyFileSize bounds how much of a key file is read: a hex key is 64 bytes,
// so anything much larger is the wrong file, and reading it whole could hang
// or exhaust memory.
const maxKeyFileSize = 1024

func loadKeyFile(file string) (*ecdsa.PrivateKey, error) {
	// Stat first: opening or reading a FIFO or a device can block forever.
	info, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file (%s)", info.Mode().Type())
	}

	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, maxKeyFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxKeyFileSize {
		return nil, fmt.Errorf("larger than %d bytes, not a key file", maxKeyFileSize)
	}
	return parseHexKey(string(b))
}

func loadOrCreateKeyFile(file string) (*ecdsa.PrivateKey, error) {
	privateKey, err := loadKeyFile(file)
	if err == nil {
		return privateKey, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("unable to load key file %s: %w", file, err)
	}
	if info, lerr := os.Lstat(file); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("key file %s is a symlink to a missing file", file)
	}

	privateKey, err = crypto.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("unable to generate a key for %s: %w", file, err)
	}
	created, err := createKeyFile(file, privateKey)
	if err != nil {
		return nil, fmt.Errorf("unable to create key file %s: %w", file, err)
	}
	if !created {
		// Another process created it since the load above; use its key.
		privateKey, err = loadKeyFile(file)
		if err != nil {
			return nil, fmt.Errorf("unable to load key file %s: %w", file, err)
		}
		return privateKey, nil
	}

	log.Warn().Str("file", file).Msg("Key file was not found, generated a new key file")
	return privateKey, nil
}

// createKeyFile writes the key to a synced temp file in the same directory and
// hard-links it to file, so the key appears complete or not at all and an
// existing file is never replaced. It reports false if file already exists.
// If linking fails for any other reason (usually no hard-link support) it falls
// back to createKeyFileExclusive, which is not atomic: a crash mid-write, or a
// concurrent reader, can see an empty or partial file.
func createKeyFile(file string, key *ecdsa.PrivateKey) (bool, error) {
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".tmp-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	if err = writeKey(tmp, key); err != nil {
		return false, err
	}

	err = os.Link(tmp.Name(), file)
	if err == nil {
		syncDir(filepath.Dir(file))
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	// Platforms report missing hard-link support in different ways (EPERM,
	// ENOTSUP, ERROR_INVALID_FUNCTION on FAT), so fall back on any other error;
	// a real problem such as a full disk fails the fallback too, and both
	// errors are reported.
	created, ferr := createKeyFileExclusive(file, key)
	if ferr != nil {
		return false, errors.Join(fmt.Errorf("link: %w", err), ferr)
	}
	return created, nil
}

// syncDir makes a new directory entry durable. Best effort: not every platform
// can sync a directory, and the key itself is already synced.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// createKeyFileExclusive creates file with O_EXCL and writes the key into it,
// removing the file again if the write fails. It reports false if file
// already exists.
func createKeyFileExclusive(file string, key *ecdsa.PrivateKey) (bool, error) {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = writeKey(f, key); err != nil {
		return false, errors.Join(err, os.Remove(file))
	}
	syncDir(filepath.Dir(file))
	return true, nil
}

func writeKey(f *os.File, key *ecdsa.PrivateKey) error {
	_, err := f.WriteString(hex.EncodeToString(crypto.FromECDSA(key)))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
