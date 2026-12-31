package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func customRegexConfig(count int, field, regex string) string {
	var b strings.Builder
	b.WriteString("enabled = true\n")
	for i := 0; i < count; i++ {
		tool := map[string]string{"match.regex": "x", "exclude": "x", field: regex}
		fmt.Fprintf(&b, "[[custom_tools]]\nid = \"tool-%d\"\ndisplay_name = \"My Tool\"\nicon_slug = \"tool\"\nmatch = { regex = '%s' }\nexclude = '%s'\n",
			i, tool["match.regex"], tool["exclude"])
	}
	return b.String()
}

// TestCostlyCustomRegexesFailClosed is the #829 regression at the config level.
// The documents are small enough to load harmlessly without the limits.
func TestCostlyCustomRegexesFailClosed(t *testing.T) {
	repeats := strings.Repeat("a{1,1000}", 20)
	for name, test := range map[string]struct{ doc, want string }{
		"one match":   {customRegexConfig(1, "match.regex", repeats), "custom_tools[0]: match.regex is too complex: it exceeds the limit of 25000 program steps"},
		"one exclude": {customRegexConfig(1, "exclude", repeats), "custom_tools[0]: exclude is too complex: it exceeds the limit of 25000 program steps"},
		"many tools":  {customRegexConfig(60, "exclude", "a{1,1000}"), "exclude is too complex: the regexes of all custom tools together exceed the limit of 100000 program steps"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, test.doc)
			cfg, err := LoadPathUnsettled(path)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadPathUnsettled() error = %v, want it to contain %q", err, test.want)
			}
			if cfg.Enabled {
				t.Error("the rejected config must turn presence off")
			}

			writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
			manager := NewManagerPath(path)
			defer manager.Close()
			writeConfig(t, path, test.doc)
			if err := manager.Reload(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("Reload() error = %v, want it to contain %q", err, test.want)
			}
			if cfg, err := manager.Current(); err == nil || !cfg.Enabled || cfg.ScanInterval != "7s" || len(cfg.CustomTools) != 0 {
				t.Errorf("after the rejected reload: enabled = %v, scan_interval = %q, error = %v; want the last good config and an error", cfg.Enabled, cfg.ScanInterval, err)
			}
		})
	}
}
