// Copyright 2026 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

package sftptest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	Username = "demo"
	Password = "password"
)

// Server is an in-process SSH+SFTP server listening on 127.0.0.1.
type Server struct {
	Addr          string
	HostPublicKey string
	Root          string

	signer   atomic.Pointer[ssh.Signer]
	accepted atomic.Int64
}

// SetHostKey changes the host key for new connections. Connections that are
// open keep the old key, as a real SSH server does after a key change.
// It also updates HostPublicKey, so do not call it while another goroutine reads HostPublicKey.
func (s *Server) SetHostKey(signer ssh.Signer) {
	s.signer.Store(&signer)
	s.HostPublicKey = string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
}

// Accepted returns the number of TCP connections that the server accepted and served.
func (s *Server) Accepted() int {
	return int(s.accepted.Load())
}

func (s *Server) hostSigner() ssh.Signer {
	if p := s.signer.Load(); p != nil {
		return *p
	}
	return nil
}

type serveOpts struct {
	handlers  sftp.Handlers
	workDir   string
	clientPub ssh.PublicKey
	ready     *atomic.Bool
	signer    ssh.Signer
	listener  net.Listener
	noSFTP    bool

	extraHostKeys []ssh.Signer
}

// Start serves the OS directory at root as a chrooted SFTP filesystem.
// Remote path / maps to root. The host filesystem's case rules apply, so
// Windows CI exercises a case-insensitive server.
func Start(t testing.TB, root string) *Server {
	t.Helper()
	return StartWithHandlers(t, root, nil)
}

// StartWithHandlers is Start plus an optional wrap of the OS-root handlers.
// wrap runs after the jail is built, so tests can intercept Stat or Mkdir
// while OpenFile still writes into root.
func StartWithHandlers(t testing.TB, root string, wrap func(sftp.Handlers) sftp.Handlers) *Server {
	t.Helper()

	fs, err := os.OpenRoot(root)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	t.Cleanup(func() { _ = fs.Close() })

	h := &osRoot{root: fs}
	handlers := sftp.Handlers{
		FileGet:  h,
		FilePut:  h,
		FileCmd:  h,
		FileList: h,
	}
	if wrap != nil {
		handlers = wrap(handlers)
	}
	srv := serve(t, serveOpts{handlers: handlers})
	srv.Root = root
	return srv
}

// StartInMemory serves an empty in-memory filesystem. Paths are
// case-sensitive on every OS, including Windows.
func StartInMemory(t testing.TB) *Server {
	t.Helper()
	return serve(t, serveOpts{handlers: sftp.InMemHandler()})
}

// StartInMemoryExtraHostKeys is StartInMemory, and the server also has the host
// keys in extra. The server selects the host key from the algorithms that the
// client offers.
func StartInMemoryExtraHostKeys(t testing.TB, extra ...ssh.Signer) *Server {
	t.Helper()
	return serve(t, serveOpts{handlers: sftp.InMemHandler(), extraHostKeys: extra})
}

// StartHandlers serves custom SFTP request handlers.
func StartHandlers(t testing.TB, handlers sftp.Handlers) *Server {
	t.Helper()
	return serve(t, serveOpts{handlers: handlers})
}

// StartNoSFTP completes the SSH handshake and then does not serve SFTP, so
// client setup after the handshake waits until Timeout or Close.
func StartNoSFTP(t testing.TB) *Server {
	t.Helper()
	return serve(t, serveOpts{noSFTP: true})
}

// StartWorkDir serves workDir with pkg/sftp.NewServer so Getwd is workDir,
// not "/". Named relative ListFiles is empty on that layout.
func StartWorkDir(t testing.TB, workDir string) *Server {
	t.Helper()
	srv := serve(t, serveOpts{workDir: workDir})
	srv.Root = workDir
	return srv
}

// StartWorkDirAuth is StartWorkDir plus public-key authentication for clientPub.
func StartWorkDirAuth(t testing.TB, workDir string, clientPub ssh.PublicKey) *Server {
	t.Helper()
	srv := serve(t, serveOpts{workDir: workDir, clientPub: clientPub})
	srv.Root = workDir
	return srv
}

// ServeWorkDir serves workDir on an existing listener. If ready is non-nil,
// connections are closed until ready is true.
func ServeWorkDir(t testing.TB, ln net.Listener, signer ssh.Signer, workDir string, clientPub ssh.PublicKey, ready *atomic.Bool) *Server {
	t.Helper()
	srv := serve(t, serveOpts{
		workDir:   workDir,
		clientPub: clientPub,
		ready:     ready,
		signer:    signer,
		listener:  ln,
	})
	srv.Root = workDir
	return srv
}

func serve(t testing.TB, opts serveOpts) *Server {
	t.Helper()

	signer := opts.signer
	if signer == nil {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate host key: %v", err)
		}
		signer, err = ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatalf("host key signer: %v", err)
		}
	}

	newConfig := func(hostKey ssh.Signer) *ssh.ServerConfig {
		config := &ssh.ServerConfig{
			PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
				if c.User() == Username && subtle.ConstantTimeCompare(pass, []byte(Password)) == 1 {
					return nil, nil
				}
				return nil, fmt.Errorf("rejected")
			},
		}
		if opts.clientPub != nil {
			want := opts.clientPub.Marshal()
			config.PublicKeyCallback = func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if c.User() == Username && subtle.ConstantTimeCompare(key.Marshal(), want) == 1 {
					return nil, nil
				}
				return nil, fmt.Errorf("unknown public key")
			}
		}
		config.AddHostKey(hostKey)
		for _, extra := range opts.extraHostKeys {
			config.AddHostKey(extra)
		}
		return config
	}

	ln := opts.listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
	}

	var mu sync.Mutex
	var closed bool
	var conns []net.Conn
	done := make(chan struct{})

	srv := &Server{
		Addr: ln.Addr().String(),
	}
	srv.SetHostKey(signer)

	t.Cleanup(func() {
		mu.Lock()
		closed = true
		mu.Unlock()
		ln.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})

	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if opts.ready != nil && !opts.ready.Load() {
				conn.Close()
				continue
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				conn.Close()
				return
			}
			conns = append(conns, conn)
			mu.Unlock()
			srv.accepted.Add(1)
			go handleSSH(conn, newConfig(srv.hostSigner()), opts)
		}
	}()

	return srv
}

func handleSSH(nConn net.Conn, config *ssh.ServerConfig, opts serveOpts) {
	defer nConn.Close()

	sconn, chans, reqs, err := ssh.NewServerConn(nConn, config)
	if err != nil {
		return
	}
	defer sconn.Close()

	go ssh.DiscardRequests(reqs)

	if opts.noSFTP {
		_ = sconn.Wait()
		return
	}

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		channel, requests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go serveSFTP(channel, requests, opts.handlers, opts.workDir)
	}
}

func serveSFTP(channel ssh.Channel, requests <-chan *ssh.Request, handlers sftp.Handlers, workDir string) {
	defer channel.Close()

	for req := range requests {
		ok := req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp"
		_ = req.Reply(ok, nil)
		if !ok {
			continue
		}
		if workDir != "" {
			server, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(workDir))
			if err != nil {
				return
			}
			_ = server.Serve()
			_ = server.Close()
			return
		}
		server := sftp.NewRequestServer(channel, handlers)
		_ = server.Serve()
		_ = server.Close()
		return
	}
}
