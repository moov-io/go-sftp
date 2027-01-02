// Copyright 2022 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

// Package go_sftp provides an SFTP client for uploading, listing, and opening
// files on a remote server.
//
// The package name is go_sftp, so import it with an alias:
//
//	import gosftp "github.com/moov-io/go-sftp"
//
// NewClient accepts a moov-io/base logger (a nil logger is allowed) and a
// ClientConfig. If the initial connection fails, NewClient still returns a
// non-nil Client along with the error so later calls can retry. Set at least
// one of HostPublicKey or HostPublicKeys; leaving both empty disables host-key
// verification. The client opens a new connection, and thus checks the host key
// again, when its connection is older than ClientConfig.MaxConnectionAge.
package go_sftp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	posixpath "path"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/kit/metrics/prometheus"
	"github.com/moov-io/base/log"
	"github.com/pkg/sftp"
	stdprometheus "github.com/prometheus/client_golang/prometheus"
	"golang.org/x/crypto/ssh"
)

var (
	sftpAgentUp = prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
		Name: "sftp_agent_up",
		Help: "Status of SFTP agent connection",
	}, []string{"hostname"})

	sftpConnectionRetries = prometheus.NewCounterFrom(stdprometheus.CounterOpts{
		Name: "sftp_connection_retries",
		Help: "Counter of SFTP connection retry attempts",
	}, []string{"hostname"})
)

type Client interface {
	Ping() error
	Close() error

	Open(path string) (*File, error)
	Reader(path string) (*File, error)

	Delete(path string) error
	UploadFile(path string, contents io.ReadCloser) error

	ListFiles(dir string) ([]string, error)
	Walk(dir string, fn fs.WalkDirFunc) error
}

type client struct {
	logger log.Logger
	cfg    ClientConfig

	mu sync.Mutex // protects all read/write methods

	// stateMu guards current, retired and generation. Close and the Close of Reader files
	// lock only stateMu, and stateMu is never held during network calls, so they
	// do not wait for a call that holds mu.
	stateMu    sync.Mutex
	current    *session
	retired    []*session
	generation uint64 // incremented by Close
	dialCancel func() // stops the connection attempt that is in progress, if any
	opGen      uint64 // generation when the call in progress got its connection; guarded by stateMu

	now func() time.Time // for tests; nil uses time.Now
}

// NewClient returns an SFTP client for cfg.
//
// If the first connection attempt fails, NewClient still returns a non-nil
// Client along with the error so later calls can retry. If cfg is nil, the
// Client is nil.
//
// MaxConnections must be >= 1. Zero or negative values make NewClient return
// a non-nil Client and an error wrapping pkg/sftp's
// "n must be greater or equal to 1" after a successful SSH connection.
// The caller's ClientConfig is not mutated. A nil logger is allowed; pass a
// logger if you want connection and host-key warnings recorded through
// moov-io/base. When host-key checking is skipped, the warning is logged only
// if logger is non-nil.
func NewClient(logger log.Logger, cfg *ClientConfig) (Client, error) {
	if cfg == nil {
		return nil, errors.New("nil SFTP config")
	}

	cc := &client{cfg: *cfg, logger: logger}

	conn, err := cc.connection()
	cc.record(err) // track up metric for remote server
	err = cc.clearConnectionOnError(err)

	// Print an initial startup message
	if conn != nil && logger != nil {
		wd, wdErr := conn.Getwd()
		if wdErr != nil {
			err = cc.clearConnectionOnError(wdErr)
		}
		if wd != "" {
			logger.Logf("starting SFTP client in %s", wd)
		}
	}

	return cc, err
}

// connection returns an sftp.Client which is connected to the remote server.
// This function will attempt to establish a new connection if none exists already.
//
// connection must be called within a mutex lock.
func (c *client) connection() (*sftp.Client, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	return s.client, nil
}

// session returns the current session, and connects when there is no usable session.
// When the current session is older than MaxConnectionAge, session connects again so
// that the host key is checked again. It never uses the old session after a failed reconnect.
//
// session must be called within a mutex lock (c.mu). It locks c.stateMu only for short steps.
func (c *client) session() (*session, error) {
	return c.sessionAt(nil)
}

