package main

import (
	"strings"
	"testing"
)

func TestCompletionVerboseBeforeUninstall(t *testing.T) {
	if err := completion([]string{"-v", "uninstall"}); err != nil {
		t.Fatalf("completion -v uninstall: %v", err)
	}
}

func TestFishCompletionOmitsVerboseForCommandsThatRejectIt(t *testing.T) {
	script, err := completionScript("fish")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(script, "\n") {
		if !strings.Contains(line, "-l verbose") {
			continue
		}
		if !strings.Contains(line, "__fish_seen_subcommand_from ") || strings.Contains(line, "not __fish_seen_subcommand_from") {
			continue
		}
		if strings.Contains(line, "autostart; and __fish_seen_subcommand_from status") || strings.Contains(line, "config; and __fish_seen_subcommand_from init") {
			continue
		}
		for _, cmd := range []string{"install", "uninstall", "disable", "enable", "autostart", "config"} {
			for _, word := range strings.Fields(line) {
				if word == cmd {
					t.Errorf("fish completion offers --verbose for %s: %s", cmd, line)
				}
			}
		}
	}
}
