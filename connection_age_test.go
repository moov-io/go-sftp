// Copyright 2026 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

package go_sftp

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moov-io/base/log"
	"github.com/moov-io/go-sftp/internal/sftptest"
	"github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return signer
}

// newAgeClient connects to srv with MaxConnectionAge set to age and a fake clock.
func newAgeClient(t *testing.T, srv *sftptest.Server, age time.Duration, pinned bool) (*client, *fakeClock) {
	t.Helper()

	cfg := &ClientConfig{
		Hostname:         srv.Addr,
		Username:         sftptest.Username,
		Password:         sftptest.Password,
		Timeout:          5 * time.Second,
		MaxConnections:   1,
		MaxConnectionAge: age,
	}
	if pinned {
		cfg.HostPublicKeys = []string{srv.HostPublicKey}
	}

	cl, err := NewClient(log.NewTestLogger(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cl.Close()) })

	c, ok := cl.(*client)
	require.True(t, ok)

	clock := &fakeClock{now: time.Now()}
	c.now = clock.Now
	setConnectedAt(t, c, clock.Now())

	return c, clock
}

// setConnectedAt sets the start time of the current session. It unlocks stateMu
// also when the assertion fails, so the cleanup can call Close.
func setConnectedAt(t *testing.T, c *client, at time.Time) {
	t.Helper()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	require.NotNil(t, c.current)
	c.current.connectedAt = at
}

func currentSession(t *testing.T, c *client) *session {
	t.Helper()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.current
}

func retiredCount(c *client) int {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return len(c.retired)
}

func requireSSHClosed(t *testing.T, s *session) {
	t.Helper()
	require.NotNil(t, s)
	done := make(chan struct{})
	go func() {
		s.conn.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SSH connection is still open")
	}
}

func requireSSHOpen(t *testing.T, s *session) {
	t.Helper()
	require.NotNil(t, s)
	_, _, err := s.conn.SendRequest("keepalive@openssh.com", true, nil)
	require.NoError(t, err)
}

func uploadTestFile(t *testing.T, c *client, path, body string) {
	t.Helper()
	require.NoError(t, c.UploadFile(path, io.NopCloser(strings.NewReader(body))))
}

func TestMaxConnectionAge_Config(t *testing.T) {
	require.Equal(t, DefaultMaxConnectionAge, ClientConfig{}.maxConnectionAge())
	require.Equal(t, time.Hour, DefaultMaxConnectionAge)
	require.Equal(t, time.Duration(0), ClientConfig{MaxConnectionAge: -1}.maxConnectionAge())
	require.Equal(t, time.Minute, ClientConfig{MaxConnectionAge: time.Minute}.maxConnectionAge())
}

func TestMaxConnectionAge_Disabled(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, -1, true)

	// The server key changes, but the open connection is not checked again.
	srv.SetHostKey(newTestSigner(t))
	clock.Advance(24 * time.Hour)

	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())
}

func TestMaxConnectionAge_WithinAge(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)

	clock.Advance(30 * time.Minute)
	require.NoError(t, c.Ping())
	_, err := c.ListFiles("/")
	require.NoError(t, err)
	require.Equal(t, 1, srv.Accepted())
}

func TestMaxConnectionAge_DefaultReconnects(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, 0, true)

	clock.Advance(59 * time.Minute)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())

	clock.Advance(time.Minute)
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
}

func TestMaxConnectionAge_SameKeyReconnects(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	first := currentSession(t, c)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
	require.NotSame(t, first, currentSession(t, c))
	requireSSHClosed(t, first)
	require.Zero(t, retiredCount(c))

	// The new connection gets a new age.
	clock.Advance(30 * time.Minute)
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
}

func TestMaxConnectionAge_ChangedKey(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	originalKey := newTestSigner(t)
	srv.SetHostKey(originalKey)
	c, clock := newAgeClient(t, srv, time.Hour, true)

	srv.SetHostKey(newTestSigner(t))

	// Within the age the old connection is used.
	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())

	clock.Advance(time.Hour)
	err := c.Ping()
	require.Error(t, err)
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.Contains(t, err.Error(), "no matching host keys")
	require.Equal(t, 2, srv.Accepted(), "a host key mismatch must not try again")
	require.Nil(t, currentSession(t, c))

	// The client does not go back to the old connection.
	err = c.Ping()
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	_, err = c.ListFiles("/")
	require.ErrorIs(t, err, ErrHostKeyMismatch)

	// When the server uses the pinned key again, the client connects.
	srv.SetHostKey(originalKey)
	require.NoError(t, c.Ping())
}