// sessionAt is session, except that when wantGen is not nil it returns an error
// if Close ran after the generation *wantGen. It must be called within c.mu.
func (c *client) sessionAt(wantGen *uint64) (*session, error) {
	if c == nil {
		return nil, errors.New("nil client / config")
	}

	// Look at the current session with a short lock. The health check and the
	// connection attempt below run without stateMu. Close closes the current
	// session and cancels a connection attempt, so it can stop a call that waits
	// for an unresponsive server.
	c.stateMu.Lock()
	now := c.timeNow()
	age := c.cfg.maxConnectionAge()
	c.closeExpiredRetiredLocked(now, age)

	s := c.current
	expired := false
	if s != nil && age > 0 && now.Sub(s.connectedAt) >= age {
		c.retireLocked(now)
		s = nil
		expired = true
	}
	gen := c.generation
	c.stateMu.Unlock()
	if expired && c.logger != nil {
		// Log without stateMu, so a slow logger does not block Close.
		c.logger.Info().Logf("sftp: connection to %s is older than %v, connecting again to check the host key", c.cfg.Hostname, age)
	}
	if wantGen != nil && gen != *wantGen {
		return nil, errors.New("sftp: client closed")
	}

	if s != nil {
		// Verify the connection works and if not drop through and reconnect
		if _, err := s.client.Getwd(); err == nil {
			c.stateMu.Lock()
			defer c.stateMu.Unlock()
			if c.generation != gen || c.current != s {
				return nil, errors.New("sftp: client closed")
			}
			c.opGen = gen
			return s, nil
		}
		// Our connection is having issues, so close it and connect again
		c.stateMu.Lock()
		if c.generation != gen {
			c.stateMu.Unlock()
			return nil, errors.New("sftp: client closed")
		}
		if c.current == s {
			c.teardownLocked()
		}
		c.stateMu.Unlock()
	}

	// Close cancels ctx, which stops a connection attempt that waits for the server.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.stateMu.Lock()
	if c.generation != gen {
		c.stateMu.Unlock()
		return nil, errors.New("sftp: client closed")
	}
	c.dialCancel = cancel
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		c.dialCancel = nil
		c.stateMu.Unlock()
	}()

	// Age starts when this connect attempt starts, so handshake and SFTP setup
	// count toward MaxConnectionAge.
	openedAt := c.timeNow()
	conn, client, err := sftpConnect(ctx, c.logger, c.cfg)
	if err != nil {
		if e := connectingError(ctx); e != nil {
			return nil, e
		}
		if errors.Is(err, errConnectTimeout) || errors.Is(err, errConnectClosed) {
			return nil, err
		}
		return nil, fmt.Errorf("sftp: %w", err)
	}

	sess := &session{
		conn:        conn,
		client:      client,
		connectedAt: openedAt,
	}

	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.generation != gen {
		// Close ran while this call was connecting, so do not keep the new connection.
		sess.close()
		return nil, errConnectClosed
	}
	c.current = sess
	c.opGen = gen
	return sess, nil
}

// reconnectedSession returns the session after clearConnectionOnError connected again.
// It fails when Close ran during the call, so a failed call does not start a new connection.
// It must be called within c.mu.
func (c *client) reconnectedSession() (*session, error) {
	c.stateMu.Lock()
	gen := c.opGen
	c.stateMu.Unlock()
	return c.sessionAt(&gen)
}

// reconnected is like reconnectedSession and returns the SFTP client.
func (c *client) reconnected() (*sftp.Client, error) {
	s, err := c.reconnectedSession()
	if err != nil {
		return nil, err
	}
	return s.client, nil
}

