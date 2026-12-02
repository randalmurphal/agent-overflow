//go:build windows

package loopback

import "syscall"

// Winsock errno values for missing IPv6 stack or loopback address. Both
// Winsock and POSIX-named Go constants are listed so whichever error layer
// surfaces matches.
const (
	wsaeprotonosupport = syscall.Errno(10043)
	wsaeafnosupport    = syscall.Errno(10047)
	wsaeaddrnotavail   = syscall.Errno(10049)
)

var ipv6UnavailableErrnos = []syscall.Errno{
	wsaeafnosupport,
	wsaeaddrnotavail,
	wsaeprotonosupport,
	syscall.EAFNOSUPPORT,
	syscall.EADDRNOTAVAIL,
	syscall.EPROTONOSUPPORT,
}
