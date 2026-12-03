//go:build unix

// Package loginfile reads a provider's stored login files from an account
// directory without following symlinks, so a concurrent change on the host
// cannot redirect a read to another file between a check and the open.
package loginfile

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// OpenDir opens dir as a directory and returns its descriptor.
func OpenDir(dir string) (int, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the account directory: %w", err)
	}
	return fd, nil
}

// OpenSubdir opens name relative to dirfd as a directory, refusing a
// symlink. A missing directory reports false and no error.
func OpenSubdir(dirfd int, name string) (int, bool, error) {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, fmt.Errorf("open %s as a directory without following symlinks: %w", name, err)
	}
	return fd, true, nil
}

// ReadAt opens name relative to dirfd with O_NOFOLLOW, requires the opened
// file to be regular and reads at most max bytes from that descriptor. A
// missing file reports false and no error.
func ReadAt(dirfd int, name string, max int) ([]byte, bool, error) {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open %s without following symlinks: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, fmt.Errorf("%s is not a regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > max {
		return nil, false, fmt.Errorf("%s is over %d bytes", name, max)
	}
	return data, true, nil
}

// Close closes a descriptor returned by OpenDir or OpenSubdir.
func Close(fd int) { _ = unix.Close(fd) }