// connectionLost reports whether err is a lost SSH/SFTP connection.
// It matches the pkg/sftp fxerr sentinels (and wrappers). A *sftp.StatusError
// from the wire does not match those sentinels with errors.Is, so a server
// FAILURE or EOF status does not reconnect; only a wrapped sentinel does.
func connectionLost(err error) bool {
	// Possible errors from github.com/pkg/sftp/request-errors.go
	return errors.Is(err, sftp.ErrSSHFxEOF) ||
		errors.Is(err, sftp.ErrSSHFxFailure) ||
		errors.Is(err, sftp.ErrSSHFxBadMessage) ||
		errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, sftp.ErrSSHFxConnectionLost)
}

// clearConnectionOnError accepts any error from a call involving the SSH/SFTP connection.
// If an error is encountered that causes either connection (SSH or SFTP) to be
// lost it will tear down the connections. The next invocation of c.connection()
// will re-establish new connections.
//
// When the error is captured by clearConnectionOnError the client will attempt to reconnect
// and that new connection error will be returned.
func (c *client) clearConnectionOnError(err error) error {
	if err == nil {
		return nil
	}
	if connectionLost(err) {
		// Teardown the existing connections
		c.stateMu.Lock()
		gen := c.opGen
		if c.generation != gen {
			// Close ran during this call, so do not connect again.
			c.stateMu.Unlock()
			return err
		}
		c.teardownLocked()
		c.stateMu.Unlock()

		// Reconnect if needed and replace the initial error. The reconnect fails
		// when Close runs after the check above.
		_, err = c.sessionAt(&gen)
	}
	return err
}

// clearFailedCall is clearConnectionOnError for a call that is not tried again.
// It connects again in the same way, but it returns err when the new connection
// works, because the call itself did not finish.
func (c *client) clearFailedCall(err error) error {
	if connErr := c.clearConnectionOnError(err); connErr != nil {
		return connErr
	}
	return err
}

// afterRemoteError reconnects on a lost connection. A failed reconnect is
// returned so the caller can stop. Other errors leave the current client in
// place for the next call.
func (c *client) afterRemoteError(conn *sftp.Client, err error) (*sftp.Client, error) {
	cleared := c.clearConnectionOnError(err)
	if connectionLost(err) && cleared != nil {
		return nil, cleared
	}
	return c.currentClient(conn), nil
}

// hostKeyCallback logs a one-time warning when host-key checking is skipped.
// If logger is nil, the warning is not printed; there is no stderr fallback.
var (
	hostKeyCallbackOnce sync.Once
	hostKeyCallback     = func(logger log.Logger) {
		msg := "sftp: WARNING!!! Insecure default of skipping SFTP host key validation. Please set HostPublicKey(s)"
		if logger != nil {
			logger.Warn().Log(msg)
		}
	}
)

