package httpx

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
)

func TestSocketErrors(t *testing.T) {
	for _, tc := range []struct {
		match func(error) bool
		code  syscall.Errno
		wsa   syscall.Errno
	}{
		{ConnectionRefused, syscall.ECONNREFUSED, 10061},
		{ConnectionReset, syscall.ECONNRESET, 10054},
		{ConnectionTimeout, syscall.ETIMEDOUT, 10060},
		{ConnectionFailure, syscall.ECONNABORTED, 10053},
		{NetworkUnavailable, syscall.ENETUNREACH, 10051},
		{NetworkUnavailable, syscall.EHOSTUNREACH, 10065},
		{NetworkUnavailable, syscall.ENETDOWN, 10050},
		{NetworkUnavailable, syscall.EADDRNOTAVAIL, 10049},
	} {
		wrap := func(code syscall.Errno) error {
			return &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", code)}
		}
		if !tc.match(wrap(tc.code)) || tc.match(wrap(tc.wsa)) != (runtime.GOOS == "windows") {
			t.Fatal(tc.code)
		}
		for _, e := range []error{context.Canceled, errors.New("connection reset"), errors.New("401 unauthorized")} {
			if tc.match(e) {
				t.Fatal(e)
			}
		}
	}
	if ConnectionRefused(syscall.ECONNRESET) || NetworkUnavailable(syscall.ECONNREFUSED) {
		t.Fatal("failure classes overlap")
	}
}
