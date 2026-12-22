package flags

import (
	"strings"
	"testing"
)

func TestParsePlatform(t *testing.T) {
	valid := map[string]string{
		"linux/amd64":    "linux/amd64",
		"linux/arm64/v8": "linux/arm64/v8",
		"linux/arm/v7":   "linux/arm/v7",
	}
	for in, want := range valid {
		p, err := ParsePlatform(in)
		if err != nil {
			t.Errorf("ParsePlatform(%q): %v", in, err)
			continue
		}
		if p.String() != want {
			t.Errorf("ParsePlatform(%q) = %q, want %q", in, p.String(), want)
		}
	}

	invalid := map[string]string{
		"linux":                   "expected os/arch",
		"linux/":                  "expected os/arch",
		"/arm64":                  "expected os/arch",
		"":                        "expected os/arch",
		"linux/amd64/v2/extra":    "expected os/arch",
		"linux/amd64,linux/arm64": "only one platform is supported",
	}
	for in, want := range invalid {
		if _, err := ParsePlatform(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParsePlatform(%q) = %v, want an error containing %q", in, err, want)
		}
	}
}
