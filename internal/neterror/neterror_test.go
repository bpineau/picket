package neterror

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
)

func TestCauseDiscardsRequestAndPeerDetails(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.Canceled, "context canceled"},
		{context.DeadlineExceeded, "context deadline exceeded"},
		{&net.DNSError{Name: "private", Err: "private"}, "DNS lookup failed"},
		{&tls.CertificateVerificationError{Err: errors.New("private")}, "TLS certificate verification failed"},
		{&net.OpError{Op: "private", Err: syscall.ECONNREFUSED}, syscall.ECONNREFUSED.Error()},
		{io.ErrUnexpectedEOF, "connection closed"},
		{errors.New("private"), "HTTP exchange failed"},
	} {
		wrapped := &url.Error{Op: "Get", URL: "https://example.com/private", Err: tc.err}
		if got := Cause(wrapped).Error(); got != tc.want {
			t.Errorf("cause of %T: got %q, want %q", tc.err, got, tc.want)
		}
	}
}
