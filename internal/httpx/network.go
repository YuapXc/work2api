package httpx

import (
	"errors"
	"runtime"
	"syscall"
)

// On Windows net.OpError wraps Winsock numbers. Go's portable errno
// constants can be different, and the rendered messages are localized.
func socketError(err error, portable, winsock syscall.Errno) bool {
	return errors.Is(err, portable) || runtime.GOOS == "windows" && errors.Is(err, winsock)
}

func ConnectionRefused(err error) bool { return socketError(err, syscall.ECONNREFUSED, 10061) }
func ConnectionReset(err error) bool   { return socketError(err, syscall.ECONNRESET, 10054) }
func ConnectionTimeout(err error) bool { return socketError(err, syscall.ETIMEDOUT, 10060) }

func ConnectionFailure(err error) bool {
	return ConnectionRefused(err) || ConnectionReset(err) || ConnectionTimeout(err) ||
		socketError(err, syscall.ECONNABORTED, 10053) || errors.Is(err, syscall.EPIPE)
}

func NetworkUnavailable(err error) bool {
	return socketError(err, syscall.ENETDOWN, 10050) || socketError(err, syscall.ENETUNREACH, 10051) ||
		socketError(err, syscall.EHOSTUNREACH, 10065) || socketError(err, syscall.EADDRNOTAVAIL, 10049)
}