func TestMaxConnectionAge_Unpinned(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, false)

	srv.SetHostKey(newTestSigner(t))
	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
}

func TestConnection_GetwdFailureClosesSSH(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	first := currentSession(t, c)

	// Close only the SFTP client, so that Getwd fails.
	require.NoError(t, first.client.Close())

	require.NoError(t, c.Ping())
	require.NotSame(t, first, currentSession(t, c))
	requireSSHClosed(t, first)
}

func TestMaxConnectionAge_ReaderKeepsOldConnection(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)

	body := strings.Repeat("0123456789", 10000)
	uploadTestFile(t, c, "/one.txt", body)
	first := currentSession(t, c)

	r, err := c.Reader("/one.txt")
	require.NoError(t, err)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, body, string(got))

	require.NoError(t, r.Close())
	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)

	// A second Close is safe and does not change the count again.
	require.NoError(t, r.Close())
	require.NoError(t, r.Contents.Close())
	require.Zero(t, retiredCount(c))

	// The current connection works.
	require.NoError(t, c.Ping())
}

func TestMaxConnectionAge_ReaderOnCurrentConnection(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	first := currentSession(t, c)

	r, err := c.Reader("/one.txt")
	require.NoError(t, err)
	require.NoError(t, r.Close())

	// Closing a Reader file does not close the current connection.
	require.Same(t, first, currentSession(t, c))
	requireSSHOpen(t, first)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())
}

func TestMaxConnectionAge_UnclosedReaderClosedAfterNextAge(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	first := currentSession(t, c)

	r, err := c.Reader("/one.txt")
	require.NoError(t, err)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)

	_, err = io.ReadAll(r)
	require.Error(t, err)
	_ = r.Close()
}

type stallGet struct {
	inner   sftp.FileReader
	path    string
	started chan struct{}
	release <-chan struct{}
	start   *sync.Once
}

func (s stallGet) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	ra, err := s.inner.Fileread(r)
	if err != nil {
		return nil, err
	}
	if s.path != "" && r.Filepath != s.path {
		return ra, nil
	}
	return &stallReaderAt{ReaderAt: ra, started: s.started, release: s.release, once: s.start}, nil
}

type stallReaderAt struct {
	io.ReaderAt
	started chan struct{}
	release <-chan struct{}
	once    *sync.Once
}

func (s *stallReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return s.ReaderAt.ReadAt(p, off)
}

func newStallGet(inner sftp.FileReader, path string, started chan struct{}, release <-chan struct{}) stallGet {
	return stallGet{inner: inner, path: path, started: started, release: release, start: &sync.Once{}}
}

func TestMaxConnectionAge_OpenCopySurvivesTwoAges(t *testing.T) {
	inner := sftp.InMemHandler()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	handlers := inner
	handlers.FileGet = newStallGet(inner.FileGet, "/one.txt", started, release)

	srv := sftptest.StartHandlers(t, handlers)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "hello")
	first := currentSession(t, c)

	type openResult struct {
		f   *File
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		f, err := c.Open("/one.txt")
		done <- openResult{f, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Open did not start reading")
	}

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	releaseOnce.Do(func() { close(release) })
	res := <-done
	require.NoError(t, res.err)
	got, err := io.ReadAll(res.f)
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))

	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)
}

func TestMaxConnectionAge_OpenFinishClosesExpiredRetiredWithReader(t *testing.T) {
	inner := sftp.InMemHandler()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	handlers := inner
	handlers.FileGet = newStallGet(inner.FileGet, "/one.txt", started, release)

	srv := sftptest.StartHandlers(t, handlers)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "hello")
	uploadTestFile(t, c, "/two.txt", "two")
	first := currentSession(t, c)

	r, err := c.Reader("/two.txt")
	require.NoError(t, err)

	type openResult struct {
		f   *File
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		f, err := c.Open("/one.txt")
		done <- openResult{f, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Open did not start reading")
	}

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	releaseOnce.Do(func() { close(release) })
	res := <-done
	require.NoError(t, res.err)
	got, err := io.ReadAll(res.f)
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))

	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)

	_, err = io.ReadAll(r)
	require.Error(t, err)
	_ = r.Close()
}

