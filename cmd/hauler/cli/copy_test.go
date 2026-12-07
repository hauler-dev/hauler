package cli

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	gv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/spf13/cobra"

	"hauler.dev/go/hauler/v2/internal/flags"
)

// newCopyTestRegistry starts an in-memory plain http registry and returns its host:port
func newCopyTestRegistry(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// TestCopyImageCmd copies registry to registry with no store and checks the destination digest
func TestCopyImageCmd(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	ro := &flags.CliRootOpts{AuditLevel: "none"}

	t.Run("single image", func(t *testing.T) {
		img, err := random.Image(512, 2)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := img.Digest()
		srcRef, _ := name.NewTag(src+"/app:v1", name.Insecure)
		if err := remote.Write(srcRef, img); err != nil {
			t.Fatalf("seed source: %v", err)
		}

		o := &flags.ImageCopyOpts{PlainHTTP: true}
		if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", ro); err != nil {
			t.Fatalf("CopyImageCmd: %v", err)
		}

		dstRef, _ := name.NewTag(dst+"/app:v1", name.Insecure)
		got, err := remote.Get(dstRef)
		if err != nil {
			t.Fatalf("get destination: %v", err)
		}
		if got.Digest.String() != want.String() {
			t.Errorf("destination digest = %s, want %s", got.Digest, want)
		}
	})

	t.Run("multi-arch index copied whole", func(t *testing.T) {
		idx, err := random.Index(512, 2, 3)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := idx.Digest()
		srcRef, _ := name.NewTag(src+"/multi:v1", name.Insecure)
		if err := remote.WriteIndex(srcRef, idx); err != nil {
			t.Fatalf("seed source: %v", err)
		}

		o := &flags.ImageCopyOpts{PlainHTTP: true}
		if err := CopyImageCmd(context.Background(), o, src+"/multi:v1", dst+"/multi:v1", ro); err != nil {
			t.Fatalf("CopyImageCmd: %v", err)
		}

		dstRef, _ := name.NewTag(dst+"/multi:v1", name.Insecure)
		got, err := remote.Get(dstRef)
		if err != nil {
			t.Fatalf("get destination: %v", err)
		}
		if got.Digest.String() != want.String() {
			t.Errorf("destination index digest = %s, want %s", got.Digest, want)
		}
	})

	t.Run("platform flag parsed and copied", func(t *testing.T) {
		img, err := random.Image(512, 2)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := img.Digest()
		srcRef, _ := name.NewTag(src+"/plat:v1", name.Insecure)
		if err := remote.Write(srcRef, img); err != nil {
			t.Fatalf("seed source: %v", err)
		}

		o := &flags.ImageCopyOpts{PlainHTTP: true, Platform: "linux/amd64"}
		if err := CopyImageCmd(context.Background(), o, src+"/plat:v1", dst+"/plat:v1", ro); err != nil {
			t.Fatalf("CopyImageCmd: %v", err)
		}

		dstRef, _ := name.NewTag(dst+"/plat:v1", name.Insecure)
		got, err := remote.Get(dstRef)
		if err != nil {
			t.Fatalf("get destination: %v", err)
		}
		if got.Digest.String() != want.String() {
			t.Errorf("destination digest = %s, want %s", got.Digest, want)
		}
	})
}

// seedCopyTag pushes a random image to host/repo:tag and returns its digest
func seedCopyTag(t *testing.T, host, repo, tag string) string {
	t.Helper()
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewTag(host+"/"+repo+":"+tag, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("seed [%s]: %v", ref, err)
	}
	d, _ := img.Digest()
	return d.String()
}

// copyTagDigest returns the digest at host/repo:tag or "" when it does not exist
func copyTagDigest(t *testing.T, host, repo, tag string) string {
	t.Helper()
	ref, _ := name.NewTag(host+"/"+repo+":"+tag, name.Insecure)
	desc, err := remote.Head(ref)
	if err != nil {
		return ""
	}
	return desc.Digest.String()
}

