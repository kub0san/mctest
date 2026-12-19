package buildinfo_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"mctest/internal/buildinfo"
)

func TestGoModPins(t *testing.T) {
	b, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	mod := string(b)
	for _, want := range []string{
		"github.com/modelcontextprotocol/go-sdk v1.9.1",
		"v3.1.0", // Wails; exact pin, never @latest
	} {
		if !strings.Contains(mod, want) {
			t.Errorf("go.mod missing pin %q", want)
		}
	}
	exact := `(?m)^toolchain ` + regexp.QuoteMeta(buildinfo.PinnedToolchain) + `\r?$`
	if !regexp.MustCompile(exact).MatchString(mod) {
		t.Errorf("go.mod must pin exactly %q", "toolchain "+buildinfo.PinnedToolchain)
	}
}
