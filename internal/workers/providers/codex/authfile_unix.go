//go:build unix

package codex

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// readAccountAuth reads dir/auth.json without following symlinks. A missing
// file reports false and no error.
func readAccountAuth(dir string) ([]byte, bool, error) {
	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, fmt.Errorf("open the account directory: %w", err)
	}
	defer unix.Close(dirfd)
	return readAuthAt(dirfd)
}

// readAuthAt opens auth.json relative to the pinned directory with
// O_NOFOLLOW, requires the opened file to be regular and reads at most
// maxAuthBytes from it.
func readAuthAt(dirfd int) ([]byte, bool, error) {
	fd, err := unix.Openat(dirfd, authFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open auth.json without following symlinks: %w", err)
	}
	f := os.NewFile(uintptr(fd), authFile)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, errors.New("auth.json is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxAuthBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxAuthBytes {
		return nil, false, fmt.Errorf("auth.json is over %d bytes", maxAuthBytes)
	}
	return data, true, nil
}

// replaceAccountAuth atomically replaces dir/auth.json with data (a 0600
// temporary file renamed in the same directory) if the current file still
// equals seed, or is still missing when seeded is false.
func replaceAccountAuth(dir string, seed []byte, seeded bool, data []byte) error {
	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open the account directory: %w", err)
	}
	defer unix.Close(dirfd)
	cur, exists, err := readAuthAt(dirfd)
	if err != nil {
		return err
	}
	if exists != seeded || !bytes.Equal(cur, seed) {
		return errLoginChanged
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	tmp := ".auth.json-" + hex.EncodeToString(b[:])
	fd, err := unix.Openat(dirfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), tmp)
	renamed := false
	defer func() {
		if !renamed {
			_ = unix.Unlinkat(dirfd, tmp, 0)
		}
	}()
	err = unix.Fchmod(fd, 0o600)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := unix.Renameat(dirfd, tmp, dirfd, authFile); err != nil {
		return err
	}
	renamed = true
	_ = unix.Fsync(dirfd)
	return nil
}