func TestCopyImageCmdNoClobber(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	ro := &flags.CliRootOpts{AuditLevel: "none"}

	seedCopyTag(t, src, "app", "v1")
	existing := seedCopyTag(t, dst, "app", "v1")

	o := &flags.ImageCopyOpts{PlainHTTP: true, NoClobber: true, Retries: 1}
	err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", ro)
	if err == nil || !strings.Contains(err.Error(), "--no-clobber") {
		t.Fatalf("expected a --no-clobber error, got %v", err)
	}
	if got := copyTagDigest(t, dst, "app", "v1"); got != existing {
		t.Errorf("destination digest = %s, want untouched %s", got, existing)
	}

	// a tag that does not exist yet copies normally
	want := seedCopyTag(t, src, "app", "v2")
	if err := CopyImageCmd(context.Background(), o, src+"/app:v2", dst+"/app:v2", ro); err != nil {
		t.Fatalf("CopyImageCmd: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", "v2"); got != want {
		t.Errorf("destination digest = %s, want %s", got, want)
	}
}

func TestCopyImageCmdAllTags(t *testing.T) {
	ro := &flags.CliRootOpts{AuditLevel: "none"}

	t.Run("copies every tag", func(t *testing.T) {
		src := newCopyTestRegistry(t)
		dst := newCopyTestRegistry(t)
		want := map[string]string{}
		for _, tag := range []string{"v1", "v2", "v3"} {
			want[tag] = seedCopyTag(t, src, "app", tag)
		}

		o := &flags.ImageCopyOpts{PlainHTTP: true, AllTags: true, Concurrency: 2}
		if err := CopyImageCmd(context.Background(), o, src+"/app", dst+"/app", ro); err != nil {
			t.Fatalf("CopyImageCmd: %v", err)
		}

		dstRepo, _ := name.NewRepository(dst+"/app", name.Insecure)
		tags, err := remote.List(dstRepo)
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(tags)
		if strings.Join(tags, ",") != "v1,v2,v3" {
			t.Fatalf("destination tags = %v, want [v1 v2 v3]", tags)
		}
		for tag, d := range want {
			if got := copyTagDigest(t, dst, "app", tag); got != d {
				t.Errorf("tag [%s] digest = %s, want %s", tag, got, d)
			}
		}
	})

	t.Run("no-clobber skips existing tags", func(t *testing.T) {
		src := newCopyTestRegistry(t)
		dst := newCopyTestRegistry(t)
		seedCopyTag(t, src, "app", "v1")
		wantV2 := seedCopyTag(t, src, "app", "v2")
		existing := seedCopyTag(t, dst, "app", "v1")

		o := &flags.ImageCopyOpts{PlainHTTP: true, AllTags: true, NoClobber: true, Concurrency: 2}
		if err := CopyImageCmd(context.Background(), o, src+"/app", dst+"/app", ro); err != nil {
			t.Fatalf("CopyImageCmd: %v", err)
		}
		if got := copyTagDigest(t, dst, "app", "v1"); got != existing {
			t.Errorf("tag [v1] digest = %s, want untouched %s", got, existing)
		}
		if got := copyTagDigest(t, dst, "app", "v2"); got != wantV2 {
			t.Errorf("tag [v2] digest = %s, want %s", got, wantV2)
		}
	})
}

func TestCopyImageCmdBadPlatformFailsFast(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	seedCopyTag(t, src, "app", "v1")

	for p, want := range map[string]string{
		"linux":                   "expected os/arch",
		"/amd64":                  "expected os/arch",
		"linux/":                  "expected os/arch",
		"linux/amd64/v8/extra":    "expected os/arch",
		"linux/amd64,linux/arm64": "only one platform is supported",
	} {
		o := &flags.ImageCopyOpts{PlainHTTP: true, Platform: p}
		start := time.Now()
		err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", &flags.CliRootOpts{AuditLevel: "none"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--platform [%s]: expected an error containing [%s], got %v", p, want, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("--platform [%s] took %s... it should fail before any retry", p, elapsed)
		}
	}
	if got := copyTagDigest(t, dst, "app", "v1"); got != "" {
		t.Errorf("expected nothing copied, got %s", got)
	}
}

// runCopyCmd runs hauler copy through cobra so PreRunE flag and env var handling is exercised
func runCopyCmd(args ...string) error {
	root := &cobra.Command{Use: "hauler"}
	addCopy(root, &flags.CliRootOpts{AuditLevel: "none"})
	root.SetArgs(append([]string{"copy"}, args...))
	root.SilenceUsage = true
	root.SilenceErrors = true
	return root.Execute()
}

func TestCopyCmdConcurrencyValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		env  string
		want string
	}{
		{[]string{"--concurrency", "2"}, "", "--concurrency requires --all-tags"},
		{[]string{"-j", "2"}, "", "--concurrency requires --all-tags"},
		{[]string{"--all-tags", "--concurrency", "0"}, "", "--concurrency must be >= 1"},
		{[]string{"--all-tags"}, "abc", "invalid HAULER_CONCURRENCY"},
		{[]string{"--all-tags"}, "0", "HAULER_CONCURRENCY must be >= 1"},
	} {
		t.Setenv("HAULER_CONCURRENCY", tc.env)
		err := runCopyCmd(append([]string{"src/a", "dst/a"}, tc.args...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("args %v env [%s]: expected error containing [%s], got %v", tc.args, tc.env, tc.want, err)
		}
	}

	// a bad HAULER_CONCURRENCY never breaks a single copy
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	want := seedCopyTag(t, src, "app", "v1")
	t.Setenv("HAULER_CONCURRENCY", "abc")
	if err := runCopyCmd(src+"/app:v1", dst+"/app:v1", "--plain-http"); err != nil {
		t.Fatalf("single copy with a bad HAULER_CONCURRENCY: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", "v1"); got != want {
		t.Errorf("destination digest = %s, want %s", got, want)
	}
}

// newCopyTLSRegistry starts an in-memory https registry and returns its host:port and the path to its CA certificate
func newCopyTLSRegistry(t *testing.T) (string, string) {
	t.Helper()
	srv := httptest.NewTLSServer(registry.New())
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.crt")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(srv.URL, "https://"), ca
}

func TestCopyCmdTLSFlagsAndEnvVars(t *testing.T) {
	src := newCopyTestRegistry(t)
	want := seedCopyTag(t, src, "app", "v1")
	dst, ca := newCopyTLSRegistry(t)
	badCA := filepath.Join(t.TempDir(), "bad.crt")
	if err := os.WriteFile(badCA, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	for i, tc := range []struct {
		name string
		args []string
		env  map[string]string
		ok   bool
	}{
		{name: "untrusted certificate fails"},
		{name: "--ca-file", args: []string{"--ca-file", ca}, ok: true},
		{name: "--insecure-skip-tls-verify", args: []string{"--insecure-skip-tls-verify"}, ok: true},
		{name: "CA_FILE", env: map[string]string{"CA_FILE": ca}, ok: true},
		{name: "INSECURE_SKIP_TLS_VERIFY", env: map[string]string{"INSECURE_SKIP_TLS_VERIFY": "true"}, ok: true},
		{name: "explicit --insecure-skip-tls-verify=false wins over the env var", args: []string{"--insecure-skip-tls-verify=false"}, env: map[string]string{"INSECURE_SKIP_TLS_VERIFY": "true"}},
		{name: "invalid --ca-file fails", args: []string{"--ca-file", badCA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CA_FILE", "")
			t.Setenv("INSECURE_SKIP_TLS_VERIFY", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			tag := fmt.Sprintf("v%d", i)
			err := runCopyCmd(append([]string{src + "/app:v1", dst + "/app:" + tag, "-r", "1"}, tc.args...)...)
			if tc.ok && err != nil {
				t.Fatalf("expected the copy to succeed, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected the copy to fail")
			}
			if tc.ok {
				ref, _ := name.NewTag(dst + "/app:" + tag)
				tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
				desc, err := remote.Head(ref, remote.WithTransport(tr))
				if err != nil || desc.Digest.String() != want {
					t.Errorf("destination = %v (%v), want %s", desc, err, want)
				}
			}
		})
	}
}

func TestCopyNameOptsPlainHTTP(t *testing.T) {
	// ggcr already falls back to http for localhost and private addresses, so a public style hostname is what --plain-http changes
	for plain, want := range map[bool]string{true: "http", false: "https"} {
		ref, err := name.ParseReference("hauler.test:5000/app:v1", copyNameOpts(&flags.ImageCopyOpts{PlainHTTP: plain})...)
		if err != nil {
			t.Fatal(err)
		}
		if got := ref.Context().Registry.Scheme(); got != want {
			t.Errorf("--plain-http=%v: scheme = %s, want %s", plain, got, want)
		}
	}
}

func TestParseCopyRefs(t *testing.T) {
	hex := strings.Repeat("a", 64)
	for _, tc := range []struct{ src, dst, want string }{
		{"reg.example.com/app:v1", "reg2.example.com/app", "reg2.example.com/app:v1"},
		{"reg.example.com/app", "reg2.example.com/app", "reg2.example.com/app:latest"},
		{"reg.example.com/app@sha256:" + hex, "reg2.example.com/app", "reg2.example.com/app@sha256:" + hex},
		{"reg.example.com/app:v1", "localhost:5000/app", "localhost:5000/app:v1"},
		{"reg.example.com/app:v1", "reg2.example.com/app:v2", "reg2.example.com/app:v2"},
		{"reg.example.com/app:v1", "reg2.example.com/app@sha256:" + hex, "reg2.example.com/app@sha256:" + hex},
	} {
		_, dst, err := parseCopyRefs(tc.src, tc.dst, nil)
		if err != nil {
			t.Errorf("parseCopyRefs(%s, %s): %v", tc.src, tc.dst, err)
			continue
		}
		if dst.Name() != tc.want {
			t.Errorf("parseCopyRefs(%s, %s) = %s, want %s", tc.src, tc.dst, dst.Name(), tc.want)
		}
	}
}

func TestCopyImageCmdDestinationWithoutTag(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	want := seedCopyTag(t, src, "app", "v1")
	o := &flags.ImageCopyOpts{PlainHTTP: true}
	if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app", &flags.CliRootOpts{AuditLevel: "none"}); err != nil {
		t.Fatalf("CopyImageCmd: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", "v1"); got != want {
		t.Errorf("destination app:v1 = %s, want %s", got, want)
	}
	if got := copyTagDigest(t, dst, "app", "latest"); got != "" {
		t.Errorf("expected no app:latest at the destination, got %s", got)
	}
}

func TestCopyImageCmdDigestDestinationWithPlatformFails(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	seedCopyTag(t, src, "app", "v1")
	o := &flags.ImageCopyOpts{PlainHTTP: true, Platform: "linux/amd64"}
	err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app@sha256:"+strings.Repeat("a", 64), &flags.CliRootOpts{AuditLevel: "none"})
	if err == nil || !strings.Contains(err.Error(), "--platform cannot be used with a digest destination") {
		t.Fatalf("expected a digest destination error, got %v", err)
	}
}

func TestCopyImageCmdIgnoreErrors(t *testing.T) {
	src := newCopyTestRegistry(t)
	dst := newCopyTestRegistry(t)
	o := &flags.ImageCopyOpts{PlainHTTP: true, Retries: 1}
	if err := CopyImageCmd(context.Background(), o, src+"/missing:v1", dst+"/missing:v1", &flags.CliRootOpts{AuditLevel: "none"}); err == nil {
		t.Fatal("expected a missing source to fail without --ignore-errors")
	}
	if err := CopyImageCmd(context.Background(), o, src+"/missing:v1", dst+"/missing:v1", &flags.CliRootOpts{AuditLevel: "none", IgnoreErrors: true}); err != nil {
		t.Fatalf("expected --ignore-errors to skip a failed copy, got %v", err)
	}
}

func TestCopyImageCmdNoClobberCheckErrorIsWrapped(t *testing.T) {
	src := newCopyTestRegistry(t)
	seedCopyTag(t, src, "app", "v1")
	o := &flags.ImageCopyOpts{PlainHTTP: true, NoClobber: true, Retries: 1}
	err := CopyImageCmd(context.Background(), o, src+"/app:v1", "127.0.0.1:1/app:v1", &flags.CliRootOpts{AuditLevel: "none"})
	if err == nil || !strings.Contains(err.Error(), "failed to check destination tag [127.0.0.1:1/app:v1]") {
		t.Fatalf("expected a wrapped destination check error, got %v", err)
	}
}

func newExtrasTestRegistry(t *testing.T, referrersAPI bool) string {
	t.Helper()
	srv := httptest.NewServer(registry.New(registry.WithReferrersSupport(referrersAPI)))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// seedSignedIndex pushes a multi-arch index to host/repo:tag with a cosign .sig tag on the index and an oci referrer on its first child
func seedSignedIndex(t *testing.T, host, repo, tag string) (sigTag string, sigDigest, referrerDigest, child gv1.Hash) {
	t.Helper()
	idx, err := random.Index(256, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	idxRef, _ := name.NewTag(host+"/"+repo+":"+tag, name.Insecure)
	if err := remote.WriteIndex(idxRef, idx); err != nil {
		t.Fatalf("seed index: %v", err)
	}
	idxDigest, _ := idx.Digest()

	sig, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	sigTag = strings.ReplaceAll(idxDigest.String(), ":", "-") + ".sig"
	sigRef, _ := name.NewTag(host+"/"+repo+":"+sigTag, name.Insecure)
	if err := remote.Write(sigRef, sig); err != nil {
		t.Fatalf("seed sig: %v", err)
	}
	sigDigest, _ = sig.Digest()

	m, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	childDesc := m.Manifests[0]
	bundle := mutate.ConfigMediaType(mutate.MediaType(empty.Image, gvtypes.OCIManifestSchema1), "application/vnd.dev.sigstore.bundle.v0.3+json")
	bundle = mutate.Subject(bundle, childDesc).(gv1.Image)
	referrerDigest, _ = bundle.Digest()
	bundleRef, _ := name.NewDigest(host+"/"+repo+"@"+referrerDigest.String(), name.Insecure)
	if err := remote.Write(bundleRef, bundle); err != nil {
		t.Fatalf("seed referrer: %v", err)
	}
	return sigTag, sigDigest, referrerDigest, childDesc.Digest
}

// copyReferrers returns the referrer digests the destination reports for host/repo@subject
func copyReferrers(t *testing.T, host, repo string, subject gv1.Hash) []string {
	t.Helper()
	ref, _ := name.NewDigest(host+"/"+repo+"@"+subject.String(), name.Insecure)
	idx, err := remote.Referrers(ref)
	if err != nil {
		t.Fatalf("referrers for [%s]: %v", ref, err)
	}
	m, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range m.Manifests {
		out = append(out, d.Digest.String())
	}
	return out
}

func TestCopyImageCmdExtras(t *testing.T) {
	ro := &flags.CliRootOpts{AuditLevel: "none"}
	for _, referrersAPI := range []bool{false, true} {
		for _, allTags := range []bool{false, true} {
			src := newExtrasTestRegistry(t, referrersAPI)
			sigTag, sigDigest, referrerDigest, child := seedSignedIndex(t, src, "app", "v1")
			srcArg := src + "/app:v1"
			if allTags {
				srcArg = src + "/app"
			}
			dstArg := func(dst string) string {
				if allTags {
					return dst + "/app"
				}
				return dst + "/app:v1"
			}

			mode := fmt.Sprintf("referrers api %t all tags %t", referrersAPI, allTags)

			t.Run(mode+" copies extras", func(t *testing.T) {
				dst := newExtrasTestRegistry(t, referrersAPI)
				o := &flags.ImageCopyOpts{PlainHTTP: true, AllTags: allTags, Concurrency: 2}
				if err := CopyImageCmd(context.Background(), o, srcArg, dstArg(dst), ro); err != nil {
					t.Fatalf("CopyImageCmd (referrersAPI=%t allTags=%t): %v", referrersAPI, allTags, err)
				}
				if got := copyTagDigest(t, dst, "app", sigTag); got != sigDigest.String() {
					t.Errorf("referrersAPI=%t allTags=%t: sig tag digest = %q, want %s", referrersAPI, allTags, got, sigDigest)
				}
				if got := copyReferrers(t, dst, "app", child); len(got) != 1 || got[0] != referrerDigest.String() {
					t.Errorf("referrersAPI=%t allTags=%t: child referrers = %v, want [%s]", referrersAPI, allTags, got, referrerDigest)
				}
			})

			t.Run(mode+" exclude-extras skips them", func(t *testing.T) {
				dst := newExtrasTestRegistry(t, referrersAPI)
				o := &flags.ImageCopyOpts{PlainHTTP: true, AllTags: allTags, Concurrency: 2, ExcludeExtras: true}
				if err := CopyImageCmd(context.Background(), o, srcArg, dstArg(dst), ro); err != nil {
					t.Fatalf("CopyImageCmd (referrersAPI=%t allTags=%t): %v", referrersAPI, allTags, err)
				}
				dstRepo, _ := name.NewRepository(dst+"/app", name.Insecure)
				tags, err := remote.List(dstRepo)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Join(tags, ",") != "v1" {
					t.Errorf("referrersAPI=%t allTags=%t: destination tags = %v, want [v1]", referrersAPI, allTags, tags)
				}
				if got := copyReferrers(t, dst, "app", child); len(got) != 0 {
					t.Errorf("referrersAPI=%t allTags=%t: child referrers = %v, want none", referrersAPI, allTags, got)
				}
			})
		}
	}
}

func TestCopyImageCmdExtrasProbeErrorFails(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sig") {
			http.Error(w, "boom", http.StatusBadRequest)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	src := strings.TrimPrefix(srv.URL, "http://")
	dst := newCopyTestRegistry(t)
	seedCopyTag(t, src, "app", "v1")

	o := &flags.ImageCopyOpts{PlainHTTP: true, Retries: 1}
	err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", &flags.CliRootOpts{AuditLevel: "none"})
	if err == nil || !strings.Contains(err.Error(), ".sig") {
		t.Fatalf("expected the .sig probe error to fail the copy, got %v", err)
	}

	o.ExcludeExtras = true
	if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", &flags.CliRootOpts{AuditLevel: "none"}); err != nil {
		t.Fatalf("expected --exclude-extras to skip the probe, got %v", err)
	}
}

func TestCopyImageCmdPlatformExtras(t *testing.T) {
	src := newExtrasTestRegistry(t, false)
	dst := newExtrasTestRegistry(t, false)

	amd64, _ := random.Image(256, 1)
	arm64, _ := random.Image(256, 1)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: gv1.Descriptor{Platform: &gv1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm64, Descriptor: gv1.Descriptor{Platform: &gv1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	idxRef, _ := name.NewTag(src+"/app:v1", name.Insecure)
	if err := remote.WriteIndex(idxRef, idx); err != nil {
		t.Fatalf("seed index: %v", err)
	}
	idxDigest, _ := idx.Digest()
	amd64Digest, _ := amd64.Digest()

	// a .sig on the index and one on the amd64 child
	for _, d := range []gv1.Hash{idxDigest, amd64Digest} {
		sig, _ := random.Image(64, 1)
		ref, _ := name.NewTag(src+"/app:"+strings.ReplaceAll(d.String(), ":", "-")+".sig", name.Insecure)
		if err := remote.Write(ref, sig); err != nil {
			t.Fatalf("seed sig: %v", err)
		}
	}

	o := &flags.ImageCopyOpts{PlainHTTP: true, Platform: "linux/amd64"}
	if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:amd64", &flags.CliRootOpts{AuditLevel: "none"}); err != nil {
		t.Fatalf("CopyImageCmd: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", "amd64"); got != amd64Digest.String() {
		t.Errorf("destination digest = %s, want the amd64 child %s", got, amd64Digest)
	}
	if got := copyTagDigest(t, dst, "app", strings.ReplaceAll(amd64Digest.String(), ":", "-")+".sig"); got == "" {
		t.Error("expected the amd64 child's .sig to be copied")
	}
	if got := copyTagDigest(t, dst, "app", strings.ReplaceAll(idxDigest.String(), ":", "-")+".sig"); got != "" {
		t.Error("expected the index's .sig to be left behind with --platform")
	}
}

func TestCopyImageCmdNoClobberKeepsExistingExtras(t *testing.T) {
	src := newExtrasTestRegistry(t, false)
	dst := newExtrasTestRegistry(t, false)
	sigTag, sigDigest, _, _ := seedSignedIndex(t, src, "app", "v1")
	existing := seedCopyTag(t, dst, "app", sigTag)

	o := &flags.ImageCopyOpts{PlainHTTP: true, NoClobber: true}
	if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", &flags.CliRootOpts{AuditLevel: "none"}); err != nil {
		t.Fatalf("CopyImageCmd: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", sigTag); got != existing {
		t.Errorf("destination [%s] = %s, want untouched %s", sigTag, got, existing)
	}

	// without --no-clobber the source signature replaces it
	o.NoClobber = false
	if err := CopyImageCmd(context.Background(), o, src+"/app:v1", dst+"/app:v1", &flags.CliRootOpts{AuditLevel: "none"}); err != nil {
		t.Fatalf("CopyImageCmd: %v", err)
	}
	if got := copyTagDigest(t, dst, "app", sigTag); got != sigDigest.String() {
		t.Errorf("destination [%s] = %s, want %s", sigTag, got, sigDigest)
	}
}
