// Copyright 2026 The Moov Authors
// Use of this source code is governed by an Apache License
// license that can be found in the LICENSE file.

package go_sftp_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/moov-io/go-sftp/internal/sftptest"
	pkgsftp "github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
)

var (
	_ pkgsftp.FileLister         = parentDirFaults{}
	_ pkgsftp.FileCmder          = parentDirFaults{}
	_ pkgsftp.LstatFileLister    = parentDirFaults{}
	_ pkgsftp.RealPathFileLister = parentDirFaults{}
)

// parentDirFaults makes Stat/Lstat of dir look like a miss and Mkdir of dir
// return permission denied, while OpenFile still writes into the OS jail.
// That is the production failure: an existing bank directory that the account
// cannot mkdir at the filesystem root.
type parentDirFaults struct {
	list     pkgsftp.FileLister
	cmd      pkgsftp.FileCmder
	dir      string
	statErr  error
	mkdirErr error
}

func (p parentDirFaults) match(path string) bool {
	return path == p.dir || path == p.dir+"/"
}

func (p parentDirFaults) Filelist(r *pkgsftp.Request) (pkgsftp.ListerAt, error) {
	if (r.Method == "Stat" || r.Method == "Lstat") && p.match(r.Filepath) {
		return nil, p.statErr
	}
	return p.list.Filelist(r)
}

func (p parentDirFaults) Lstat(r *pkgsftp.Request) (pkgsftp.ListerAt, error) {
	if p.match(r.Filepath) {
		return nil, p.statErr
	}
	if l, ok := p.list.(pkgsftp.LstatFileLister); ok {
		return l.Lstat(r)
	}
	return p.list.Filelist(r)
}

func (p parentDirFaults) RealPath(path string) (string, error) {
	if rp, ok := p.list.(pkgsftp.RealPathFileLister); ok {
		return rp.RealPath(path)
	}
	if path == "" || path == "." {
		return "/", nil
	}
	return path, nil
}

func (p parentDirFaults) Filecmd(r *pkgsftp.Request) error {
	if r.Method == "Mkdir" && p.match(r.Filepath) {
		return p.mkdirErr
	}
	return p.cmd.Filecmd(r)
}

func startParentDirFaultServer(t *testing.T, dir string, statErr, mkdirErr error, createDir bool) *sftptest.Server {
	t.Helper()

	root := t.TempDir()
	if createDir {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(dir, "/"))), 0o755))
	}

	return sftptest.StartWithHandlers(t, root, func(h pkgsftp.Handlers) pkgsftp.Handlers {
		faults := parentDirFaults{
			list:     h.FileList,
			cmd:      h.FileCmd,
			dir:      dir,
			statErr:  statErr,
			mkdirErr: mkdirErr,
		}
		h.FileList = faults
		h.FileCmd = faults
		return h
	})
}

func TestClient_UploadFile_parentDirLookupFails(t *testing.T) {
	cases := []struct {
		name       string
		dir        string
		statErr    error
		mkdirErr   error
		createDir  bool
		wantErr    string
		wantOnDisk bool
	}{
		{
			name:       "stat not exist and mkdir permission denied",
			dir:        "/outbound",
			statErr:    os.ErrNotExist,
			mkdirErr:   pkgsftp.ErrSSHFxPermissionDenied,
			createDir:  true,
			wantOnDisk: true,
		},
		{
			name:       "stat permission denied and mkdir permission denied",
			dir:        "/outbound",
			statErr:    pkgsftp.ErrSSHFxPermissionDenied,
			mkdirErr:   pkgsftp.ErrSSHFxPermissionDenied,
			createDir:  true,
			wantOnDisk: true,
		},
		{
			name:       "stat SSH_FX_FAILURE and mkdir permission denied",
			dir:        "/outbound",
			statErr:    pkgsftp.ErrSSHFxFailure,
			mkdirErr:   pkgsftp.ErrSSHFxPermissionDenied,
			createDir:  true,
			wantOnDisk: true,
		},
		{
			name:      "mkdir denied when parent is missing",
			dir:       "/missing",
			statErr:   os.ErrNotExist,
			mkdirErr:  pkgsftp.ErrSSHFxPermissionDenied,
			createDir: false,
			wantErr:   "sftp: problem creating remote file /missing/file.ach",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startParentDirFaultServer(t, tc.dir, tc.statErr, tc.mkdirErr, tc.createDir)
			client := newClientFromServer(t, srv)

			path := tc.dir + "/file.ach"
			err := client.UploadFile(path, io.NopCloser(strings.NewReader("nacha")))
			disk := filepath.Join(srv.Root, filepath.FromSlash(strings.TrimPrefix(tc.dir, "/")), "file.ach")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				if !tc.createDir {
					require.ErrorContains(t, err, "creating parent dir "+tc.dir)
					require.ErrorIs(t, err, fs.ErrPermission)
					require.ErrorIs(t, err, fs.ErrNotExist)
				}
				require.NoFileExists(t, disk)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(disk)
			require.NoError(t, err)
			require.Equal(t, "nacha", string(got))
			require.True(t, tc.wantOnDisk)
		})
	}
}

type openWrites struct {
	pkgsftp.FileWriter
	pkgsftp.FileCmder

	setstatErr error
	open       atomic.Int32
}

func (o *openWrites) Filewrite(r *pkgsftp.Request) (io.WriterAt, error) {
	w, err := o.FileWriter.Filewrite(r)
	if err != nil {
		return nil, err
	}
	o.open.Add(1)
	return &trackedWriter{WriterAt: w, open: &o.open}, nil
}

func (o *openWrites) Filecmd(r *pkgsftp.Request) error {
	if r.Method == "Setstat" && o.setstatErr != nil {
		return o.setstatErr
	}
	return o.FileCmder.Filecmd(r)
}

type trackedWriter struct {
	io.WriterAt

	open *atomic.Int32
}

func (w *trackedWriter) Close() error {
	w.open.Add(-1)
	if c, ok := w.WriterAt.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func TestClient_UploadFile_closesRemoteFile(t *testing.T) {
	cases := []struct {
		name       string
		contents   io.Reader
		setstatErr error
		wantErr    string
	}{
		{
			name:     "upload succeeds",
			contents: strings.NewReader("nacha"),
		},
		{
			name:     "copy fails",
			contents: iotest.ErrReader(errors.New("read failed")),
			wantErr:  "sftp: problem copying",
		},
		{
			name:       "chmod fails",
			contents:   strings.NewReader("nacha"),
			setstatErr: pkgsftp.ErrSSHFxPermissionDenied,
			wantErr:    "sftp: problem chmod",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writes := &openWrites{setstatErr: tc.setstatErr}
			srv := sftptest.StartWithHandlers(t, t.TempDir(), func(h pkgsftp.Handlers) pkgsftp.Handlers {
				writes.FileWriter = h.FilePut
				writes.FileCmder = h.FileCmd
				h.FilePut = writes
				h.FileCmd = writes
				return h
			})
			client := newClientFromServer(t, srv)

			err := client.UploadFile("/file.ach", io.NopCloser(tc.contents))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Zero(t, writes.open.Load())
		})
	}
}
