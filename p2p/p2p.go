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

// ParseBootnodes parses bootnode records, skipping empty ones.
func ParseBootnodes(bootnodes []string) ([]*enode.Node, error) {
	nodes := make([]*enode.Node, 0, len(bootnodes))
	for _, record := range bootnodes {
		if strings.TrimSpace(record) == "" {
			continue
		}
		node, err := ParseNode(record)
		if err != nil {
			return nil, fmt.Errorf("invalid bootstrap node: %v", err)
		}
		nodes = append(nodes, node)
	}

	return nodes, nil
}

// ParsePrivateKey loads a private key from a file path or hex string.
// Both accept the hex-encoded key with surrounding whitespace and an optional
// 0x prefix.
// If file is provided, it loads the key from it. Only if the file doesn't exist
// does it generate a new key and save it there; any other error (unreadable or
// unparsable file) is returned, so an existing key file is never overwritten.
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

// errInvalidHexKey replaces the hex decoder's errors, which quote the offending
// character and so would put part of a key into logs.
var errInvalidHexKey = errors.New("not a 32-byte hex key")

func parseHexKey(s string) (*ecdsa.PrivateKey, error) {
	s = strings.TrimSpace(strings.TrimPrefix(s, "\ufeff"))
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	key, err := crypto.HexToECDSA(s)
	if err != nil {
		return nil, errInvalidHexKey
	}
	return key, nil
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
		return nil, errors.New(describeNonRegular(info.Mode()))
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

	privateKey, err = crypto.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("unable to generate a key for %s: %w", file, err)
	}
	if err = crypto.SaveECDSA(file, privateKey); err != nil {
		return nil, fmt.Errorf("unable to save key file %s: %w", file, err)
	}

	log.Warn().Str("file", file).Msg("Key file was not found, generated a new key file")
	return privateKey, nil
}

func describeNonRegular(mode fs.FileMode) string {
	switch {
	case mode.IsDir():
		return "is a directory, not a key file"
	case mode&fs.ModeNamedPipe != 0:
		return "is a named pipe, not a key file"
	case mode&fs.ModeSocket != 0:
		return "is a socket, not a key file"
	case mode&fs.ModeDevice != 0:
		return "is a device, not a key file"
	default:
		return "is not a regular file"
	}
}
