package config

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLongKeyAboveManyKeysRejectedCheaply is the #751 regression: the decoder
// builds the full key path again for every key and bracket under a long name.
// Unguarded, each document costs roughly 100 to 300 MB.
func TestLongKeyAboveManyKeysRejectedCheaply(t *testing.T) {
	long := strings.Repeat("a", 20000)
	var lines strings.Builder
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&lines, "%d=1\n", i)
	}
	inline := strings.ReplaceAll(strings.TrimSuffix(lines.String(), "\n"), "\n", ",")
	for name, doc := range map[string]string{
		"table header":        "[" + long + "]\n" + lines.String(),
		"quoted table header": "[ \"" + long + "\" ] # note\n" + lines.String(),
		"array header":        "[[" + long + "]]\n" + lines.String(),
		"inline table":        long + " = {" + inline + "}\n",
		"empty inline tables": long + " = [" + strings.Repeat("{},", 7000) + "]\n",
		"dotted header":       "[a" + strings.Repeat(".a", 99) + "]\n" + lines.String() + strings.ReplaceAll(lines.String(), "=", "x=") + strings.ReplaceAll(lines.String(), "=", "y="),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, doc)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := LoadPathUnsettled(path)
			runtime.ReadMemStats(&after)

			if allocated := (after.TotalAlloc - before.TotalAlloc) >> 20; allocated > 20 {
				t.Errorf("loading a %d-byte config allocated %d MB, want at most 20 MB", len(doc), allocated)
			}
			if err == nil || !strings.Contains(err.Error(), "key names too long") {
				t.Errorf("LoadPathUnsettled() err = %.200v, want the key length error", err)
			}
		})
	}
}

// TestRealisticConfigsStayWithinKeyLimit proves the #751 limit is out of reach
// of configs a user could write, even at the largest file size allowed.
func TestRealisticConfigsStayWithinKeyLimit(t *testing.T) {
	const customTool = `[[custom_tools]]
id = %q
display_name = "My Tool"
match = { regex = %q }
exclude = "^helper$"
image_url = "https://example.com/i.png"
icon_source = "url"
priority = 10
buttons = [ { label = "Docs", url = "https://example.com" }, { label = "Repo", url = "https://example.com/r" } ]
`
	const override = `[tools.%q]
enabled = true
tool_name = true
elapsed_timer = true
small_image = true
show_directory = true
directory_basename_only = false
directory_allowlist = ["~/dev"]
buttons = []
`
	longID := strings.Repeat("ü", 128)
	fill := func(section func(i int) string) string {
		var b strings.Builder
		for i := 0; ; i++ {
			s := section(i)
			if b.Len()+len(s) > maxConfigFileSize {
				return b.String()
			}
			b.WriteString(s)
		}
	}
	for name, doc := range map[string]string{
		"annotated sample": AnnotatedSample(),
		"long string values": fmt.Sprintf(customTool, "a", strings.Repeat("a|", 99)) +
			"[privacy]\ndirectory_allowlist = [\"~/" + strings.Repeat("deep/", 60000) + "\", '/x=[{y.z}]']\n",
		"full of custom tools": fill(func(i int) string {
			return fmt.Sprintf(customTool, fmt.Sprintf("tool-%d", i), "^tool$")
		}),
		"full of long quoted ids": fill(func(i int) string {
			return fmt.Sprintf(override, fmt.Sprintf("%s.%d", longID, i))
		}),
		"full of dotted keys": fill(func(i int) string {
			return fmt.Sprintf("tools.t%d.enabled = false\n", i)
		}),
		"one unusually long id": fmt.Sprintf(override, strings.Repeat("long id ", 12500)),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, doc)
			cfg, err := LoadPathUnsettled(path)
			if err != nil {
				t.Fatalf("LoadPathUnsettled() = %.200v, want a successful load", err)
			}
			for _, warning := range cfg.Warnings {
				if !strings.HasPrefix(warning, "unknown tool id: ") { // the ids here are made up
					t.Fatalf("warning %.200q; the document should use only documented settings", warning)
				}
			}
		})
	}
}
