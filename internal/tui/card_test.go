package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

func TestRenderCard(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 30, 0, 0, time.UTC)
	start := now.Add(-(12*time.Minute + 34*time.Second))

	tests := []struct {
		name    string
		state   CardState
		want    []string
		wantNot []string
	}{
		{
			name: "featured tool",
			state: CardState{
				Connected: true,
				Now:       now,
				Activity: &presence.Activity{
					Details:        "Using nvim",
					State:          "With lazygit",
					LargeImage:     presence.Image{Text: "Neovim", Key: "nvim"},
					SmallImage:     presence.Image{Text: "lazygit", Key: "lazygit"},
					StartTimestamp: &start,
					Buttons:        []presence.Button{{Label: "Docs", URL: "https://example.test/docs"}},
				},
			},
			want: []string{
				"● discord: connected",
				"Neovim",
				"[image: nvim]",
				"With lazygit",
				"Using nvim",
				"elapsed: 12:34",
				"small image: [image: lazygit]",
				"buttons: Docs",
			},
			wantNot: []string{"[image: Neovim]"},
		},
		{
			name: "idle",
			state: CardState{
				Connected: false,
				Now:       now,
			},
			want: []string{
				"○ discord: not running",
				"idle - no tool detected",
			},
			wantNot: []string{"elapsed:"},
		},
		{
			name: "hour timer and url image",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					Details:        "Using Codex CLI",
					LargeImage:     presence.Image{Text: "Codex CLI", URL: "https://example.test/codex.png"},
					StartTimestamp: ptrTime(now.Add(-(time.Hour + 2*time.Minute + 3*time.Second))),
				},
			},
			want:    []string{"Codex CLI", "[image: codex]", "elapsed: 1:02:03"},
			wantNot: []string{"[image: Codex CLI]", "https://example.test/codex.png", "With "},
		},
		{
			name: "image key without display name",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					Details:    "Using ghostty",
					LargeImage: presence.Image{Key: "ghostty"},
				},
			},
			want:    []string{"unknown tool", "[image: ghostty]", "Using ghostty"},
			wantNot: []string{"elapsed:"},
		},
		{
			name: "image name derived from url",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					LargeImage: presence.Image{URL: "https://unpkg.com/@lobehub/icons-static-png@1.91.0/dark/claude-color.png"},
				},
			},
			want:    []string{"[image: claude-color]"},
			wantNot: []string{"https://unpkg.com"},
		},
		{
			name: "missing image",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					Name:       "Ignored Name",
					LargeImage: presence.Image{Text: "No Logo"},
				},
			},
			want:    []string{"No Logo"},
			wantNot: []string{"Ignored Name", "[image"},
		},
		{
			name: "generic image placeholder",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					LargeImage: presence.Image{URL: "https://example.test/"},
				},
			},
			want:    []string{"[image]"},
			wantNot: []string{"https://example.test"},
		},
		{
			name: "recent detections",
			state: CardState{
				Now:    now,
				Recent: []RecentDetection{{Name: "nvim", At: now.Add(-3 * time.Second)}},
			},
			want: []string{"recent detections", "nvim  3s ago"},
		},
		{
			name: "unsafe terminal text",
			state: CardState{
				Now: now,
				Activity: &presence.Activity{
					Details:    "safe\u200fevil",
					LargeImage: presence.Image{Text: "\x1b]0;title\x07Neovim"},
				},
			},
			want:    []string{"Neovim", "safeevil"},
			wantNot: []string{"\x1b", "\x07", "\u200f"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderCard(tt.state, DefaultCardStyles())
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Fatalf("RenderCard() missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range tt.wantNot {
				if strings.Contains(got, unwanted) {
					t.Fatalf("RenderCard() contains %q:\n%s", unwanted, got)
				}
			}
		})
	}
}

// The activity comes from the real presence mapping so the preview cannot drift
// from the header Discord receives when display.tool_name is off (#698).
func TestRenderCardToolNameOffShowsPublishedName(t *testing.T) {
	options := presence.DefaultDisplayOptions()
	options.ToolName = false
	options.FallbackMessage = "Working on something"
	activity, ok := presence.ActivityFromDetection(detector.Detection{
		Tool:   registry.Tool{ID: "secret", DisplayName: "Secret Tool", ImageKey: "secret_key"},
		Others: []registry.Tool{{ID: "other", DisplayName: "Other Tool", ImageKey: "other_key"}},
	}, options)
	if !ok {
		t.Fatal("ActivityFromDetection() returned no activity")
	}

	got := RenderCard(CardState{Activity: &activity}, DefaultCardStyles())
	if !strings.Contains(got, presence.AppName) {
		t.Errorf("RenderCard() missing published name %q:\n%s", presence.AppName, got)
	}
	for _, unwanted := range []string{"unknown tool", "Secret Tool", "secret_key", "Other Tool", "other_key", "image"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("RenderCard() contains %q:\n%s", unwanted, got)
		}
	}
}

func ptrTime(t time.Time) *time.Time {
	return &t
}
