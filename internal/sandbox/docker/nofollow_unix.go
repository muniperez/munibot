//go:build unix

package docker

import "syscall"

const oNoFollow = syscall.O_NOFOLLOW
