package chart

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"helm.sh/helm/v4/pkg/registry"
)

// registryBase digs the *http.Transport out of helm's retrying registry transport.
func registryBase(t *testing.T, c *http.Client) *http.Transport {
	t.Helper()
	base := reflect.ValueOf(c.Transport).Elem().FieldByName("Base")
	if !base.IsValid() {
		t.Fatalf("registry transport %T has no Base", c.Transport)
	}
	tr, ok := base.Interface().(*http.Transport)
	if !ok {
		t.Fatalf("registry base transport is %T, not *http.Transport", base.Interface())
	}
	return tr
}

// registryClientUses reports whether helm's registry client c sends its requests through want.
func registryClientUses(c *registry.Client, want *http.Client) bool {
	return reflect.ValueOf(c).Elem().FieldByName("httpClient").Pointer() == reflect.ValueOf(want).Pointer()
}

// Every OCI chart client must use the shared HTTP client for its TLS setting, built on the health checked transport.
func TestRegistryClientsUseHealthCheckedTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	caFile := writeTestCA(t, srv.Certificate())

	cases := map[string]struct {
		key registryClientKey
		new func() (*registry.Client, error)
	}{
		"default":    {registryClientKey{}, func() (*registry.Client, error) { return newRegistryClient("", "", "", false, false) }},
		"plain http": {registryClientKey{}, func() (*registry.Client, error) { return newRegistryClient("", "", "", false, true) }},
		"ca file":    {registryClientKey{caFile: caFile}, func() (*registry.Client, error) { return newRegistryClient("", "", caFile, false, false) }},
		"insecure":   {registryClientKey{insecure: true}, func() (*registry.Client, error) { return newRegistryClient("", "", "", true, false) }},
	}
	shared := map[*http.Client]registryClientKey{}
	for name, tc := range cases {
		want, err := cachedRegistryHTTPClient(tc.key)
		if err != nil {
			t.Fatalf("%s: cachedRegistryHTTPClient: %v", name, err)
		}
		c, err := tc.new()
		if err != nil {
			t.Fatalf("%s: newRegistryClient: %v", name, err)
		}
		if !registryClientUses(c, want) {
			t.Fatalf("%s: registry client does not use the shared http client for its tls setting", name)
		}
		if key, seen := shared[want]; seen && key != tc.key {
			t.Fatalf("%s: different tls settings share one http client", name)
		}
		shared[want] = tc.key

		tr := registryBase(t, want)
		if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
			t.Fatalf("%s: registry transport is missing the http/2 health checks: %+v", name, tr.HTTP2)
		}
		if !tr.ForceAttemptHTTP2 {
			t.Fatalf("%s: registry transport does not attempt http/2", name)
		}
		if tc.key != (registryClientKey{}) && tr.TLSClientConfig == nil {
			t.Fatalf("%s: registry transport dropped the tls config", name)
		}
	}
}

// A --ca-file OCI chart pull must reach the registry over HTTP/2.
func TestRegistryClientWithTLSUsesHTTP2(t *testing.T) {
	var proto atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(int32(r.ProtoMajor))
		http.NotFound(w, r)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	client, err := newRegistryClient("", "", writeTestCA(t, srv.Certificate()), false, false)
	if err != nil {
		t.Fatalf("newRegistryClient: %v", err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	_, _ = client.Tags(host + "/charts/demo")

	if got := proto.Load(); got != 2 {
		t.Fatalf("expected the oci chart client to use http/2, got http/%d", got)
	}
}