func TestMaxConnectionAge_OpenFinishKeepsReaderDuringGrace(t *testing.T) {
	inner := sftp.InMemHandler()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	handlers := inner
	handlers.FileGet = newStallGet(inner.FileGet, "/one.txt", started, release)

	srv := sftptest.StartHandlers(t, handlers)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "hello")
	uploadTestFile(t, c, "/two.txt", "two")
	first := currentSession(t, c)

	r, err := c.Reader("/two.txt")
	require.NoError(t, err)

	type openResult struct {
		f   *File
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		f, err := c.Open("/one.txt")
		done <- openResult{f, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Open did not start reading")
	}

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	releaseOnce.Do(func() { close(release) })
	res := <-done
	require.NoError(t, res.err)
	require.NoError(t, res.f.Close())

	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "two", string(got))
	require.NoError(t, r.Close())
	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)
}

func TestMaxConnectionAge_ReleaseReaderKeepsSiblingAfterExtraAge(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	uploadTestFile(t, c, "/two.txt", "two")
	first := currentSession(t, c)

	r1, err := c.Reader("/one.txt")
	require.NoError(t, err)
	r2, err := c.Reader("/two.txt")
	require.NoError(t, err)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	clock.Advance(time.Hour)
	require.NoError(t, r1.Close())
	require.Equal(t, 1, retiredCount(c))
	requireSSHOpen(t, first)

	got, err := io.ReadAll(r2)
	require.NoError(t, err)
	require.Equal(t, "two", string(got))
	require.NoError(t, r2.Close())
	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)
}

type stallList struct {
	inner   sftp.FileLister
	arm     *atomic.Bool
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *stallList) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if s.arm.Load() && r.Method == "Stat" {
		s.once.Do(func() { close(s.started) })
		<-s.release
	}
	return s.inner.Filelist(r)
}

func TestOpenReader_CloseDuringStatReturnsError(t *testing.T) {
	inner := sftp.InMemHandler()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	arm := &atomic.Bool{}
	handlers := inner
	handlers.FileList = &stallList{inner: inner.FileList, arm: arm, started: started, release: release}

	srv := sftptest.StartHandlers(t, handlers)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "hello")
	arm.Store(true)

	type readerResult struct {
		f   *File
		err error
	}
	done := make(chan readerResult, 1)
	go func() {
		f, err := c.Reader("/one.txt")
		done <- readerResult{f, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Reader did not start Stat")
	}

	require.NoError(t, c.Close())
	releaseOnce.Do(func() { close(release) })

	res := <-done
	require.Error(t, res.err)
	require.Contains(t, res.err.Error(), "client closed")
	require.Nil(t, res.f)
	require.Equal(t, 1, srv.Accepted(), "no new connection after Close")
}

func TestMaxConnectionAge_RetiredClosedAfterFailedReconnect(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	first := currentSession(t, c)

	r, err := c.Reader("/one.txt")
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	srv.SetHostKey(newTestSigner(t))
	clock.Advance(time.Hour)
	require.ErrorIs(t, c.Ping(), ErrHostKeyMismatch)
	require.Equal(t, 1, retiredCount(c))

	// There is no current connection, but the retired one still closes on time.
	clock.Advance(time.Hour)
	require.ErrorIs(t, c.Ping(), ErrHostKeyMismatch)
	require.Zero(t, retiredCount(c))
	requireSSHClosed(t, first)
}

func TestMaxConnectionAge_CloseClosesRetired(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	first := currentSession(t, c)

	r, err := c.Reader("/one.txt")
	require.NoError(t, err)

	clock.Advance(time.Hour)
	require.NoError(t, c.Ping())
	second := currentSession(t, c)
	require.Equal(t, 1, retiredCount(c))

	require.NoError(t, c.Close())
	require.Zero(t, retiredCount(c))
	require.Nil(t, currentSession(t, c))
	requireSSHClosed(t, first)
	requireSSHClosed(t, second)

	// Closing the Reader file after Close is safe.
	_ = r.Close()
	require.Zero(t, retiredCount(c))

	// The client connects again after Close.
	require.NoError(t, c.Ping())
}

func TestClose_Concurrent(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Nanosecond, true)
	c.now = nil // use the real clock, so that each call connects again

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_ = c.Ping()
				_, _ = c.ListFiles("/")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			_ = c.Close()
		}
	}()
	wg.Wait()

	require.NoError(t, c.Close())
	require.Zero(t, retiredCount(c))
	require.Nil(t, currentSession(t, c))
	require.NoError(t, c.Ping())
}

func TestErrHostKeyMismatch(t *testing.T) {
	cb, err := NewMultiKeyCallback([]string{string(ssh.MarshalAuthorizedKey(newTestSigner(t).PublicKey()))})
	require.NoError(t, err)
	err = cb("", nil, newTestSigner(t).PublicKey())
	require.True(t, errors.Is(err, ErrHostKeyMismatch))
}

// freezeProxy forwards TCP to target until freeze is called. After that it
// reads and drops the bytes, so the server seems to not respond.
type freezeProxy struct {
	addr    string
	frozen  atomic.Bool
	dropped chan struct{} // closed when the proxy first drops client bytes
	once    sync.Once
}

func newFreezeProxy(t *testing.T, target string) *freezeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &freezeProxy{addr: ln.Addr().String(), dropped: make(chan struct{})}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			t.Cleanup(func() { in.Close(); out.Close() })
			go func() { // server to client
				buf := make([]byte, 32*1024)
				for {
					n, err := out.Read(buf)
					if n > 0 && !p.frozen.Load() {
						in.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}()
			go func() { // client to server
				buf := make([]byte, 32*1024)
				for {
					n, err := in.Read(buf)
					if n > 0 {
						if p.frozen.Load() {
							p.once.Do(func() { close(p.dropped) })
						} else {
							out.Write(buf[:n])
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}

func TestClose_StopsCallWaitingOnUnresponsiveServer(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	proxy := newFreezeProxy(t, srv.Addr)

	cl, err := NewClient(log.NewTestLogger(), &ClientConfig{
		Hostname:       proxy.addr,
		Username:       sftptest.Username,
		Password:       sftptest.Password,
		Timeout:        5 * time.Second,
		MaxConnections: 1,
		HostPublicKeys: []string{srv.HostPublicKey},
	})
	require.NoError(t, err)

	proxy.frozen.Store(true)

	done := make(chan error, 1)
	go func() { done <- cl.Ping() }() // blocks in the connection check

	select {
	case <-proxy.dropped: // the check wrote a request that the proxy dropped
	case <-time.After(5 * time.Second):
		t.Fatal("the connection check did not send a request")
	}

	closed := make(chan error, 1)
	go func() { closed <- cl.Close() }()

	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for a call that does not get a response")
	}
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("call is still blocked after Close")
	}
}

var errStopWalk = errors.New("stop the walk")

func TestClose_InsideWalkCallback(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/one.txt", "one")
	uploadTestFile(t, c, "/two.txt", "two")

	// A Reader file from before the age passes is closed in a callback.
	r, err := c.Reader("/one.txt")
	require.NoError(t, err)
	clock.Advance(time.Hour)
	require.NoError(t, c.Ping()) // retires the first connection
	require.Equal(t, 1, retiredCount(c))

	var called int
	err = c.Walk("/", func(p string, d fs.DirEntry, err error) error {
		called++
		require.NoError(t, r.Close())
		require.NoError(t, c.Close())
		return errStopWalk
	})
	require.ErrorIs(t, err, errStopWalk)
	require.Positive(t, called)
	require.Zero(t, retiredCount(c))
}

func TestListFiles_AfterAgeReconnectKeepsWorking(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, clock := newAgeClient(t, srv, time.Hour, true)
	uploadTestFile(t, c, "/outbox/one.txt", "one")

	clock.Advance(time.Hour)
	files, err := c.ListFiles("/outbox")
	require.NoError(t, err)
	require.Equal(t, []string{"/outbox/one.txt"}, files)
	require.Equal(t, 2, srv.Accepted())
}

func TestTimeout_LimitsSFTPSetup(t *testing.T) {
	srv := sftptest.StartNoSFTP(t)

	start := time.Now()
	cl, err := NewClient(log.NewTestLogger(), &ClientConfig{
		Hostname:       srv.Addr,
		Username:       sftptest.Username,
		Password:       sftptest.Password,
		Timeout:        300 * time.Millisecond,
		MaxConnections: 1,
		HostPublicKeys: []string{srv.HostPublicKey},
	})
	require.ErrorIs(t, err, errConnectTimeout)
	require.NotNil(t, cl)
	require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
	require.Less(t, time.Since(start), 5*time.Second)
	require.NoError(t, cl.Close())
}

func TestTimeout_LimitsSSHHandshake(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	proxy := newFreezeProxy(t, srv.Addr)
	proxy.frozen.Store(true) // accepts TCP, never answers the handshake

	type result struct {
		cl  Client
		err error
	}
	start := time.Now()
	res := make(chan result, 1)
	go func() {
		cl, err := NewClient(log.NewTestLogger(), &ClientConfig{
			Hostname:       proxy.addr,
			Username:       sftptest.Username,
			Password:       sftptest.Password,
			Timeout:        300 * time.Millisecond,
			MaxConnections: 1,
			HostPublicKeys: []string{srv.HostPublicKey},
		})
		res <- result{cl, err}
	}()

	select {
	case r := <-res:
		require.Error(t, r.err)
		require.NotNil(t, r.cl)
		require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
		require.NoError(t, r.cl.Close())
	case <-time.After(15 * time.Second):
		t.Fatal("the handshake did not stop at Timeout")
	}
}

func TestClose_StopsConnectWithoutTimeout(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	proxy := newFreezeProxy(t, srv.Addr)

	cl, err := NewClient(log.NewTestLogger(), &ClientConfig{
		Hostname:         proxy.addr,
		Username:         sftptest.Username,
		Password:         sftptest.Password,
		MaxConnections:   1, // no Timeout, so the handshake has no time limit
		MaxConnectionAge: time.Hour,
		HostPublicKeys:   []string{srv.HostPublicKey},
	})
	require.NoError(t, err)
	c := cl.(*client)
	clock := &fakeClock{now: time.Now()}
	c.now = clock.Now
	setConnectedAt(t, c, clock.Now())

	// The next call connects again, but the server does not answer.
	proxy.frozen.Store(true)
	clock.Advance(time.Hour)

	done := make(chan error, 1)
	go func() { done <- cl.Ping() }()

	select {
	case <-proxy.dropped: // the handshake started and the proxy dropped the bytes
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not start to connect")
	}

	closed := make(chan error, 1)
	go func() { closed <- cl.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the call is still waiting for the handshake after Close")
	}
}

func TestClearConnectionOnError_NoReconnectAfterClose(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)

	// A call got its connection, and then Close ran.
	require.NoError(t, c.Ping())
	require.NoError(t, c.Close())

	lost := fmt.Errorf("read: %w", sftp.ErrSSHFxConnectionLost)
	err := c.clearConnectionOnError(lost)
	require.ErrorIs(t, err, sftp.ErrSSHFxConnectionLost)
	require.Nil(t, currentSession(t, c))
	require.Equal(t, 1, srv.Accepted())

	// The next call connects again.
	require.NoError(t, c.Ping())
	require.Equal(t, 2, srv.Accepted())
}

func TestConnectionLost_StatusErrorNotSentinel(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "wrapped connection lost sentinel", err: fmt.Errorf("read: %w", sftp.ErrSSHFxConnectionLost), want: true},
		{name: "failure sentinel", err: sftp.ErrSSHFxFailure, want: true},
		{name: "wire status failure", err: &sftp.StatusError{Code: uint32(sftp.ErrSSHFxFailure)}, want: false},
		{name: "wire status permission denied", err: &sftp.StatusError{Code: uint32(sftp.ErrSSHFxPermissionDenied)}, want: false},
		{name: "not exist", err: fs.ErrNotExist, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, connectionLost(tc.err))
		})
	}
}

