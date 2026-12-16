//go:build linux && arm64

package update

import "syscall"

const renameat2Syscall = syscall.SYS_RENAMEAT2
