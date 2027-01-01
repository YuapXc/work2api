package runtime

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"time"

	"work2api/internal/httpx"
)

func transportFailure(err error) bool {
	if LocalNetworkFailure(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var network net.Error
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	if errors.As(err, &network) || errors.As(err, &certificate) || errors.As(err, &record) {
		return true
	}
	return httpx.ConnectionFailure(err)
}

func LocalNetworkFailure(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns) || httpx.NetworkUnavailable(err)
}

func nowSec() float64 { return float64(time.Now().UnixNano()) / 1e9 }
