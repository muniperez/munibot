//go:build !unix

package loginfile

import "errors"

var errUnsupported = errors.New("reading a stored login requires a Unix daemon")

func OpenDir(string) (int, error)                   { return -1, errUnsupported }
func OpenSubdir(int, string) (int, bool, error)     { return -1, false, errUnsupported }
func ReadAt(int, string, int) ([]byte, bool, error) { return nil, false, errUnsupported }
func Close(int)                                     {}