func sftpConnect(ctx context.Context, logger log.Logger, cfg ClientConfig) (*ssh.Client, *sftp.Client, error) {
	conf := &ssh.ClientConfig{
		User:    cfg.Username,
		Timeout: cfg.Timeout,
	}
	conf.SetDefaults()

	if hostKeys := cfg.HostKeys(); len(hostKeys) > 0 {
		pinned, err := newMultiKeyCallback(hostKeys)
		if err != nil {
			return nil, nil, err
		}
		conf.HostKeyCallback = pinned.check
		// Offer only the algorithms of the pinned key types, so the server
		// presents a key that can match.
		conf.HostKeyAlgorithms = pinned.hostKeyAlgorithms()
	} else {
		hostKeyCallbackOnce.Do(func() {
			hostKeyCallback(logger)
		})
		//nolint:gosec
		conf.HostKeyCallback = ssh.InsecureIgnoreHostKey() // insecure default
	}
	// Setup various Authentication methods
	if cfg.Password != "" {
		conf.Auth = append(conf.Auth, ssh.Password(cfg.Password))
	}
	if cfg.ClientPrivateKey != "" {
		signer, err := readSigner(cfg.ClientPrivateKey, cfg.ClientPrivateKeyPassword)
		if err != nil {
			return nil, nil, fmt.Errorf("sftpConnect: failed to read client private key: %w", err)
		}
		conf.Auth = append(conf.Auth, ssh.PublicKeys(signer))
	}

	// Connect to the remote server
	var client *ssh.Client
	var err error
	for i := 0; i < 3; i++ {
		if i > 0 {
			sftpConnectionRetries.With("hostname", cfg.Hostname).Add(1)
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
			}
		}
		client, err = dialSSH(ctx, cfg.Hostname, conf) // retry connection
		if err != nil && len(conf.HostKeyAlgorithms) > 0 && isHostKeyNegotiationError(err) {
			// The server has no host key of a pinned key type. Before the client
			// limited the host key algorithms, the host key check returned
			// ErrHostKeyMismatch in this case.
			err = fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
		}
		if client != nil || errors.Is(err, ErrHostKeyMismatch) || ctx.Err() != nil {
			break // a new try cannot fix a host key that does not match
		}
	}
	if client == nil {
		if err != nil {
			return nil, nil, fmt.Errorf("sftpConnect: %w", err)
		}
		return nil, nil, fmt.Errorf("sftpConnect: unable to establish ssh connection")
	}

	// Bound NewSession, RequestSubsystem, the pipes, and NewClientPipe with
	// one Timeout. The dial loop above uses Timeout on each try, so one
	// deadline must not cover the retries and this setup together.
	setupCtx, stopSetup := withTimeout(ctx, cfg.Timeout)
	defer stopSetup()

	// Close the connection when setupCtx is canceled, so that the setup below does not wait for the server.
	stopClose := context.AfterFunc(setupCtx, func() { client.Close() })

	session, err := client.NewSession()
	if err != nil {
		return nil, nil, abortSetup(client, stopClose, setupCtx, err)
	}
	if err = session.RequestSubsystem("sftp"); err != nil {
		return nil, nil, abortSetup(client, stopClose, setupCtx, err)
	}
	pw, err := session.StdinPipe()
	if err != nil {
		return nil, nil, abortSetup(client, stopClose, setupCtx, err)
	}
	pr, err := session.StdoutPipe()
	if err != nil {
		return nil, nil, abortSetup(client, stopClose, setupCtx, err)
	}

	var opts = []sftp.ClientOption{
		sftp.MaxConcurrentRequestsPerFile(cfg.MaxConnections),
	}
	if cfg.PacketSize > 0 {
		opts = append(opts, sftp.MaxPacket(cfg.PacketSize))
	}

	sftpClient, err := sftp.NewClientPipe(pr, pw, opts...)
	stopped := stopClose()
	if err != nil {
		if stopped {
			go client.Close()
		}
		if e := connectingError(setupCtx); e != nil {
			return nil, nil, e
		}
		return nil, nil, fmt.Errorf("sftp connect: %w", err)
	}
	if !stopped {
		sftpClient.Close()
		go client.Close()
		if e := connectingError(setupCtx); e != nil {
			return nil, nil, e
		}
		return nil, nil, errConnectClosed
	}

	return client, sftpClient, nil
}

func abortSetup(client *ssh.Client, stopClose func() bool, ctx context.Context, err error) error {
	go client.Close()
	stopClose()
	if e := connectingError(ctx); e != nil {
		return e
	}
	return err
}

var (
	errConnectTimeout = errors.New("sftp: timed out while connecting")
	errConnectClosed  = errors.New("sftp: client closed while connecting")
)

// withTimeout returns ctx with a deadline of d when d is positive.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// connectingError returns a timeout or close error when ctx is done.
func connectingError(ctx context.Context) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errConnectTimeout
	}
	return errConnectClosed
}

