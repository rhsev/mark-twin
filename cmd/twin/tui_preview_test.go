package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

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

func TestWrapRendered(t *testing.T) {
	words := strings.TrimSpace(strings.Repeat("größere Geräte prüfen ", 10))
	out := wrapRendered("\x1b[94m"+words+"\x1b[0m\n"+strings.Repeat("═", 90)+"\nshort", 30)
	checkWrapped(t, out, 30)
	lines := strings.Split(ansi.Strip(out), "\n")
	if got := strings.Join(strings.Fields(strings.Join(lines[:len(lines)-2], " ")), " "); got != words {
		t.Errorf("words were broken or lost:\n%q", got)
	}
	if lines[len(lines)-2] != strings.Repeat("═", 30) {
		t.Errorf("a rule must stay one line, got %q", lines[len(lines)-2])
	}

	path := "/" + strings.Repeat("ä", 80)
	out = wrapRendered(path, 30)
	checkWrapped(t, out, 30)
	if strings.ReplaceAll(out, "\n", "") != path {
		t.Errorf("a long path must be kept whole across lines:\n%q", out)
	}
	if got := wrapRendered(words, 0); got != words {
		t.Errorf("no width means no wrapping, got %q", got)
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
	cfg.ApexWidth = 40
	out, err := runApex(cfg, path, 80)
	if err != nil {
		t.Fatal(err)
	}
	checkWrapped(t, string(out), 40)
}
