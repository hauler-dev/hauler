package content

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// assertHealthChecks fails unless tr carries the HTTP/2 health checks.
func assertHealthChecks(t *testing.T, name string, tr *http.Transport) {
	t.Helper()
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != http2HealthCheck.SendPingTimeout || tr.HTTP2.PingTimeout != http2HealthCheck.PingTimeout || tr.HTTP2.WriteByteTimeout != http2HealthCheck.WriteByteTimeout {
		t.Fatalf("%s: transport is missing the http/2 health checks: %+v", name, tr.HTTP2)
	}
}

// buildBase returns the *http.Transport that BuildTransport wraps for the given TLS setting.
func buildBase(t *testing.T, insecure bool, caFile string) *http.Transport {
	t.Helper()
	rt, err := BuildTransport(insecure, caFile)
	if err != nil {
		t.Fatalf("BuildTransport(%v, %q): %v", insecure, caFile, err)
	}
	tr, ok := rt.(*transport).base.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected base transport %T", rt.(*transport).base)
	}
	return tr
}

// Every transport hauler builds for registries, files, and git must carry the HTTP/2 health checks.
func TestTransportsHaveHTTP2HealthChecks(t *testing.T) {
	if http2HealthCheck.SendPingTimeout <= 0 || http2HealthCheck.PingTimeout <= 0 || http2HealthCheck.WriteByteTimeout <= 0 {
		t.Fatalf("http/2 health checks are turned off: %+v", http2HealthCheck)
	}

	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	caFile := writeTestCA(t, srv.Certificate())

	plain := buildBase(t, false, "")
	assertHealthChecks(t, "default", plain)
	if buildBase(t, false, "") != plain {
		t.Fatal("BuildTransport without tls options no longer shares one connection pool")
	}
	assertHealthChecks(t, "insecure", buildBase(t, true, ""))
	assertHealthChecks(t, "ca file", buildBase(t, false, caFile))

	tr, err := NewTransport()
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	assertHealthChecks(t, "NewTransport", tr)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	for name, opts := range map[string]RegistryOptions{"registry default": {}, "registry insecure": {Insecure: true}, "registry ca": {RootCAs: pool}} {
		rt, ok := NewRegistryHTTPClient("registry.example.com", opts).Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s: unexpected transport type", name)
		}
		assertHealthChecks(t, name, rt)
	}
}

// stallingProxy forwards tcp to a target until stalled, then holds every connection open while dropping all bytes, like a network path that dies silently.
type stallingProxy struct {
	ln      net.Listener
	stalled atomic.Bool
	mu      sync.Mutex
	conns   []net.Conn
}

func newStallingProxy(t *testing.T, target string) *stallingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	p := &stallingProxy{ln: ln}
	t.Cleanup(p.close)

	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, client, upstream)
			p.mu.Unlock()
			go p.pipe(upstream, client)
			go p.pipe(client, upstream)
		}
	}()
	return p
}

// pipe copies src to dst, dropping every byte once the proxy is stalled.
func (p *stallingProxy) pipe(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 && !p.stalled.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *stallingProxy) close() {
	p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
}

// stalledDownload starts a download through a proxy that goes silent mid transfer and returns the channel the download's result arrives on.
func stalledDownload(t *testing.T, tr *http.Transport) <-chan error {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1024)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	proxy := newStallingProxy(t, srv.Listener.Addr().String())

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	t.Cleanup(tr.CloseIdleConnections)

	resp, err := (&http.Client{Transport: tr}).Get("https://" + proxy.ln.Addr().String() + "/blob")
	if err != nil {
		t.Fatalf("starting download: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected an http/2 connection, got %s", resp.Proto)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 2048)); err != nil {
		t.Fatalf("reading the first bytes: %v", err)
	}

	proxy.stalled.Store(true)

	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, resp.Body)
		done <- err
	}()
	return done
}

// A connection that goes silent mid download must be closed by the health checks so --retries can run, instead of hanging until the kernel gives up.
func TestHTTP2HealthChecksCloseStalledConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping: waits on http/2 ping timeouts")
	}
	control, err := NewTransport()
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	control.HTTP2 = nil
	select {
	case err := <-stalledDownload(t, control):
		t.Fatalf("control failed: the stalled download ended without health checks: %v", err)
	case <-time.After(3 * time.Second):
	}

	tr, err := NewTransport()
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	assertHealthChecks(t, "NewTransport", tr)
	tr.HTTP2.SendPingTimeout = time.Second
	tr.HTTP2.PingTimeout = time.Second
	select {
	case err := <-stalledDownload(t, tr):
		if err == nil {
			t.Fatal("the stalled download finished without an error")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the health checks did not close the stalled connection")
	}
}

// Every call with the same tls setting must share one transport, so a large sync with --ca-file or insecure keeps one connection pool instead of one per artifact.
func TestBuildTransportSharesOnePoolPerTLSSetting(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	caA := writeTestCA(t, srv.Certificate())
	caB := writeTestCA(t, srv.Certificate())

	if buildBase(t, true, "") != buildBase(t, true, "") {
		t.Fatal("insecure calls do not share one transport")
	}
	if buildBase(t, false, caA) != buildBase(t, false, caA) {
		t.Fatal("calls with the same ca file do not share one transport")
	}
	if buildBase(t, true, caA) != buildBase(t, true, "") {
		t.Fatal("insecure with a ca file built its own transport even though the ca file is ignored")
	}
	if buildBase(t, false, caA) == buildBase(t, false, caB) {
		t.Fatal("different ca files share one transport")
	}
	if buildBase(t, false, caA) == buildBase(t, true, "") || buildBase(t, false, "") == buildBase(t, true, "") {
		t.Fatal("different tls settings share one transport")
	}

	missing := filepath.Join(t.TempDir(), "missing.pem")
	if _, err := BuildTransport(false, missing); err == nil {
		t.Fatal("BuildTransport accepted a missing ca file")
	}
	if _, err := BuildTransport(false, missing); err == nil {
		t.Fatal("a failed ca file was cached and accepted on the second call")
	}
}
