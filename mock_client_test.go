// Copyright 2022 The Moov Authors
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
	"testing"
	"testing/iotest"

	sftp "github.com/moov-io/go-sftp"

	"github.com/stretchr/testify/require"
)

func TestMockClient(t *testing.T) {
	client := sftp.NewMockClient(t)
	require.NoError(t, client.Ping())
	defer require.NoError(t, client.Close())

	_, err := client.Open("/missing.txt")
	require.Error(t, err)

	// MockClient Delete of a missing file errors. This differs from the real client.
	err = client.Delete("/missing.txt")
	require.Error(t, err)

	body := io.NopCloser(strings.NewReader("contents"))
	err = client.UploadFile("/exists.txt", body)
	require.NoError(t, err)

	client.Err = errors.New("bad error")
	err = client.UploadFile("/exists.txt", body)
	require.Error(t, err)

	// reset mock client err
	client.Err = nil

	paths, err := client.ListFiles("/")
	require.NoError(t, err)
	require.Len(t, paths, 1)
	require.Equal(t, "/exists.txt", paths[0])

	closed, err := os.Open(os.DevNull)
	require.NoError(t, err)
	require.NoError(t, client.UploadFile("/closed.txt", closed))
	require.ErrorIs(t, closed.Close(), os.ErrClosed)

	client.Err = errors.New("bad error")
	failing, err := os.Open(os.DevNull)
	require.NoError(t, err)
	require.Error(t, client.UploadFile("/failing.txt", failing))
	require.ErrorIs(t, failing.Close(), os.ErrClosed)
	client.Err = nil

	readErr := errors.New("read failed")
	err = client.UploadFile("/broken.txt", io.NopCloser(iotest.ErrReader(readErr)))
	require.ErrorIs(t, err, readErr)
	require.NoFileExists(t, filepath.Join(client.Dir(), "broken.txt"))
}

func TestMockClient_ListAndOpenFiles(t *testing.T) {
	client := sftp.NewMockClient(t)
	require.NoError(t, client.Ping())
	defer require.NoError(t, client.Close())

	require.NoError(t, client.UploadFile("/path/f1.txt", io.NopCloser(strings.NewReader("foo"))))
	require.NoError(t, client.UploadFile("/path/f2.txt", io.NopCloser(strings.NewReader("foo"))))

	foundFiles, err := client.ListFiles("/path/")
	require.NoError(t, err)
	require.Len(t, foundFiles, 2)

	for _, file := range foundFiles {
		found, err := client.Open(file)
		require.NoError(t, err)
		require.NotNil(t, found)
		// MockClient Open Filename is the base name, unlike the real client.
		require.Equal(t, filepath.Base(file), found.Filename)

		contents, err := io.ReadAll(found.Contents)
		require.NoError(t, err)
		require.Equal(t, "foo", string(contents))
		require.NoError(t, found.Close())

		// Consume the file with Reader
		found, err = client.Reader(file)
		require.NoError(t, err)
		require.NotNil(t, found)

		contents, err = io.ReadAll(found.Contents)
		require.NoError(t, err)
		require.Equal(t, "foo", string(contents))
		require.NoError(t, found.Close())
	}

	// Walk the directory and list files
	var walkedFiles []string
	err = client.Walk("/path/", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		walkedFiles = append(walkedFiles, path)
		return nil
	})
	require.NoError(t, err)
	require.Contains(t, walkedFiles, "f1.txt", "f2.txt")
}

func TestMockClient_ListFilesIncludesDirectories(t *testing.T) {
	// MockClient ListFiles includes directory entries. This differs from the real client.
	client := sftp.NewMockClient(t)
	require.NoError(t, client.UploadFile("/outbox/ppd.ach", io.NopCloser(strings.NewReader("ppd"))))
	require.NoError(t, client.UploadFile("/outbox/archive/three.txt", io.NopCloser(strings.NewReader("three"))))

	files, err := client.ListFiles("/outbox")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"/outbox/ppd.ach", "/outbox/archive"}, files)
}
