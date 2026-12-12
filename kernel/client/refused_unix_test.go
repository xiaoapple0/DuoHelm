//go:build !windows

package client

import "syscall"

func errnoConnRefused() error { return syscall.ECONNREFUSED }
