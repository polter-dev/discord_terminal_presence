package registry

import (
	"regexp"
	"slices"
	"strings"
)

// MaxMatchArgs is how many leading argv entries MatchProcess can read. The
// detector's no-match memo keys on exactly these and HasArguments, so the two
// must not diverge.
const MaxMatchArgs = 8

// HasArguments reports whether any argument after argv[0] is non-empty. It is
// the one fact MatchProcess takes from entries past MaxMatchArgs, so the memo
// keys on it too: a rewritten process title leaves no arguments (#837).
// splitProcessTitle and the memo key must both call it, so they cannot differ (#835).
func HasArguments(argv []string) bool {
	return len(argv) > 1 && slices.ContainsFunc(argv[1:], func(arg string) bool { return arg != "" })
}

// runtimeFlags describes the flags a language runtime accepts before its
// script. Flags not listed stand alone. Short fields hold single letters.
type runtimeFlags struct {
	shortValue, shortNoScript string
	shortScript               string // the rest of the argument, or the next one, is the script or module
	longValue, longNoScript   []string
	longScript                string
	shortOptional             string // optional value: ends the search unless = attaches it
	longOptional              string // the same, for a long flag
	v8Flags                   bool   // -word is one V8 flag, not bundled letters
}

var (
	// Node and Bun share a list, apart from what nodeFlags adds: any other flag
	// only one of them knows is an error in the other. From Node 22's option
	// table and Bun's Arguments.rs. -c only checks syntax in Node and has an
	// optional value in Bun, so without = it ends the search in both.
	bunFlags = runtimeFlags{
		shortValue: "rCdlFu", shortNoScript: "ep", shortOptional: "c",
		longValue: strings.Fields(`
			--allow-fs-read --allow-fs-write --build-snapshot-config --conditions
			--console-depth --cpu-prof-dir --cpu-prof-interval --cpu-prof-name --cwd
			--debug-port --define --diagnostic-dir --disable-proto --disable-warning
			--dns-result-order --drop --elide-lines --env-file --env-file-if-exists
			--experimental-config-file --experimental-default-type
			--experimental-loader --experimental-sea-config
			--experimental-test-isolation --extension-order --feature
			--fetch-preconnect --filter --heap-prof-dir --heap-prof-interval
			--heap-prof-name --heapsnapshot-near-heap-limit --heapsnapshot-signal
			--icu-data-dir --import --input-type --inspect-port --inspect-publish-uid
			--install --jsx-factory --jsx-fragment --jsx-import-source --jsx-runtime
			--loader --localstorage-file --main-fields --max-http-header-size
			--max-old-space-size-percentage
			--network-family-autoselection-attempt-timeout --openssl-config --origin
			--port --preload --redirect-warnings --report-dir --report-directory
			--report-filename --report-signal --require --secure-heap
			--secure-heap-min --security-revert --shell --snapshot-blob
			--stack-trace-limit --test-concurrency --test-coverage-branches
			--test-coverage-exclude --test-coverage-functions
			--test-coverage-include --test-coverage-lines --test-name-pattern
			--test-reporter --test-reporter-destination --test-shard
			--test-skip-pattern --test-timeout --title --tls-cipher-list --tls-keylog
			--trace-event-categories --trace-event-file-pattern
			--trace-require-module --tsconfig-override --unhandled-rejections
			--use-largepages --user-agent --v8-pool-size --watch-kill-signal
			--watch-path`),
		longNoScript: []string{"--eval", "--print", "--run"},
		longOptional: "--config",
	}
	// Bun runs the script after --check; Node only parses it.
	nodeFlags = func() runtimeFlags {
		f := bunFlags
		f.longNoScript = append([]string{"--check"}, f.longNoScript...)
		f.v8Flags = true
		return f
	}()
	denoFlags = runtimeFlags{
		shortValue: "cL",
		longValue: strings.Fields(`
			--cert --conditions --config --cpu-prof-dir --cpu-prof-interval
			--cpu-prof-name --ext --import --import-map --location --lock --log-level
			--minimum-dependency-age --preload --require --seed`),
	}
	perlFlags = runtimeFlags{shortValue: "IMm", shortNoScript: "eE"}
	phpFlags  = runtimeFlags{
		shortValue: "cdStz", shortNoScript: "rBREF", shortScript: "f",
		longValue: []string{"--php-ini", "--define", "--server", "--docroot", "--zend-extension"},
		longNoScript: strings.Fields(`
			--run --process-begin --process-code --process-end --process-file
			--rf --rfunction --rc --rclass --re --rextension --rz --rzendextension
			--ri --rextinfo`),
		longScript: "--file",
	}
	pythonFlags = runtimeFlags{
		shortValue: "WX", shortNoScript: "c", shortScript: "m",
		longValue: []string{"--check-hash-based-pycs"},
	}
	rubyFlags = runtimeFlags{
		shortValue: "rICE", shortNoScript: "e",
		longValue: strings.Fields(`
			--encoding --external-encoding --internal-encoding --enable --disable
			--dump`),
	}
)

