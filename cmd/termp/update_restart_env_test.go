package main

import (
	"slices"
	"testing"
)

func TestReplacementEnvNamesOnlyTheReplacedProcess(t *testing.T) {
	const right, stale = replacedPIDEnv + "=42", replacedPIDEnv + "=99999"
	for name, inherited := range map[string][]string{
		"none":       {"A=1", "B=2"},
		"stale":      {"A=1", stale, "B=2"},
		"correct":    {right, "A=1", "B=2"},
		"duplicates": {stale, "A=1", right, stale, "B=2", replacedPIDEnv + "="},
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := replacementEnv(inherited, 42), []string{"A=1", "B=2", right}; !slices.Equal(got, want) {
				t.Errorf("env = %q, want %q", got, want)
			}
		})
	}
}
