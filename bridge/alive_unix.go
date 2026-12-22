// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import "syscall"

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }
