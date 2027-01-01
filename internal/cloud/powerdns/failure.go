package powerdns

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
)

// Failure identifies a failed operation without retaining the request, response or transport error.
type Failure struct {
	Op         string
	Status     int
	ProviderID string
	Reason     string // one of the texts of this package, "" when there is none
}

func (f Failure) Error() string {
	s := "powerdns: " + f.Op + " failed"
	if f.Status != 0 {
		s += fmt.Sprintf(": HTTP %d", f.Status)
	}
	if f.Reason != "" {
		s += ": " + f.Reason
	}
	return s
}

// SafeError gives callers only the fields they can log, even for a wrapped failure.
func (s *Service) SafeError(err error) Failure {
	if f, ok := errors.AsType[Failure](err); ok {
		return f
	}
	return Failure{Op: "request", ProviderID: s.ProviderID}
}

func apiError(err error) int {
	f, _ := errors.AsType[Failure](err)
	return f.Status
}

// transportReason says in fixed words why there is no answer: the error itself can name internal addresses.
func transportReason(err error) string {
	if errors.Is(err, context.Canceled) {
		return "the request was cancelled"
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "no answer in time"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
			return "the certificate comes from an authority that the portal does not trust"
		}
		if _, ok := errors.AsType[x509.HostnameError](err); ok {
			return "the certificate is for another host name"
		}
		if c, ok := errors.AsType[x509.CertificateInvalidError](err); ok && c.Reason == x509.Expired {
			return "the certificate has expired or is not valid yet"
		}
		return "the certificate is not valid"
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		if dns.IsNotFound {
			return "no such host"
		}
		return "the host name cannot be looked up"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "no route to the server"
	case errors.Is(err, http.ErrSchemeMismatch):
		return "the server does not speak HTTPS on this port"
	}
	return "the connection failed"
}