// dialSSH is like ssh.Dial, but it stops when ctx is canceled and, when conf.Timeout
// is set, it applies that time to the SSH handshake too. ssh.Dial uses Timeout only
// for the TCP connection, so a server that accepts the connection and does not
// answer would block the handshake.
func dialSSH(ctx context.Context, addr string, conf *ssh.ClientConfig) (*ssh.Client, error) {
	dialer := net.Dialer{Timeout: conf.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// Close the connection when ctx is canceled, which stops the handshake.
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopClose()

	if conf.Timeout > 0 {
		if err := conn.SetDeadline(time.Now().Add(conf.Timeout)); err != nil {
			conn.Close()
			return nil, err
		}
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, conf)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if conf.Timeout > 0 {
		if err := conn.SetDeadline(time.Time{}); err != nil {
			sshConn.Close()
			return nil, err
		}
	}
	return ssh.NewClient(sshConn, chans, reqs), nil
}

func readSigner(raw, passphrase string) (ssh.Signer, error) {
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if len(decoded) > 0 && err == nil {
		return readPrivateKey(decoded, passphrase)
	}
	return readPrivateKey([]byte(raw), passphrase)
}

func readPrivateKey(data []byte, passphrase string) (ssh.Signer, error) {
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
	}
	return ssh.ParsePrivateKey(data)
}

func (c *client) Ping() error {
	if c == nil {
		return errors.New("nil SFTPTransferAgent")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	conn, err := c.connection()
	c.record(err)
	err = c.clearConnectionOnError(err)
	if err != nil {
		return err
	}
	if conn == nil {
		// clearConnectionOnError connected again, so get the new connection
		if conn, err = c.reconnected(); err != nil {
			return err
		}
	}

	_, err = conn.ReadDir(".")
	c.record(err)
	err = c.clearConnectionOnError(err)
	if err != nil {
		return fmt.Errorf("sftp: ping %w", err)
	}
	return nil
}

func (c *client) record(err error) {
	if c == nil {
		return
	}
	if err != nil {
		sftpAgentUp.With("hostname", c.cfg.Hostname).Set(0)
	} else {
		sftpAgentUp.With("hostname", c.cfg.Hostname).Set(1)
	}
}

// Close closes the connection and all old connections that open Reader files still use.
// The client stays usable: the next call connects again.
func (c *client) Close() error {
	if c == nil {
		return nil
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	c.generation++
	if c.dialCancel != nil {
		c.dialCancel()
	}
	c.closeAllLocked()
	return nil
}

// Delete removes path. If the file does not exist, Delete returns nil.
func (c *client) Delete(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	conn, err := c.connection()
	err = c.clearConnectionOnError(err)
	if err != nil {
		return err
	}

	info, err := conn.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // file doesn't exist
		}

		// The error is something else related to STAT so return that
		err = c.clearFailedCall(err)
		return fmt.Errorf("sftp: delete stat: %w", err)
	}

	if info != nil {
		err := conn.Remove(path)
		err = c.clearFailedCall(err)
		if err != nil {
			return fmt.Errorf("sftp: delete: %w", err)
		}
	}

	return nil // not found
}

// UploadFile creates a file containing the provided contents at the specified path
//
// The File's contents will always be closed
func (c *client) UploadFile(path string, contents io.ReadCloser) error {
	defer contents.Close()

	c.mu.Lock()
	defer c.mu.Unlock()

	conn, err := c.connection()
	err = c.clearConnectionOnError(err)
	if err != nil {
		return err
	}
	if conn == nil {
		if conn, err = c.reconnected(); err != nil {
			return err
		}
	}

	// Create the directory if it doesn't exist. Remote paths always use '/'.
	// Some servers reject Stat of an existing directory and also reject Mkdir
	// of that path (the account cannot create a sibling of /). OpenFile is the
	// source of truth, so mkdir failures do not abort the upload.
	var mkdirErr error
	if !c.cfg.SkipDirectoryCreation {
		conn, mkdirErr, err = c.ensureParentDir(conn, posixpath.Dir(path))
		if err != nil {
			return err
		}
		if conn == nil {
			if conn, err = c.reconnected(); err != nil {
				return err
			}
		}
	}

	// Some servers don't allow you to open a file for reading and writing at the same time.
	// For these we follow the pkg/sftp docs to open files for writing (not reading).
	fd, err := conn.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	err = c.clearFailedCall(err)
	if err != nil {
		if mkdirErr != nil && !connectionLost(mkdirErr) {
			err = errors.Join(err, fmt.Errorf("creating parent dir %s: %w", posixpath.Dir(path), mkdirErr))
		}
		return fmt.Errorf("sftp: problem creating remote file %s: %w", path, err)
	}
	if fd == nil {
		return fmt.Errorf("sftp: nil fd opening: %s", path)
	}
	defer fd.Close()

	n, err := io.Copy(fd, contents)
	if err != nil {
		return fmt.Errorf("sftp: problem copying (n=%d) %s: %w", n, path, err)
	}

	if !c.cfg.SkipSyncAfterUpload {
		err = fd.Sync()
		err = c.clearFailedCall(err)
		if err != nil {
			// Skip sync if the remote server doesn't support it
			if !strings.Contains(err.Error(), "SSH_FX_OP_UNSUPPORTED") {
				return fmt.Errorf("sftp: problem with sync on %s: %w", path, err)
			}
		}
	}

	if !c.cfg.SkipChmodAfterUpload {
		err := fd.Chmod(0600)
		err = c.clearFailedCall(err)
		if err != nil {
			return fmt.Errorf("sftp: problem chmod %s: %w", path, err)
		}
	}

	err = fd.Close()
	err = c.clearFailedCall(err)
	if err != nil {
		return fmt.Errorf("sftp: closing %s after writing failed: %w", path, err)
	}

	return nil
}

