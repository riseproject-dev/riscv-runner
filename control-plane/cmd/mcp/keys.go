// SPDX-License-Identifier: MIT

package main

import (
	"crypto"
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
// works on ssh.Signer and ssh.PublicKey, so changing the RSA size is a change
// of MCP_SSH_KEY_TYPE.
func generateKey(keyType string) (crypto.Signer, error) {
	n, err := rsaBits(keyType)
	if err != nil {
		return nil, err
	}
	return rsa.GenerateKey(rand.Reader, n)
}

// validateKeyType checks MCP_SSH_KEY_TYPE at startup without paying for an
// RSA generation.
func validateKeyType(keyType string) error {
	_, err := rsaBits(keyType)
	return err
}

// rsaBits parses "rsa-<bits>". RSA is the only supported key type.
func rsaBits(keyType string) (int, error) {
	bits, ok := strings.CutPrefix(keyType, "rsa-")
	if !ok {
		return 0, fmt.Errorf("unsupported key type %q (want rsa-<bits>)", keyType)
	}
	n, err := strconv.Atoi(bits)
	if err != nil || n < 2048 || n > 8192 {
		return 0, fmt.Errorf("unsupported RSA size %q (2048..8192)", bits)
	}
	return n, nil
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
