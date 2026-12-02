package p2p

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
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

func loadKeyFile(file string) (*ecdsa.PrivateKey, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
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

	privateKey, err = crypto.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("unable to generate a key for %s: %w", file, err)
	}

	// O_EXCL so an existing file is never replaced: one created since the load
	// above is loaded instead. A process creating it at the same moment may not
	// have written the key yet, so this load can fail; it never overwrites.
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		privateKey, err = loadKeyFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("key file %s is a symlink to a missing file", file)
		}
		if err != nil {
			return nil, fmt.Errorf("unable to load key file %s: %w", file, err)
		}
		return privateKey, nil
	}
	if err != nil {
		return nil, fmt.Errorf("unable to create key file %s: %w", file, err)
	}
	_, err = f.WriteString(hex.EncodeToString(crypto.FromECDSA(privateKey)))
	if err = errors.Join(err, f.Close()); err != nil {
		// Remove the empty or partial file, or every later start fails on it.
		return nil, errors.Join(
			fmt.Errorf("unable to write key file %s: %w", file, err),
			os.Remove(file),
		)
	}

	log.Warn().Str("file", file).Msg("Key file was not found, generated a new key file")
	return privateKey, nil
}