// ensureParentDir tries to create dir. mkdirErr is the MkdirAll result and is
// advisory. err is a failed reconnect and stops the upload.
func (c *client) ensureParentDir(conn *sftp.Client, dir string) (next *sftp.Client, mkdirErr error, err error) {
	if dir == "." {
		dir = ""
	}
	if dir == "" || dir == "/" || conn == nil {
		return conn, nil, nil
	}
	exists, conn, err := c.dirExists(conn, dir)
	if err != nil {
		return conn, nil, err
	}
	if exists || conn == nil {
		return conn, nil, nil
	}

	mkdirErr = conn.MkdirAll(dir)
	conn, recErr := c.afterRemoteError(conn, mkdirErr)
	if mkdirErr != nil && c.logger != nil {
		c.logger.Info().Logf("sftp: creating parent dir %s failed: %v", dir, mkdirErr)
	}
	if recErr != nil {
		return conn, mkdirErr, recErr
	}
	return conn, mkdirErr, nil
}

func (c *client) currentClient(conn *sftp.Client) *sftp.Client {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.current != nil && c.current.client != nil {
		return c.current.client
	}
	return conn
}

func (c *client) dirExists(conn *sftp.Client, dir string) (bool, *sftp.Client, error) {
	exists, conn, err := c.statExists(conn, dir)
	if err != nil || exists {
		return exists, conn, err
	}
	if conn == nil || strings.HasSuffix(dir, "/") {
		return false, conn, nil
	}
	// Older clients Stat'd the filepath.Split parent, which keeps a trailing
	// slash. Some servers treat /outbound and /outbound/ differently.
	// pkg/sftp request servers filepath.Clean the path, so /outbound/ arrives
	// as /outbound and this retry cannot be distinguished in those tests.
	return c.statExists(conn, dir+"/")
}

func (c *client) statExists(conn *sftp.Client, dir string) (bool, *sftp.Client, error) {
	info, err := conn.Stat(dir)
	conn, recErr := c.afterRemoteError(conn, err)
	if recErr != nil {
		return false, conn, recErr
	}
	return info != nil && err == nil, conn, nil
}

