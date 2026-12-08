package content

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/rs/zerolog"
)

type transport struct {
	base http.RoundTripper
}

// plainHTTPWarned records the hosts already warned about, so each host warns once per process instead of once per transport.
var plainHTTPWarned sync.Map

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Scheme, "http") {
		if _, warned := plainHTTPWarned.LoadOrStore(req.URL.Host, struct{}{}); !warned {
			zerolog.Ctx(req.Context()).Warn().Msgf("pulling content over plain HTTP [%s]", req.URL.Host)
		}
	}

	return t.base.RoundTrip(req)
}

// CAPool returns the system roots plus the certificates in caFile, the trust every --ca-file flag uses.
func CAPool(caFile string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}

	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading CA file %q: %w", caFile, err)
	}

	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no valid certificates found in CA file %q", caFile)
	}

	return pool, nil
}

// http2HealthCheck pings an idle HTTP/2 connection and closes it when the ping goes unanswered, so a stalled download fails into --retries instead of waiting on the kernel.
var http2HealthCheck = http.HTTP2Config{
	SendPingTimeout:  30 * time.Second,
	PingTimeout:      15 * time.Second,
	WriteByteTimeout: 30 * time.Second,
}

// withHealthChecks turns on the HTTP/2 health checks for tr.
func withHealthChecks(tr *http.Transport) {
	if tr.HTTP2 == nil {
		tr.HTTP2 = &http.HTTP2Config{}
	}
	tr.HTTP2.SendPingTimeout = http2HealthCheck.SendPingTimeout
	tr.HTTP2.PingTimeout = http2HealthCheck.PingTimeout
	tr.HTTP2.WriteByteTimeout = http2HealthCheck.WriteByteTimeout
}

// NewTransport returns a clone of the default registry transport with the HTTP/2 health checks turned on.
func NewTransport() (*http.Transport, error) {
	defaultTransport, ok := remote.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unexpected default transport type %T", remote.DefaultTransport)
	}
	tr := defaultTransport.Clone()
	withHealthChecks(tr)
	return tr, nil
}

// sharedTransport is built once so every caller without TLS options shares one connection pool.
var sharedTransport = sync.OnceValues(NewTransport)

// tlsTransportKey is the TLS setting a cached transport was built for, with caFile left empty when insecure wins.
type tlsTransportKey struct {
	insecure bool
	caFile   string
}

// tlsTransports caches one transport per TLS setting, so every caller with the same --ca-file or insecure setting shares one connection pool.
var tlsTransports sync.Map

// BuildTransport returns a RoundTripper configured with the requested TLS
// settings. It also warns if the image pull makes a request over plain HTTP.
//
// insecureSkipTLSVerify takes precedence over caFile. When enabled, caFile is
// ignored.
func BuildTransport(insecureSkipTLSVerify bool, caFile string) (http.RoundTripper, error) {
	shared, err := sharedTransport()
	if err != nil {
		return nil, err
	}
	var base http.RoundTripper = shared

	if insecureSkipTLSVerify || caFile != "" {
		key := tlsTransportKey{insecure: insecureSkipTLSVerify}
		if !insecureSkipTLSVerify {
			key.caFile = caFile
		}
		if cached, ok := tlsTransports.Load(key); ok {
			return &transport{base: cached.(*http.Transport)}, nil
		}

		tr := shared.Clone()

		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		} else {
			tr.TLSClientConfig = tr.TLSClientConfig.Clone()
		}

		if insecureSkipTLSVerify {
			tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec
		} else {
			pool, err := CAPool(caFile)
			if err != nil {
				return nil, err
			}

			tr.TLSClientConfig.RootCAs = pool
		}

		cached, _ := tlsTransports.LoadOrStore(key, tr)
		base = cached.(*http.Transport)
	}

	return &transport{
		base: base,
	}, nil
}
