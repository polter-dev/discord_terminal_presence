package detector

import (
	"cmp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestNoMatchKeyPinsEveryMatcherInput pins noMatchKey (#672): identities that
// share a key must get the same registry.MatchProcess answer, and forms whose
// answers differ must get different keys, so a weaker key fails here.
func TestNoMatchKeyPinsEveryMatcherInput(t *testing.T) {
	reg := testRegistry(t)
	py := func(argv ...string) Process {
		return Process{Name: "python3", Argv: append([]string{"python3"}, argv...)}
	}
	claude := func(argv ...string) Process {
		return Process{Name: "claude", Argv: append([]string{"claude"}, argv...)}
	}
	node := func(argv ...string) Process {
		return Process{Name: "node", Argv: append([]string{"node"}, argv...)}
	}
	cmd := func(cmdline string) Process { return Process{Name: "python3", Cmdline: cmdline} }

	// Pairs the matcher answers differently (claude-code vs excluded "daemon").
	differ := [][2]Process{
		{py("-m", "claude"), py("-m", "claude", "daemon")},                    // argv 3 vs 4
		{py("-m", "claude", "chat"), py("-m", "claude", "daemon")},            // subcommand at argv[3]
		{py("-m", "claude"), py("-m", "claude", "daemon", "x")},               // argv 3 vs 5
		{claude(), claude("daemon")},                                          // argv 1 vs 2
		{claude("a"), claude("daemon")},                                       // subcommand at argv[1]
		{cmd("python3 -m claude"), cmd("python3 -m claude daemon")},           // empty argv, Cmdline only
		{cmd("claude"), cmd("claude daemon")},                                 // empty argv, Cmdline only
		{node("--a", "--b", "--c", "x"), node("--a", "--b", "--c", "claude")}, // script behind flags
		{ // subcommand at the last argv entry the matcher reads
			node("--a", "--b", "--c", "--d", "--e", "claude", "chat"),
			node("--a", "--b", "--c", "--d", "--e", "claude", "daemon"),
		},
	}
	all := []Process{
		py("-m", "claude", "daemon", "x", "y"),
		claude("daemon", "a"),
		claude("daemon", "a", "b"),
		claude("daemon", "a", "b", "c"),
		// Past the matcher's reach: these share a key, so neither may match.
		node("--a", "--b", "--c", "--d", "--e", "--f", "--g", "x"),
		node("--a", "--b", "--c", "--d", "--e", "--f", "--g", "claude"),
	}
	match := func(p Process) string { return cmp.Or(matchID(reg, p), "(none)") }
	for _, pair := range differ {
		a, b := pair[0], pair[1]
		if match(a) == match(b) {
			t.Fatalf("table error: %q/%q and %q/%q both match %s", a.Argv, a.Cmdline, b.Argv, b.Cmdline, match(a))
		}
		if newNoMatchKey(a) == newNoMatchKey(b) {
			t.Errorf("%q/%q (%s) and %q/%q (%s) share a noMatchKey", a.Argv, a.Cmdline, match(a), b.Argv, b.Cmdline, match(b))
		}
		all = append(all, a, b)
	}
	for i, a := range all {
		for _, b := range all[i+1:] {
			if newNoMatchKey(a) == newNoMatchKey(b) && match(a) != match(b) {
				t.Errorf("share a key but match differently: %q/%q -> %s, %q/%q -> %s", a.Argv, a.Cmdline, match(a), b.Argv, b.Cmdline, match(b))
			}
		}
	}
}

// matchID is the uncached matcher answer for proc, or "" for no tool.
func matchID(reg *registry.Registry, proc Process) string {
	tool, _ := reg.MatchProcess(registry.ProcessInfo{Name: proc.Name, Exe: proc.Exe, Cmdline: proc.Cmdline, Argv0: proc.Argv0, Argv: proc.Argv})
	return tool.ID
}

// scannedProcess fills the identity fields from argv the way the listers do.
func scannedProcess(name, exe string, argv ...string) Process {
	return Process{Owned: true, Name: name, Exe: exe, Argv: argv,
		Argv0: boundIdentityField(argv[0]), Cmdline: boundIdentityField(strings.Join(argv, " "))}
}

// TestSelectorNoMatchMemoSeesLaterArguments covers #837: only an argument past
// registry.MaxMatchArgs, cut from the bounded command line, tells an ordinary
// process from one that rewrote its title.
func TestSelectorNoMatchMemoSeesLaterArguments(t *testing.T) {
	reg := testRegistry(t)
	title := "/usr/bin/python3 /usr/bin/tie-low postgres://" + strings.Repeat("a", registry.MaxIdentityFieldBytes)
	rewritten := append([]string{title}, make([]string, registry.MaxMatchArgs)...)
	ordinary := slices.Clone(rewritten)
	ordinary[registry.MaxMatchArgs] = "x"

	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	scanA := scannedProcess("python3.12", "/usr/bin/python3.12", ordinary...)
	scanB := scannedProcess("python3.12", "/usr/bin/python3.12", rewritten...)
	scanA.CreateTime, scanB.CreateTime = base, base

	fresh := NewSelector(reg, Config{ActivitySwitching: true}, &fakeClock{now: base})
	want := fresh.Select([]Process{scanB})
	selector := NewSelector(reg, Config{ActivitySwitching: true}, &fakeClock{now: base})
	first := selector.Select([]Process{scanA})
	if !first.None || want.Tool.ID != "tie-low" {
		t.Fatalf("setup: first scan = %q, fresh second scan = %q, want none and tie-low", first.Tool.ID, want.Tool.ID)
	}
	if got := selector.Select([]Process{scanB}); got.Tool.ID != want.Tool.ID {
		t.Errorf("second scan = %q (none %v), a fresh match gives %q", got.Tool.ID, got.None, want.Tool.ID)
	}
}

// TestNoMatchKeyDecidesTheMatch checks the memo's invariant (#672, #837) over a
// generated space: identities that share a noMatchKey get one matcher answer.
func TestNoMatchKeyDecidesTheMatch(t *testing.T) {
	reg, err := registry.NewWithCustom(registry.CustomTool{
		ID: "dbtool", DisplayName: "DB tool", Match: registry.CustomMatch{Name: "dbtool"}, Exclude: "^daemon$", Priority: 99,
	}, registry.CustomTool{
		ID: "titled", DisplayName: "Titled", Match: registry.CustomMatch{Regex: "(^|/)titled:"}, Priority: 98,
	})
	if err != nil {
		t.Fatal(err)
	}

	long := strings.Repeat("a", registry.MaxIdentityFieldBytes)
	notUTF8 := strings.Repeat("\xff", registry.MaxIdentityFieldBytes+1) // bounded to ""

	// Every empty or non-empty choice for up to MaxMatchArgs arguments, then
	// one unusual argument at each position of lists around and past the limit.
	var tails, single [][]string
	for n := range registry.MaxMatchArgs + 1 {
		for bits := range 1 << n {
			tail := make([]string, n)
			for i := range tail {
				if bits>>i&1 == 1 {
					tail[i] = "x"
				}
			}
			tails = append(tails, tail)
		}
	}
	for _, n := range []int{1, registry.MaxMatchArgs, 2 * registry.MaxMatchArgs} {
		for i := range n {
			for _, arg := range []string{"x", "claude", "daemon", " ", "\t", "\n", long + "b", long + "c", notUTF8} {
				tail := make([]string, n)
				tail[i] = arg
				tails = append(tails, tail)
			}
		}
	}

	for i := range registry.MaxMatchArgs + 3 {
		tail := make([]string, registry.MaxMatchArgs+3)
		tail[i] = "x"
		single = append(single, tail, tail[:i])
	}

	const python = "/usr/bin/python3.12"
	var programs []Process // Argv holds the leading arguments
	for _, argv := range [][]string{
		{"python3"},
		{"python3", "-m", "claude"},
		{"node", "--a", "--b", "--c", "--d", "--e", "claude"},
		{"/usr/bin/python3 /usr/bin/pgcli postgres://db.example/task"},
		{"/usr/bin/python3 /usr/bin/pgcli postgres://" + long},
		{"/usr/bin/python3 /usr/bin/dbtool daemon --x=1"},
		{"/usr/bin/python3 /usr/bin/dbtool --x=1"},
	} {
		programs = append(programs, Process{Name: "python3.12", Exe: python, Argv: argv})
	}
	for _, argv := range [][]string{ // a value attached to a flag (#891)
		{"bun", "-c=bunfig.toml"},
		{"bun", "-c=bunfig.toml", "claude"},
		{"bun", "--config=bunfig.toml", "claude"},
	} {
		programs = append(programs, Process{Name: "bun", Exe: "/opt/bun", Argv: argv})
	}
	programs = append(programs,
		Process{Name: "python3.12", Exe: "/opt/claude", Argv: []string{"python3"}},
		Process{Name: "claude", Exe: python, Argv: []string{"python3"}},
		Process{Name: "claude", Argv: []string{"claude"}},
		Process{Name: "dbtool", Exe: "/w/Code -old/dbtool", Argv: []string{"/w/Code -old/dbtool"}},
		Process{Name: "titled: a", Exe: "/opt/app", Argv: []string{"titled: a --x=1"}},
		Process{Name: "app", Exe: "/opt/app", Argv: []string{"app: titled: a /srv/titled: --x=1"}},
	)

	groups := make(map[noMatchKey][]Process)
	cmdlines := make(map[string]bool)
	identities := 0
	add := func(proc Process) {
		key := newNoMatchKey(proc)
		groups[key] = append(groups[key], proc)
		identities++
	}
	for _, program := range programs {
		tails := tails
		if len(program.Argv[0]) > len(long) {
			tails = single // slow to match
		}
		for _, tail := range tails {
			proc := scannedProcess(program.Name, program.Exe, slices.Concat(program.Argv, tail)...)
			add(proc)
			// The listers can also fail to read any of these on their own.
			noCmdline, noArgv0 := proc, proc
			noCmdline.Cmdline, noArgv0.Argv0 = "", ""
			add(noCmdline)
			add(noArgv0)
			if cmdline := program.Name + program.Exe + proc.Cmdline; !cmdlines[cmdline] {
				cmdlines[cmdline] = true
				add(Process{Name: program.Name, Exe: program.Exe, Cmdline: proc.Cmdline})
				add(Process{Name: program.Name, Exe: program.Exe, Cmdline: proc.Cmdline, Argv: []string{""}})
			}
		}
	}

	shared, conflicts := 0, 0
	for _, group := range groups {
		if len(group) == 1 {
			continue
		}
		shared++
		want := matchID(reg, group[0])
		for _, proc := range group[1:] {
			if got := matchID(reg, proc); got != want {
				if conflicts++; conflicts <= 3 {
					t.Errorf("name %q exe %q: argument lists of %d and %d entries share a key but match %q and %q",
						proc.Name, proc.Exe, len(group[0].Argv), len(proc.Argv), want, got)
				}
				break
			}
		}
	}
	t.Logf("%d identities, %d keys, %d shared by several identities, %d with different answers", identities, len(groups), shared, conflicts)
	if shared == 0 {
		t.Error("no two identities share a key, so nothing was checked")
	}
}