// ListFiles will return the paths of files within dir. Paths are returned as locations from dir,
// so if dir is an absolute path the returned paths will be.
//
// Paths are matched in case-insensitive comparisons, but results are returned exactly as they
// appear on the server. On a case-sensitive server, listing one directory can therefore
// include files from other directories that differ only by case.
//
// Named relative directories are resolved by walking from Getwd with a glob of the form
// "[/?]<dir>/*". That generally lists nothing when Getwd is not "/". Absolute directories
// outside Getwd also return an empty list and no error; absolute directories under Getwd
// work. ListFiles("/") lists the working directory (Walk of ".", pattern "*") and prefixes
// results with "/"; it does not list the real filesystem root on a non-chroot server.
// Symlinked directories are not followed (Walk uses Lstat).
//
// ListFiles walks the entire tree under Getwd, so cost grows with the whole tree, and one
// unreadable directory anywhere under Getwd makes every ListFiles call fail.
func (c *client) ListFiles(dir string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	pattern := posixpath.Clean(strings.TrimPrefix(dir, "/"))

	conn, err := c.connection()
	if err = c.clearConnectionOnError(err); err != nil {
		return nil, err
	}
	if conn == nil {
		// clearConnectionOnError connected again, so get the new connection
		if conn, err = c.reconnected(); err != nil {
			return nil, err
		}
	}

	wd := "."
	switch {
	case dir == "/":
		pattern = "*"
	case pattern == ".":
		if dir == "" {
			pattern = "*"
		} else {
			pattern = posixpath.Join(dir, "*")
		}
	case pattern != "":
		pattern = "[/?]" + pattern + "/*"
		wd, err = conn.Getwd()
		if err != nil {
			if err = c.clearConnectionOnError(err); err != nil {
				return nil, err
			}
			// The connection was lost and replaced, so use the new connection.
			if conn, err = c.reconnected(); err != nil {
				return nil, err
			}
			if wd, err = conn.Getwd(); err != nil {
				return nil, err
			}
		}
	}

	var filenames []string
	err = c.walkNoLock(conn, wd, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}

		// Check if the server's path matches what we're searching for in a case-insensitive comparison.
		matches, err := posixpath.Match(strings.ToLower(pattern), strings.ToLower(fullPath))
		if matches && err == nil {
			// Return the path with exactly the case on the server.
			trimmedPattern := strings.TrimPrefix(strings.TrimSuffix(pattern, "*"), "[/?]")
			idx := strings.Index(strings.ToLower(fullPath), strings.ToLower(trimmedPattern))
			if idx > -1 {
				fullPath = fullPath[idx:]
				if strings.HasPrefix(dir, "/") && !strings.HasPrefix(fullPath, "/") {
					fullPath = "/" + fullPath
				}
				filenames = append(filenames, fullPath)
			} else {
				// Fallback to POSIX join so Windows clients still return '/' paths.
				filenames = append(filenames, posixpath.Join(dir, posixpath.Base(fullPath)))
			}
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("listing %s failed: %w", dir, err)
	}
	return filenames, nil
}

// Reader will open the file at path and provide a reader to access its contents.
// Callers need to close the returned Contents
//
// Callers should be aware that network errors while reading can occur since contents
// are streamed from the SFTP server.
func (c *client) Reader(path string) (*File, error) {
	f, _, err := c.openReader(path, false)
	return f, err
}

func (c *client) openReader(path string, holdOpen bool) (*File, *session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	sess, err := c.session()
	err = c.clearConnectionOnError(err)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		// clearConnectionOnError connected again, so get the new session
		if sess, err = c.reconnectedSession(); err != nil {
			return nil, nil, err
		}
	}

	fd, err := sess.client.Open(path)
	err = c.clearFailedCall(err)
	if err != nil {
		return nil, nil, fmt.Errorf("sftp: open %s: %w", path, err)
	}
	if fd == nil {
		return nil, nil, fmt.Errorf("sftp: nil fd after opening %s", path)
	}
	c.addReader(sess)
	if holdOpen {
		c.addOpen(sess)
	}
	contents := &readerFile{File: fd, c: c, s: sess}

	var fileinfo fs.FileInfo
	modTime := time.Now().In(time.UTC)
	if stat, _ := fd.Stat(); stat != nil {
		fileinfo = stat
		modTime = stat.ModTime()
	}

	c.stateMu.Lock()
	closed := c.generation != c.opGen
	c.stateMu.Unlock()
	if closed {
		// Close already tore down the SSH connection. Do not File.Close, which
		// waits for a reply on that connection, and do not connect again.
		contents.once.Do(func() {
			contents.err = errors.New("sftp: client closed")
			c.releaseReader(sess)
		})
		if holdOpen {
			c.releaseOpen(sess)
		}
		return nil, nil, errors.New("sftp: client closed")
	}

	return &File{
		Filename: fd.Name(),
		Contents: contents,
		ModTime:  modTime,
		fileinfo: fileinfo,
	}, sess, nil
}

