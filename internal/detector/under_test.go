package detector

import (
	"reflect"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestDetectionUnder: a detection made before a config reload keeps only what
// the new config allows (#981).
func TestDetectionUnder(t *testing.T) {
	now := time.Now()
	custom := func(id, name, match string) registry.CustomTool {
		return registry.CustomTool{ID: id, DisplayName: name, Match: registry.CustomMatch{Name: match}, ImageKey: "key"}
	}
	newRegistry := func(tools ...registry.CustomTool) *registry.Registry {
		t.Helper()
		reg, err := registry.NewWithCustom(tools...)
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}
	acme, zed := custom("acme", "Acme", "acme"), custom("zed-tool", "Zed Tool", "zedtool")
	excluded := zed
	excluded.Exclude = "zedtool"
	taken := custom("other", "Other", "acme")
	taken.Priority = 1000

	// Each tool was first seen by a scan of its own, so each has its own start time.
	selector := func(t *testing.T) (*Selector, []Process) {
		t.Helper()
		clock := &fakeClock{now: now}
		s := NewSelector(newRegistry(acme, zed), Config{Pin: "acme"}, clock)
		var processes []Process
		for i, name := range []string{"acme", "zedtool", "codex"} {
			clock.now = clock.now.Add(time.Minute)
			processes = append(processes, Process{Pid: int32(i + 1), Name: name, Cwd: "/work/" + name, CreateTime: now, Owned: true})
			s.Select(processes)
		}
		return s, processes
	}
	both := []string{"codex-cli", "zed-tool"}
	for _, tc := range []struct {
		name     string
		reg      *registry.Registry // nil for the one of the scan
		config   Config
		featured string // display name, empty for None
		others   []string
	}{
		{"nothing changed", nil, Config{Pin: "acme"}, "Acme", both},
		{"unrelated tool added", newRegistry(acme, zed, custom("new", "New", "new")), Config{Pin: "acme"}, "Acme", both},
		{"off", nil, Config{Off: true}, "", nil},
		{"featured disabled", nil, Config{DisabledTools: map[string]bool{"acme": true}}, "Codex CLI", []string{"zed-tool"}},
		{"all disabled", nil, Config{DisabledTools: map[string]bool{"acme": true, "zed-tool": true, "codex-cli": true}}, "", nil},
		{"featured removed", newRegistry(zed), Config{}, "Codex CLI", []string{"zed-tool"}},
		{"featured renamed", newRegistry(custom("acme", "Editor", "acme"), zed), Config{}, "Editor", both},
		{"featured matched by another tool", newRegistry(acme, zed, taken), Config{}, "Codex CLI", []string{"zed-tool"}},
		{"other disabled", nil, Config{DisabledTools: map[string]bool{"zed-tool": true}}, "Acme", []string{"codex-cli"}},
		{"other excluded", newRegistry(acme, excluded), Config{}, "Acme", []string{"codex-cli"}},
		{"pin removed", nil, Config{}, "Acme", both},
		{"pin moved", nil, Config{Pin: "zed-tool"}, "Zed Tool", []string{"codex-cli", "acme"}},
		{"pin moved to a tool that is not running", nil, Config{Pin: "gemini-cli"}, "Acme", both},
		{"pin moved to a disabled tool", nil, Config{Pin: "zed-tool", DisabledTools: map[string]bool{"zed-tool": true}}, "Acme", []string{"codex-cli"}},
		{"pin moved and featured disabled", nil, Config{Pin: "zed-tool", DisabledTools: map[string]bool{"acme": true}}, "Zed Tool", []string{"codex-cli"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, processes := selector(t)
			reg := tc.reg
			if reg == nil {
				reg = s.registry
			}
			got := s.Select(processes).Under(reg, tc.config)
			var others []string
			for _, tool := range got.Others {
				others = append(others, tool.ID)
			}
			if got.Tool.DisplayName != tc.featured || got.None != (tc.featured == "") || !reflect.DeepEqual(others, tc.others) {
				t.Fatalf("got %q with %v, want %q with %v", got.Tool.DisplayName, others, tc.featured, tc.others)
			}
			s.Reconfigure(reg, tc.config)
			next := s.Select(processes)
			if next.Tool.ID == taken.ID || got.None {
				return // only a scan finds the new tool; off is up to Run
			}
			if !reflect.DeepEqual(got, next) {
				t.Errorf("got  %+v\nnext scan %+v", got, next)
			}
		})
	}

	// Only Windows lists idle tools, which may not be featured.
	s, processes := selector(t)
	d := s.Select(processes)
	idle := d.tools["zed-tool"]
	idle.featuredEligible = false
	d.tools["zed-tool"] = idle
	if got := d.Under(s.registry, Config{Pin: "zed-tool"}); got.Tool.ID != "acme" {
		t.Errorf("pin moved to an idle tool: featured %q, want acme", got.Tool.ID)
	}
	if got := d.Under(s.registry, Config{DisabledTools: map[string]bool{"acme": true, "codex-cli": true}}); !got.None {
		t.Errorf("only an idle tool is left: featured %q, want none", got.Tool.ID)
	}
}
