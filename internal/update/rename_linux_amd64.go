//go:build linux && amd64

package update

// Linux x86-64 syscall table (__NR_renameat2); Go's deprecated syscall
// package omits this number on amd64, although the kernel supports it.
const renameat2Syscall = 316