// Open will return the contents at path and consume the entire file contents.
// WARNING: This method can use a lot of memory by consuming the entire file into memory.
//
// The copy runs after Open releases the client lock. MaxConnectionAge does not
// close the connection while that copy is in progress.
func (c *client) Open(path string) (*File, error) {
	r, sess, err := c.openReader(path, true)
	if err != nil {
		return nil, err
	}
	c.stateMu.Lock()
	gen := c.opGen
	c.stateMu.Unlock()
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		c.releaseOpen(sess)
	}
	defer release()

	// read the entire remote file
	var buf bytes.Buffer
	n, err := io.Copy(&buf, r.Contents)
	// Drop the copy hold before File.Close, so age cleanup does not wait for
	// the remote close reply.
	release()
	_ = r.Close()
	if err != nil {
		if !strings.Contains(err.Error(), sftp.ErrInternalInconsistency.Error()) {
			return nil, fmt.Errorf("sftp: read (n=%d) %s: %w", n, r.Filename, err)
		}
		return nil, fmt.Errorf("sftp: read (n=%d) on %s: %w", n, r.Filename, err)
	}

	c.stateMu.Lock()
	closed := c.generation != gen
	c.stateMu.Unlock()
	if closed {
		return nil, errors.New("sftp: client closed")
	}

	return &File{
		Filename: r.Filename,
		Contents: io.NopCloser(&buf),
		ModTime:  r.ModTime,
		fileinfo: r.fileinfo,
	}, nil
}

// Walk will traverse dir and call fs.WalkDirFunc on each entry.
//
// Follow the docs for fs.WalkDirFunc for details on traversal. Walk accepts fs.SkipDir to not process directories.
//
// fn runs while the client is locked. fn must not call other Client methods, except
// Close, because they wait for the lock. fn can close File values from Reader.
func (c *client) Walk(dir string, fn fs.WalkDirFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	conn, err := c.connection()
	if err = c.clearConnectionOnError(err); err != nil {
		return err
	}
	if conn == nil {
		// clearConnectionOnError connected again, so get the new connection
		if conn, err = c.reconnected(); err != nil {
			return err
		}
	}
	return c.walkNoLock(conn, dir, fn)
}

// walkNoLock walks dir on conn. The caller must hold c.mu.
func (c *client) walkNoLock(conn *sftp.Client, dir string, fn fs.WalkDirFunc) error {
	if conn == nil {
		return errors.New("sftp: no connection")
	}

	w := conn.Walk(dir)
	if w == nil {
		return errors.New("nil *fs.Walker")
	}

	var skippedDirs []string

	// Pass the callback to each file found
	for w.Step() {
		if err := w.Err(); err != nil {
			return err
		}

		var skip bool
		for _, sd := range skippedDirs {
			if isWithinDir(w.Path(), sd) {
				skip = true
				break
			}
		}
		if skip {
			w.SkipDir()
			continue
		}

		info := w.Stat()
		if info == nil {
			continue
		}

		err := fn(w.Path(), fs.FileInfoToDirEntry(info), w.Err())
		if err != nil {
			if err == fs.SkipDir {
				// SkipDir on a directory skips that directory. On a file it skips
				// the remaining entries of the directory containing the file.
				skipped := w.Path()
				if !info.IsDir() {
					skipped = posixpath.Dir(skipped)
				}
				skippedDirs = append(skippedDirs, skipped)

				w.SkipDir()
			} else {
				return err
			}
		}
	}
	return w.Err()
}

// isWithinDir reports whether p is dir itself or an entry below it.
// Remote paths always use forward slashes.
func isWithinDir(p, dir string) bool {
	if p == dir {
		return true
	}
	if dir == "." {
		return !strings.HasPrefix(p, "/")
	}
	return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}
