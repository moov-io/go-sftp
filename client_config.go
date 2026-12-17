package go_sftp

import "time"

// DefaultMaxConnectionAge is the MaxConnectionAge that a client uses when
// ClientConfig.MaxConnectionAge is zero.
const DefaultMaxConnectionAge = time.Hour

type ClientConfig struct {
	Hostname string // remote address, including port (for example "sftp.example.com:22")
	Username string // SFTP login name
	Password string // used for password authentication; may be empty when using ClientPrivateKey

	Timeout        time.Duration // TCP connect, SSH handshake, and SFTP setup timeout; zero means no timeout
	MaxConnections int           // must be >= 1; 0/negative errors from pkg/sftp after SSH connects
	PacketSize     int           // maximum SFTP packet size in bytes; zero uses the library default

	// MaxConnectionAge is the maximum time that the client uses one SSH connection.
	// The SSH library calls the host key check in the first key exchange of a
	// connection. It calls it again in a later key exchange (rekey) only if the
	// server presents a different host key. A server that changes its host key
	// can keep the old key on a connection that is open, so a client that keeps
	// one connection open can keep using the old key. When the connection is at
	// least MaxConnectionAge old, the next client call closes it and connects
	// again. The new handshake checks the host key again, and a key that does not
	// match causes ErrHostKeyMismatch.
	//
	// The age starts when the client starts to connect, including the SSH
	// handshake and SFTP setup. It is not an idle timeout.
	// The client checks the age only at the start of a call, so a call that is in
	// progress is not interrupted. Open copies the file after it releases the client
	// lock; that copy is still the Open call, so the connection stays open until the
	// copy finishes. On a server that allows only one session for each user, that
	// copy can cause the next connection to fail until it finishes. Overlapping Open
	// copies that last longer than MaxConnectionAge can keep more than one old
	// connection until those copies finish.
	// A file from Reader that is open when the age passes
	// keeps its old connection until the file closes, until the first client call after
	// one more MaxConnectionAge, or until Client.Close, whichever occurs first.
	// Closing one Reader file does not close that connection while other Reader
	// files remain. If an Open copy still uses that connection at the later call, the
	// connection stays open for the copy. When the copy finishes after that extra age,
	// the connection is closed even if a Reader file is still open.
	//
	// Zero uses DefaultMaxConnectionAge (one hour). A negative value disables
	// this check, and the client keeps one connection until it fails.
	MaxConnectionAge time.Duration

	// HostPublicKey configures an SSH public key to validate the remote server's host key.
	// If provided, this key will be merged into HostPublicKeys.
	// Deprecated: Use HostPublicKeys instead.
	HostPublicKey string

	// HostPublicKeys configures multiple SSH public keys to validate the remote server's host key.
	// Any key provided in HostPublicKey will be appended to this list.
	// Each element may be an authorized_keys line, a line that ssh-keyscan prints
	// (known_hosts format), or a base64-encoded key.
	// If HostPublicKey and HostPublicKeys are both empty, host-key checking is disabled
	// (ssh.InsecureIgnoreHostKey) and a warning is logged when the logger is non-nil.
	HostPublicKeys []string

	// ClientPrivateKey is the client private key for public-key authentication.
	// It may be a base64-encoded string or raw PEM.
	ClientPrivateKey         string
	ClientPrivateKeyPassword string // passphrase for an encrypted ClientPrivateKey; not base64 encoded

	SkipChmodAfterUpload  bool // when true, does not chmod uploaded files to 0600
	SkipDirectoryCreation bool // when true, does not create missing parent directories on upload
	SkipSyncAfterUpload   bool // when true, does not fsync after writing an uploaded file
}

// maxConnectionAge returns the age limit to use. Zero means no limit.
func (cfg ClientConfig) maxConnectionAge() time.Duration {
	switch {
	case cfg.MaxConnectionAge < 0:
		return 0
	case cfg.MaxConnectionAge == 0:
		return DefaultMaxConnectionAge
	default:
		return cfg.MaxConnectionAge
	}
}

// HostKeys returns the list of configured public keys to use for host key verification.
// It does not write into the caller's HostPublicKeys slice.
func (cfg ClientConfig) HostKeys() []string {
	n := len(cfg.HostPublicKeys)
	if cfg.HostPublicKey != "" {
		n++
	}
	keys := make([]string, 0, n)
	keys = append(keys, cfg.HostPublicKeys...)
	if cfg.HostPublicKey != "" {
		keys = append(keys, cfg.HostPublicKey)
	}
	return dedupe(keys)
}

func dedupe[T comparable](vals []T) []T {
	seen := make(map[T]struct{})
	var out []T
	for i := range vals {
		if _, ok := seen[vals[i]]; ok {
			continue
		}
		seen[vals[i]] = struct{}{}
		out = append(out, vals[i])
	}
	return out
}
