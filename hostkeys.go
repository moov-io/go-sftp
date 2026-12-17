package go_sftp

import (
	"bytes"
	"crypto/fips140"
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/moov-io/go-sftp/pkg/sshx"
	"golang.org/x/crypto/ssh"
)

// ErrHostKeyMismatch is the error when the host key of the server is not one of the configured host keys.
var ErrHostKeyMismatch = errors.New("sftp: no matching host keys")

type MultiKeyCallback struct {
	hostKeys []ssh.PublicKey
}

func NewMultiKeyCallback(keys []string) (ssh.HostKeyCallback, error) {
	m, err := newMultiKeyCallback(keys)
	if err != nil {
		return nil, fmt.Errorf("sftp: %w", err)
	}
	return m.check, nil
}

func newMultiKeyCallback(keys []string) (*MultiKeyCallback, error) {
	m := &MultiKeyCallback{}
	for i := range keys {
		pubKey, err := sshx.ReadPubKey([]byte(keys[i]))
		if err != nil {
			return nil, fmt.Errorf("reading host key at index %d: %w", i, err)
		}
		m.hostKeys = append(m.hostKeys, pubKey)
	}
	return m, nil
}

// hostKeyAlgorithms returns the host key algorithms to offer for the pinned keys.
// The algorithms are in the same order of preference as the default list of the
// SSH library, so a server with more than one pinned key type presents the same
// key as before. Without this list, the SSH library offers its
// default algorithms, and a server with more than one host key can present a key
// of a type that is not pinned. It returns nil when a pinned key has a type that
// is not known here, so that the SSH library uses its default algorithms.
func (m *MultiKeyCallback) hostKeyAlgorithms() []string {
	var algos []string
	add := func(a ...string) {
		for _, algo := range a {
			if !slices.Contains(algos, algo) {
				algos = append(algos, algo)
			}
		}
	}
	for _, key := range m.hostKeys {
		switch key.Type() {
		case ssh.KeyAlgoRSA:
			add(ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA)
		case ssh.KeyAlgoED25519:
			add(ssh.KeyAlgoED25519)
		case ssh.KeyAlgoECDSA256:
			add(ssh.KeyAlgoECDSA256)
		case ssh.KeyAlgoECDSA384:
			add(ssh.KeyAlgoECDSA384)
		case ssh.KeyAlgoECDSA521:
			add(ssh.KeyAlgoECDSA521)
		case ssh.KeyAlgoSKECDSA256:
			add(ssh.KeyAlgoSKECDSA256)
		case ssh.KeyAlgoSKED25519:
			add(ssh.KeyAlgoSKED25519)
		default:
			return nil
		}
	}
	if fips140.Enabled() {
		// In FIPS 140 mode, the SSH library does not offer ssh-rsa by default,
		// because ssh-rsa uses SHA-1.
		algos = slices.DeleteFunc(algos, func(algo string) bool {
			return algo == ssh.KeyAlgoRSA
		})
	}
	slices.SortStableFunc(algos, func(a, b string) int {
		return hostKeyAlgorithmRank(a) - hostKeyAlgorithmRank(b)
	})
	return algos
}

// defaultHostKeyAlgorithmOrder is the order of preference of the default host key
// algorithms in golang.org/x/crypto/ssh.
var defaultHostKeyAlgorithmOrder = []string{
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSA,
	ssh.KeyAlgoED25519,
}

func hostKeyAlgorithmRank(algo string) int {
	if i := slices.Index(defaultHostKeyAlgorithmOrder, algo); i >= 0 {
		return i
	}
	return len(defaultHostKeyAlgorithmOrder)
}

// check is an ssh.HostKeyCallback based on ssh.FixedHostKey, running the equality check against each configured key.
func (m *MultiKeyCallback) check(_ string, _ net.Addr, key ssh.PublicKey) error {
	for _, mKey := range m.hostKeys {
		if bytes.Equal(key.Marshal(), mKey.Marshal()) {
			return nil
		}
	}
	return ErrHostKeyMismatch
}

// isHostKeyNegotiationError reports whether err is the SSH handshake error when
// the client and the server have no host key algorithm in common.
func isHostKeyNegotiationError(err error) bool {
	var negotiationErr *ssh.AlgorithmNegotiationError
	return errors.As(err, &negotiationErr) && negotiationErr.What == "host key"
}