var toolInterpreters = map[string]runtimeFlags{
	"bun":    bunFlags,
	"deno":   denoFlags,
	"node":   nodeFlags,
	"nodejs": nodeFlags,
	"perl":   perlFlags,
	"php":    phpFlags,
	"ruby":   rubyFlags,
}

var pythonInterpreterPattern = regexp.MustCompile(`^(python|pypy)(\d+(\.\d+)*t?)?$`) // t: free-threaded build

func toolInterpreterFlags(candidate string) (runtimeFlags, bool) {
	name := strings.ToLower(normalizeName(candidate))
	if pythonInterpreterPattern.MatchString(name) {
		return pythonFlags, true
	}
	flags, ok := toolInterpreters[name]
	return flags, ok
}

// entrypoint returns the script or module argv runs and the index of the
// argument that holds it, or 0 when it runs none, such as inline code. It only
// steps over leading flags, and leaves room for the subcommand within
// MaxMatchArgs.
func (f runtimeFlags) entrypoint(argv []string) (string, int) {
	at := func(i int) (string, int) {
		if i < min(len(argv), MaxMatchArgs-1) {
			return BoundIdentityField(argv[i]), i
		}
		return "", 0
	}
	for i := 1; ; i++ {
		arg, index := at(i)
		if index == 0 {
			return "", 0
		}
		if arg == "--" {
			return at(i + 1)
		}
		if len(arg) < 2 || arg[0] != '-' {
			return arg, i
		}
		if strings.HasPrefix(arg, "--") {
			name, value, attached := strings.Cut(arg, "=")
			name = strings.ReplaceAll(name, "_", "-") // Node accepts either
			switch {
			case slices.Contains(f.longNoScript, name),
				attached && name == f.longScript && value == "",
				!attached && name == f.longOptional:
				return "", 0
			case attached && name == f.longScript:
				return value, i
			case attached:
			case name == f.longScript:
				return at(i + 1)
			case slices.Contains(f.longValue, name):
				i++
			}
			continue
		}
		if f.v8Flags && len(arg) > 2 && arg != "-pe" { // Node's only bundle
			continue
		}
		// Short flags can be bundled, as in python -Im module.
	letters:
		for j, letter := range arg[1:] {
			last := j+2 == len(arg)
			switch {
			case strings.ContainsRune("=.:/", letter): // attached value, as in -R=path
				break letters
			case strings.ContainsRune(f.shortNoScript, letter),
				strings.ContainsRune(f.shortOptional, letter) && !strings.HasPrefix(arg[j+2:], "="):
				return "", 0
			case strings.ContainsRune(f.shortScript, letter):
				if last {
					return at(i + 1)
				}
				return arg[j+2:], i // attached, as in python -mmodule
			case strings.ContainsRune(f.shortValue, letter):
				if last {
					i++
				}
				break letters
			}
		}
	}
}
