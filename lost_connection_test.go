// Copyright 2027 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

package go_sftp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moov-io/go-sftp/internal/sftptest"
	"github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
)

// loseConnection runs drop when the server gets a request with the given method.
// The request fails on the server and the client never gets the reply.
type loseConnection struct {
	sftp.Handlers

	method string
	drop   func()
}

func (l *loseConnection) lost(r *sftp.Request) error {
	if r.Method != l.method {
		return nil
	}
	l.drop()
	return errors.New("connection lost")
}

func (l *loseConnection) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if err := l.lost(r); err != nil {
		return nil, err
	}
	return l.FileGet.Fileread(r)
}

func (l *loseConnection) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if err := l.lost(r); err != nil {
		return nil, err
	}
	w, err := l.FilePut.Filewrite(r)
	if err != nil {
		return nil, err
	}
	return &loseConnectionWriter{WriterAt: w, l: l}, nil
}

func (l *loseConnection) Filecmd(r *sftp.Request) error {
	if err := l.lost(r); err != nil {
		return err
	}
	return l.FileCmd.Filecmd(r)
}

func (l *loseConnection) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if err := l.lost(r); err != nil {
		return nil, err
	}
	return l.FileList.Filelist(r)
}

// loseConnectionWriter loses the connection when the client closes the remote file.
type loseConnectionWriter struct {
	io.WriterAt

	l *loseConnection
}

func (w *loseConnectionWriter) Close() error {
	if w.l.method == "Close" {
		w.l.drop()
	}
	if c, ok := w.WriterAt.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func TestClient_LostConnectionReturnsError(t *testing.T) {
	upload := func(c *client) error {
		return c.UploadFile("/new.ach", io.NopCloser(strings.NewReader("nacha")))
	}

	cases := []struct {
		name    string
		method  string // request that loses the connection
		call    func(c *client) error
		wantErr string
	}{
		{
			name:    "delete stat",
			method:  "Stat",
			call:    func(c *client) error { return c.Delete("/payment.ach") },
			wantErr: "sftp: delete stat: connection lost",
		},
		{
			name:    "delete remove",
			method:  "Remove",
			call:    func(c *client) error { return c.Delete("/payment.ach") },
			wantErr: "sftp: delete: connection lost",
		},
		{
			name:    "upload open",
			method:  "Put",
			call:    upload,
			wantErr: "sftp: problem creating remote file /new.ach: connection lost",
		},
		{
			name:    "upload chmod",
			method:  "Setstat",
			call:    upload,
			wantErr: "sftp: problem chmod /new.ach: connection lost",
		},
		{
			name:    "upload close",
			method:  "Close",
			call:    upload,
			wantErr: "sftp: closing /new.ach after writing failed: connection lost",
		},
		{
			name:   "reader open",
			method: "Get",
			call: func(c *client) error {
				_, err := c.Reader("/payment.ach")
				return err
			},
			wantErr: "sftp: open /payment.ach: connection lost",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "payment.ach")
			require.NoError(t, os.WriteFile(file, []byte("nacha"), 0600))

			lose := &loseConnection{method: tc.method}
			srv := sftptest.StartWithHandlers(t, root, func(h sftp.Handlers) sftp.Handlers {
				lose.Handlers = h
				return sftp.Handlers{FileGet: lose, FilePut: lose, FileCmd: lose, FileList: lose}
			})
			c, _ := newAgeClient(t, srv, time.Hour, true)
			first := currentSession(t, c)
			lose.drop = func() { first.conn.Close() }

			err := tc.call(c)
			require.ErrorIs(t, err, sftp.ErrSSHFxConnectionLost)
			require.ErrorContains(t, err, tc.wantErr)
			require.FileExists(t, file)

			// The client connected again, so the next call works.
			require.Equal(t, 2, srv.Accepted())
			require.NoError(t, c.Ping())
			require.Equal(t, 2, srv.Accepted())
		})
	}
}

func TestClient_LostConnectionFailedReconnect(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "payment.ach")
	require.NoError(t, os.WriteFile(file, []byte("nacha"), 0600))

	lose := &loseConnection{method: "Remove"}
	srv := sftptest.StartWithHandlers(t, root, func(h sftp.Handlers) sftp.Handlers {
		lose.Handlers = h
		h.FileCmd = lose
		return h
	})
	c, _ := newAgeClient(t, srv, time.Hour, true)
	first := currentSession(t, c)
	newKey := newTestSigner(t)
	lose.drop = func() {
		srv.SetHostKey(newKey)
		first.conn.Close()
	}

	// The reconnect error is returned, as before.
	require.ErrorIs(t, c.Delete("/payment.ach"), ErrHostKeyMismatch)
	require.FileExists(t, file)
}
