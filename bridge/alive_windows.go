// SPDX-License-Identifier: Apache-2.0
package main

import "syscall"

// processAlive waits on the process for 0 ms: opening it is not enough, because an exited
// process can still be opened while anything holds a handle to it.
func processAlive(pid int) bool {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	ev, err := syscall.WaitForSingleObject(h, 0)
	return err == nil && ev == syscall.WAIT_TIMEOUT
}
