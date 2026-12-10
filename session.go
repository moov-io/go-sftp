// Copyright 2026 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

package go_sftp

import (
	"slices"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// session is one SSH connection and the SFTP client that runs on it.
type session struct {
	conn        *ssh.Client
	client      *sftp.Client
	connectedAt time.Time

	// readers, opens, and retiredAt are guarded by client.stateMu.
	readers   int       // files from Reader that are not closed
	opens     int       // in-progress Open copies
	retiredAt time.Time // zero while the session is the current session

	closeOnce sync.Once
}

// close closes the SSH connection and then the SFTP client, so that the SFTP client
// does not wait for a server that is not responding. It is safe to call more than once.
func (s *session) close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.conn != nil {
			s.conn.Close()
		}
		if s.client != nil {
			s.client.Close()
		}
	})
}

func (c *client) timeNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// teardownLocked closes the current session immediately. The caller must hold c.stateMu.
func (c *client) teardownLocked() {
	if c.current != nil {
		c.current.close()
		c.current = nil
	}
}

// retireLocked removes the current session. If no Reader files are open on it
// and no Open is copying, it is closed now. If not, it is closed when those
// finish, or after one more MaxConnectionAge for Reader files. An Open copy
// keeps the session until the copy finishes. The caller must hold c.stateMu.
func (c *client) retireLocked(now time.Time) {
	s := c.current
	if s == nil {
		return
	}
	c.current = nil
	if s.readers <= 0 && s.opens <= 0 {
		s.close()
		return
	}
	s.retiredAt = now
	c.retired = append(c.retired, s)
}

// closeExpiredRetiredLocked closes the retired sessions that were retired more than
// one MaxConnectionAge ago. Sessions with an in-progress Open copy are skipped, so
// a Reader file on that same session also stays until the copy finishes. After the
// copy finishes, maybeCloseRetiredLocked closes the session if the extra age has
// already passed, even if a Reader file is still open. Caller-retained Reader files
// on a session with no Open copy do not skip this close. The caller must hold
// c.stateMu.
func (c *client) closeExpiredRetiredLocked(now time.Time, age time.Duration) {
	if len(c.retired) == 0 {
		return
	}
	c.retired = slices.DeleteFunc(c.retired, func(s *session) bool {
		if s.opens > 0 {
			return false
		}
		if age <= 0 || now.Sub(s.retiredAt) >= age {
			s.close()
			return true
		}
		return false
	})
}

// closeAllLocked closes the current session and all retired sessions. The caller must hold c.stateMu.
func (c *client) closeAllLocked() {
	c.teardownLocked()
	for _, s := range c.retired {
		s.close()
	}
	c.retired = nil
}

// addReader records a Reader file that is open on s.
func (c *client) addReader(s *session) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	s.readers++
}

// addOpen records an in-progress Open copy on s.
func (c *client) addOpen(s *session) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	s.opens++
}

// maybeCloseRetiredLocked closes s when it is retired and has no Open copies.
// When closeWithReaders is false, remaining Reader files keep the session.
// When closeWithReaders is true and Reader files remain, it still closes when
// the extra MaxConnectionAge has already passed, because an Open copy had been
// keeping the session past that cutoff. The caller must hold c.stateMu.
func (c *client) maybeCloseRetiredLocked(s *session, closeWithReaders bool) {
	if s.opens > 0 || s == c.current {
		return
	}
	if s.readers > 0 {
		if !closeWithReaders {
			return
		}
		age := c.cfg.maxConnectionAge()
		if age <= 0 || s.retiredAt.IsZero() || c.timeNow().Sub(s.retiredAt) < age {
			return
		}
	}
	s.close()
	c.retired = slices.DeleteFunc(c.retired, func(r *session) bool { return r == s })
}

// releaseReader records that a Reader file on s closed. When s is retired and
// has no more open Reader files and no Open copies, it is closed. Other Reader
// files on s stay open even after the extra MaxConnectionAge; Ping and a
// finished Open copy still close that session after the extra age.
func (c *client) releaseReader(s *session) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	s.readers--
	c.maybeCloseRetiredLocked(s, false)
}

// releaseOpen records that an Open copy on s finished. When s is retired and
// has no more Open copies, it is closed if there are no Reader files, or if
// the extra MaxConnectionAge has already passed.
func (c *client) releaseOpen(s *session) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	s.opens--
	c.maybeCloseRetiredLocked(s, true)
}

// readerFile is the File.Contents of a file from Reader. It records the open
// file on its session, so that a reconnect does not close the session while the
// file is open. Embedding *sftp.File keeps its methods, for example WriteTo and ReadAt.
type readerFile struct {
	*sftp.File

	c *client
	s *session

	once sync.Once
	err  error
}

// Close closes the remote file. It is safe to call more than once.
// It does not lock c.mu, so it can be called from a Walk callback.
func (f *readerFile) Close() error {
	f.once.Do(func() {
		f.err = f.File.Close()
		f.c.releaseReader(f.s)
	})
	return f.err
}
