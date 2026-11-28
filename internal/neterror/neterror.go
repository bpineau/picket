// Package neterror extracts causes that are safe to log from HTTP errors.
package neterror

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"syscall"
)

// Cause discards URLs, response text and other peer-supplied values.
func Cause(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if failure, ok := errors.AsType[net.Error](err); ok && failure.Timeout() {
		return context.DeadlineExceeded
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errors.New("TLS certificate verification failed")
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New("DNS lookup failed")
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("connection closed")
	}
	return errors.New("HTTP exchange failed")
}
