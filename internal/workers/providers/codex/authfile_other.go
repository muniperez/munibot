//go:build !unix

package codex

import "errors"

var errNoAuthFiles = errors.New("seeding a Codex login requires a Unix daemon")

func readAccountAuth(string) ([]byte, bool, error) { return nil, false, errNoAuthFiles }

func replaceAccountAuth(string, []byte, bool, []byte) error { return errNoAuthFiles }