func TestAfterRemoteError_ReconnectsAndContinues(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())

	c.mu.Lock()
	defer c.mu.Unlock()
	conn := currentSession(t, c).client
	lost := fmt.Errorf("stat: %w", sftp.ErrSSHFxConnectionLost)
	next, err := c.afterRemoteError(conn, lost)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, 2, srv.Accepted())
}

func TestAfterRemoteError_FailedReconnectStops(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	require.NoError(t, c.Ping())
	require.Equal(t, 1, srv.Accepted())

	srv.SetHostKey(newTestSigner(t))

	c.mu.Lock()
	defer c.mu.Unlock()
	conn := currentSession(t, c).client
	lost := fmt.Errorf("stat: %w", sftp.ErrSSHFxConnectionLost)
	next, err := c.afterRemoteError(conn, lost)
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.Nil(t, next)
}

func TestAfterRemoteError_OrdinaryErrorContinues(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)
	require.NoError(t, c.Ping())

	c.mu.Lock()
	defer c.mu.Unlock()
	conn := currentSession(t, c).client
	next, err := c.afterRemoteError(conn, sftp.ErrSSHFxPermissionDenied)
	require.NoError(t, err)
	require.Equal(t, conn, next)
	require.Equal(t, 1, srv.Accepted())
}

func TestSessionAt_StaleGeneration(t *testing.T) {
	srv := sftptest.StartInMemory(t)
	c, _ := newAgeClient(t, srv, time.Hour, true)

	c.stateMu.Lock()
	gen := c.generation
	c.stateMu.Unlock()

	require.NoError(t, c.Close()) // Close ran after the call got its connection

	_, err := c.sessionAt(&gen)
	require.Error(t, err)
	require.Contains(t, err.Error(), "client closed")
	require.Equal(t, 1, srv.Accepted(), "no new connection after Close")
}

