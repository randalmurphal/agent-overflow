//go:build !windows

package loopback

import "syscall"

// ipv6UnavailableErrnos are the syscall errors from binding ::1 that mean
// the host has no IPv6 loopback interface or IPv6 stack enabled.
var ipv6UnavailableErrnos = []syscall.Errno{
	syscall.EAFNOSUPPORT,
	syscall.EADDRNOTAVAIL,
	syscall.EPROTONOSUPPORT,
}
