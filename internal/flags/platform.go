package flags

import (
	"fmt"
	"strings"

	gv1 "github.com/google/go-containerregistry/pkg/v1"
)

// ParsePlatform validates one os/arch[/variant] --platform value so every command rejects bad input with the same error
func ParsePlatform(s string) (*gv1.Platform, error) {
	if strings.Contains(s, ",") {
		return nil, fmt.Errorf("invalid --platform [%s]... only one platform is supported", s)
	}
	p, err := gv1.ParsePlatform(s)
	if err != nil || p.OS == "" || p.Architecture == "" {
		return nil, fmt.Errorf("invalid --platform [%s]... expected os/arch[/variant] (i.e. linux/amd64)", s)
	}
	return p, nil
}