func TestClient_PinnedKeyTypeOnServerWithRSAHostKey(t *testing.T) {
	rsaSigner, err := ssh.NewSignerFromKey(mustRSAKey(t))
	require.NoError(t, err)
	srv := sftptest.StartInMemoryExtraHostKeys(t, rsaSigner)

	ed := srv.HostPublicKey
	rs := string(ssh.MarshalAuthorizedKey(rsaSigner.PublicKey()))
	require.True(t, strings.HasPrefix(ed, ssh.KeyAlgoED25519))

	connect := func(t *testing.T, keys ...string) error {
		t.Helper()
		c, err := NewClient(log.NewTestLogger(), &ClientConfig{
			Hostname:       srv.Addr,
			Username:       sftptest.Username,
			Password:       sftptest.Password,
			MaxConnections: 1,
			HostPublicKeys: keys,
		})
		if c != nil {
			defer c.Close()
		}
		if err != nil {
			return err
		}
		return c.Ping()
	}

	require.NoError(t, connect(t, ed), "pin only the ed25519 host key")
	require.NoError(t, connect(t, rs), "pin only the rsa host key")
	require.NoError(t, connect(t, ed, rs), "pin both host keys")

	other := string(ssh.MarshalAuthorizedKey(newTestSigner(t).PublicKey()))
	err = connect(t, other)
	require.ErrorIs(t, err, ErrHostKeyMismatch, "a different ed25519 key must not match")
}

func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

func TestClient_PinnedKeyTypeNotOnServer(t *testing.T) {
	srv := sftptest.StartInMemory(t) // ed25519 only
	ecdsaKey := "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBEQFGqHGgr0e0jyq2ojt1TJgsFdLrn9w6iYXn1oWvuiOQgVAUL/6vrwQQ7ncbqM7/ZOaonx3C2Kr2IZHIXRmVXc="

	c, err := NewClient(log.NewTestLogger(), &ClientConfig{
		Hostname:       srv.Addr,
		Username:       sftptest.Username,
		Password:       sftptest.Password,
		MaxConnections: 1,
		HostPublicKeys: []string{ecdsaKey},
	})
	if c != nil {
		defer c.Close()
	}
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.Equal(t, 1, srv.Accepted(), "a host key error is not retried")
}

func TestHostKeyAlgorithms(t *testing.T) {
	m, err := newMultiKeyCallback([]string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPZ3WQItO2r2wfGrjedz9LGwlLFgIUM6GbIpBKvaxiSz",
	})
	require.NoError(t, err)
	require.Equal(t, []string{ssh.KeyAlgoED25519}, m.hostKeyAlgorithms())
}
