package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/lipgloss/v2"

	"github.com/rhsev/mark-twin/internal/twin"
)

func checkWrapped(t *testing.T, out string, width int) {
	t.Helper()
	if !utf8.ValidString(out) {
		t.Errorf("a character was cut in half:\n%q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if w := lipgloss.Width(line); w > width {
			t.Errorf("line is %d wide, want at most %d: %q", w, width, line)
		}
	}
}

// The real tool, where it is installed.
func TestRunApexKeepsCharactersWhole(t *testing.T) {
	if !toolAvailable("apex") {
		t.Skip("apex is not installed")
	}
	path := filepath.Join(t.TempDir(), "sync.md")
	long := "/" + strings.Repeat("x", 90)
	text := "---\nSource: " + long + "\n---\n\n" + strings.Repeat("größere Geräte prüfen ", 10) + "\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := twin.NewConfig()
	for _, width := range []int{30, 56, 80} {
		out, err := runApex(cfg, path, width)
		if err != nil {
			t.Fatal(err)
		}
		checkWrapped(t, string(out), width)
	}
}
