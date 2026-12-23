// SPDX-License-Identifier: MIT

package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Bearer token prefixes let secret scanners spot leaked tokens.
const (
	agentTokenPrefix = "riscv_runner_agent_"
	podTokenPrefix   = "riscv_runner_pod_"
)

// generateKey is the only code that knows about key types. Everything else
// works on ssh.Signer and ssh.PublicKey, so migrating key types is a change
// of MCP_SSH_KEY_TYPE.
func generateKey(keyType string) (crypto.Signer, error) {
	switch keyType {
	case "ed25519":
		_, k, err := ed25519.GenerateKey(rand.Reader)
		return k, err
	case "ecdsa-p256":
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "ecdsa-p384":
		return ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case "ecdsa-p521":
		return ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	}
	if bits, ok := strings.CutPrefix(keyType, "rsa-"); ok {
		n, err := strconv.Atoi(bits)
		if err != nil || n < 2048 || n > 8192 {
			return nil, fmt.Errorf("unsupported RSA size %q (2048..8192)", bits)
		}
		return rsa.GenerateKey(rand.Reader, n)
	}
	return nil, fmt.Errorf("unsupported key type %q", keyType)
}

// validateKeyType checks MCP_SSH_KEY_TYPE at startup without paying for an
// RSA generation.
func validateKeyType(keyType string) error {
	if bits, ok := strings.CutPrefix(keyType, "rsa-"); ok {
		n, err := strconv.Atoi(bits)
		if err != nil || n < 2048 || n > 8192 {
			return fmt.Errorf("unsupported RSA size %q (2048..8192)", bits)
		}
		return nil
	}
	_, err := generateKey(keyType)
	return err
}

// keyPair is one generated SSH key in every encoding the contracts use.
type keyPair struct {
	PrivatePEM  []byte
	Public      ssh.PublicKey
	Authorized  string
	Fingerprint string
}

func newKeyPair(keyType string) (keyPair, error) {
	k, err := generateKey(keyType)
	if err != nil {
		return keyPair{}, err
	}
	signer, err := ssh.NewSignerFromSigner(k)
	if err != nil {
		return keyPair{}, err
	}
	block, err := ssh.MarshalPrivateKey(k, "")
	if err != nil {
		return keyPair{}, err
	}
	pub := signer.PublicKey()
	return keyPair{
		PrivatePEM:  pem.EncodeToMemory(block),
		Public:      pub,
		Authorized:  authorizedKey(pub),
		Fingerprint: ssh.FingerprintSHA256(pub),
	}, nil
}

// authorizedKey is the single-line, comment-free form shared by the DB, the
// pod secret and known_hosts.
func authorizedKey(pub ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// newBearerToken returns a prefixed token and the SHA-256 the mcp service stores.
func newBearerToken(prefix string) (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	tok := prefix + base64.RawURLEncoding.EncodeToString(b)
	return tok, hashToken(tok), nil
}

func hashToken(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}
