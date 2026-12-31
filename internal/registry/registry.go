package registry

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

const (
	MaxButtonCount       = 2
	MaxButtonLabelLength = 32
	MaxButtonURLLength   = 512
	MaxToolIDLength      = 64
	MinDisplayNameLength = 2
	MaxDisplayNameLength = 128
	MaxImageValueLength  = 256

	// MaxIdentityFieldBytes is the shared byte cap for process identity
	// surfaces. Sharing the bound with the detector keeps eagerly bounded
	// fields and registry-derived argv surfaces identical in both byte limit
	// and UTF-8 truncation behavior.
	MaxIdentityFieldBytes = 4096

	// MaxCustomRegexLength bounds a user-supplied match/exclude regex's raw
	// length before it is compiled. RE2 rules out catastrophic backtracking
	// (checked, not assumed, for #577), but match cost is still
	// O(len(input) x len(program)), and the compiled program's size scales
	// with pattern length: #577 measured a 240-byte value expanding to a
	// roughly 4000-state program, costing about 44ms per process, per scan,
	// against a long process identity string. Repeat counts still expand a
	// short pattern, so MaxCustomRegexCost bounds the program itself (#829).
	// Built-in catalog regexes go through the same caps.
	MaxCustomRegexLength = 200

	// MaxCustomRegexCost bounds one regex, and MaxCustomRegexTotal all custom
	// tools of a config together (#829). The unit is about one instruction of
	// the compiled program, which takes up to about 1 KB to build;
	// regexParseCost and regexSize convert the other costs to it.
	MaxCustomRegexCost  = 25_000
	MaxCustomRegexTotal = 100_000

	// IconSourceSimpleIcons resolves a Simple Icons slug to a raster PNG. Discord activity
	// images must be raster (PNG/JPG); Simple Icons ships SVG, so it is rendered to PNG
	// on the fly through the free wsrv.nl image proxy (brand-colored by default).
	IconSourceSimpleIcons = "simpleicons"
	IconSourceLobeHub     = "lobehub"
	IconSourceURL         = "url"
	IconSourceKey         = "key"

	simpleIconsURLTemplate = "https://wsrv.nl/?url=cdn.simpleicons.org/%s&output=png&w=256&h=256"
	lobehubURLTemplate     = "https://unpkg.com/@lobehub/icons-static-png@1.91.0/dark/%s.png"

	// GenericLogoURL is termp's own raster mark, used as the fallback so a tool is never blank.
	GenericLogoURL = "https://termp.polter.sh/discord-app-icon.png"
)

//go:embed catalog.json
var catalogJSON []byte

var shellInterpreterNames = map[string]struct{}{
	"bash":       {},
	"sh":         {},
	"zsh":        {},
	"fish":       {},
	"dash":       {},
	"ash":        {},
	"ksh":        {},
	"csh":        {},
	"tcsh":       {},
	"cmd":        {},
	"powershell": {},
	"pwsh":       {},
}

// Button is a Discord activity button definition owned by a tool entry.
type Button struct {
	Label string
	URL   string
}

// MatchSpec describes how a tool matches process identity fields.
type MatchSpec struct {
	Name  string
	Regex string

	compiled              *regexp.Regexp
	runtimeExeEntrypoints []string // built-ins only, see catalogMatch
}

// ProcessInfo is the registry's view of a process for matching.
type ProcessInfo struct {
	Name    string
	Exe     string
	Cmdline string
	Argv0   string
	Argv    []string
}

// Tool is a known terminal tool entry.
type Tool struct {
	ID          string
	DisplayName string
	Match       MatchSpec
	Exclude     string
	ImageKey    string
	ImageURL    string
	IconSlug    string
	IconSource  string
	Priority    int
	Buttons     []Button

	compiledExclude *regexp.Regexp
	order           int
}

// CustomMatch is the config-facing match shape for future TOML loading.
type CustomMatch struct {
	Name  string
	Regex string
}

// CustomTool is the config-facing shape for user-defined tool entries.
type CustomTool struct {
	ID          string
	DisplayName string
	Match       CustomMatch
	Exclude     string
	ImageKey    string
	ImageURL    string
	IconSlug    string
	IconSource  string
	Priority    int
	Buttons     []Button
}

// Registry stores compiled tool matchers in deterministic order.
type Registry struct {
	tools []Tool
}

// processIdentity contains only values derived from a single process. Keep its
// identities raw: exact-name matching and regex/exclude matching intentionally
// apply their existing normalization at different points.
type processIdentity struct {
	identities       []string
	subcommand       string
	runtimeExe       string // the runtime's resolved file, when argv0 is another path to it
	entrypoint       string // what that runtime runs, by base name
	shellInterpreter bool
}

// BoundIdentityField truncates a process identity to MaxIdentityFieldBytes
// without splitting a multi-byte UTF-8 rune.
func BoundIdentityField(s string) string {
	if len(s) <= MaxIdentityFieldBytes {
		return s
	}
	b := s[:MaxIdentityFieldBytes]
	for len(b) > 0 {
		r, size := utf8.DecodeLastRuneInString(b)
		if r != utf8.RuneError || size != 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return strings.Clone(b) // a plain slice keeps all of s in memory
}

// New returns a registry containing built-ins plus custom tool overrides/extensions.
func New(custom ...Tool) (*Registry, error) {
	tools, err := builtinTools()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]int, len(tools)+len(custom))
	for i := range tools {
		byID[tools[i].ID] = i
	}

	for _, tool := range custom {
		if idx, ok := byID[tool.ID]; ok {
			tool.order = tools[idx].order
			tools[idx] = tool
			continue
		}
		tool.order = len(tools)
		byID[tool.ID] = len(tools)
		tools = append(tools, tool)
	}

	return newFromTools(tools)
}

// NewWithCustom converts config-facing tools into runtime tool entries.
func NewWithCustom(custom ...CustomTool) (*Registry, error) {
	tools := make([]Tool, 0, len(custom))
	var budget RegexBudget
	for i, customTool := range custom {
		if err := budget.ValidateCustomTool(customTool); err != nil {
			return nil, fmt.Errorf("custom_tools[%d]: %w", i, err)
		}
		tools = append(tools, Tool{
			ID:          customTool.ID,
			DisplayName: customTool.DisplayName,
			Match: MatchSpec{
				Name:  customTool.Match.Name,
				Regex: customTool.Match.Regex,
			},
			Exclude:    customTool.Exclude,
			ImageKey:   customTool.ImageKey,
			ImageURL:   customTool.ImageURL,
			IconSlug:   customTool.IconSlug,
			IconSource: customTool.IconSource,
			Priority:   customTool.Priority,
			Buttons:    append([]Button(nil), customTool.Buttons...),
		})
	}
	return New(tools...)
}

// firstDisallowedRune returns the rune-offset position and codepoint of the
// first terminal escape byte, C0/C1 control character, or Unicode bidi
// formatting control in value — the same class terminaltext.Sanitize strips
// at rendering boundaries. There is no legitimate use for a control
// character in Discord-facing display text, so config load rejects it
// outright rather than silently stripping or truncating it (see #419).
// Rejecting a bidi formatting control (e.g. U+200F RIGHT-TO-LEFT MARK) is a
// deliberate anti-spoofing decision, not an accident of reusing the same
// stripper terminal rendering uses; controlCharacterError names the actual
// codepoint so a legitimate RTL display name isn't told it contains a
// "control character" when what it actually contains is a bidi mark.

// RegexBudget adds up what the regexes of one config's custom tools cost. The
// zero value is ready to use.
type RegexBudget struct{ spent int }

// check validates a user-supplied match/exclude regex and charges its cost,
// without compiling it.
//
// Beyond a syntax error it rejects an overlong pattern (#577) and one whose
// compiled program, or the sum over all tools, would be too large (#829). It
// parses the value on its own, without the ignoreCase wrapper that
// compileUserRegex adds, because a value such as "a)|(.*" is valid only by closing the
// wrapper's paren (#577).
func (b *RegexBudget) check(field, value string) error {
	if utf8.RuneCountInString(value) > MaxCustomRegexLength {
		return fmt.Errorf("%s must be at most %d characters", field, MaxCustomRegexLength)
	}
	errTotal := fmt.Errorf("%s is too complex: the regexes of all custom tools together exceed the limit of %d program steps", field, MaxCustomRegexTotal)
	cost := regexParseCost(value)
	quotes := strings.Contains(value, `\Q`)
	if quotes {
		cost *= 2 // it is parsed twice below
	}
	if b.spent+cost > MaxCustomRegexTotal {
		return errTotal
	}
	parsed, err := syntax.Parse(value, syntax.Perl)
	if err == nil && quotes { // an unclosed \Q also quotes the wrapper's paren
		_, err = syntax.Parse(ignoreCase(value), syntax.Perl)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	cost += regexSize(parsed)
	if cost > MaxCustomRegexCost {
		return fmt.Errorf("%s is too complex: it exceeds the limit of %d program steps; use smaller repeat counts", field, MaxCustomRegexCost)
	}
	b.spent += cost
	if b.spent > MaxCustomRegexTotal {
		return errTotal
	}
	return nil
}

func ignoreCase(value string) string { return "(?i:" + value + ")" }

// maxFoldRune is the last rune with another case; regexp/syntax folds the case
// of a range one rune at a time up to it.
const maxFoldRune = 0x1e943

// regexParseCost is the cost of a regex that its parsed tree does not show,
// read from the source so that it is known before parsing. It may be too high,
// never much too low.
func regexParseCost(value string) int {
	value = strings.ReplaceAll(value, `\\`, "/") // an escaped backslash escapes nothing
	// Each \p copies a table of up to 1300 runes.
	cost := len(value)/2 + 200*(strings.Count(value, `\p`)+strings.Count(value, `\P`))
	// Any hyphen after a bracket can be a range.
	for i := strings.IndexByte(value, '['); i >= 0 && i+1 < len(value); i++ {
		if value[i] != '-' {
			continue
		}
		low, _ := utf8.DecodeLastRuneInString(value[:i])
		if low == '}' { // the end of \x{...}
			low = 0
		}
		high, _ := utf8.DecodeRuneInString(value[i+1:])
		if hex, ok := strings.CutPrefix(value[i+1:], `\x{`); ok {
			hex, _, _ = strings.Cut(hex, "}")
			n, _ := strconv.ParseUint(hex, 16, 32)
			high = rune(n)
		} else if high == '\\' {
			high = 0o777 // the highest octal escape
		}
		cost += 1 + int(max(0, min(high, maxFoldRune)-low))/32
	}
	return cost
}

// regexShape describes the program a parsed regex compiles to.
type regexShape struct {
	steps   int // instructions, with every copy a repeat count makes
	choices int // branches among them
	empties int // the most steps that read no character between two that do
	runes   int // characters and range ends, without copies
}

// add counts re as written copies times, which is how the compiler expands a
// repeat count. It reports whether re can match the empty string.
func (s *regexShape) add(re *syntax.Regexp, copies int) bool {
	before, n := s.empties, 1
	switch re.Op {
	case syntax.OpLiteral:
		s.steps += copies * len(re.Rune)
		s.runes += 2
		return false
	case syntax.OpCharClass:
		s.steps += copies * (1 + len(re.Rune)/80)
		s.runes += len(re.Rune)
		return false
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		s.steps += copies
		s.runes += 4
		return false
	case syntax.OpCapture:
		s.steps += copies
		s.empties += 2
	case syntax.OpAlternate:
		s.steps += copies * len(re.Sub)
		s.choices += copies * len(re.Sub)
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		s.steps += copies // x* compiles to (?:x+)? if x can be empty
		s.choices += copies
	case syntax.OpRepeat:
		n = max(1, re.Min, re.Max)
		s.choices += copies * max(1, re.Max-re.Min)
		copies *= n
	case syntax.OpConcat:
	default: // an assertion such as ^ or \b, or nothing
		s.empties++
	}
	s.steps += copies

	all, some := true, false
	for _, sub := range re.Sub {
		empty := s.add(sub, copies)
		all, some = all && empty, some || empty
	}
	if all {
		s.empties += (s.empties - before) * (n - 1)
	}
	return all || re.Op == syntax.OpStar || re.Op == syntax.OpQuest ||
		re.Op == syntax.OpAlternate && some || re.Op == syntax.OpRepeat && re.Min == 0
}

// regexSize estimates the cost of compiling re without doing it.
func regexSize(re *syntax.Regexp) int {
	var s regexShape
	s.add(re, 1)
	first := re
	for first.Op == syntax.OpConcat || first.Op == syntax.OpPlus || first.Op == syntax.OpRepeat {
		first = first.Sub[0]
	}
	if first.Op == syntax.OpBeginText {
		// For a program of up to 1000 instructions that starts with ^, package
		// regexp also lists, at every choice, the characters that can come next,
		// and copies the list for every empty step before them ("onepass").
		s.steps += min(s.choices+1, 1000) * min(s.empties+5, 1000) * s.runes / 200
	}
	return s.steps
}

// compileUserRegex checks and compiles one match/exclude regex the way
// registry matching uses it: wrapped to ignore case.
func compileUserRegex(field, value string) (*regexp.Regexp, error) {
	if err := new(RegexBudget).check(field, value); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(ignoreCase(value))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return re, nil
}

func firstDisallowedRune(value string) (position int, r rune, found bool) {
	for _, candidate := range value {
		if terminaltext.IsControlOrBidi(candidate) {
			return position, candidate, true
		}
		position++
	}
	return 0, 0, false
}

// controlCharacterError names the offending codepoint and its position so a
// user does not have to guess which of "control character" or "bidi
// formatting control" they actually typed.
func controlCharacterError(field string, r rune, position int) error {
	return fmt.Errorf("%s must not contain control characters (found U+%04X at position %d)", field, r, position)
}

// ValidateButtons enforces Discord's Rich Presence button constraints.
func ValidateButtons(buttons []Button) error {
	if len(buttons) > MaxButtonCount {
		return fmt.Errorf("buttons must contain at most %d entries", MaxButtonCount)
	}
	for i, button := range buttons {
		labelLength := utf8.RuneCountInString(button.Label)
		if labelLength == 0 {
			return fmt.Errorf("buttons[%d].label must not be empty", i)
		}
		if labelLength > MaxButtonLabelLength {
			return fmt.Errorf("buttons[%d].label must be at most %d characters", i, MaxButtonLabelLength)
		}
		if position, r, found := firstDisallowedRune(button.Label); found {
			return controlCharacterError(fmt.Sprintf("buttons[%d].label", i), r, position)
		}
		if utf8.RuneCountInString(button.URL) > MaxButtonURLLength {
			return fmt.Errorf("buttons[%d].url must be at most %d characters", i, MaxButtonURLLength)
		}
		if err := ValidateHTTPURL(button.URL); err != nil {
			return fmt.Errorf("buttons[%d].url %w", i, err)
		}
	}
	return nil
}

// ValidateCustomTool checks one tool on its own.
func ValidateCustomTool(tool CustomTool) error {
	return new(RegexBudget).ValidateCustomTool(tool)
}

// ValidateCustomTool bounds config-facing fields that can reach Discord, and
// what the regexes of every tool passed to the same budget cost together.
func (b *RegexBudget) ValidateCustomTool(tool CustomTool) error {
	if utf8.RuneCountInString(tool.ID) > MaxToolIDLength {
		return fmt.Errorf("id must be at most %d characters", MaxToolIDLength)
	}
	displayNameLength := utf8.RuneCountInString(tool.DisplayName)
	if displayNameLength < MinDisplayNameLength {
		return fmt.Errorf("display_name must be at least %d characters", MinDisplayNameLength)
	}
	if displayNameLength > MaxDisplayNameLength {
		return fmt.Errorf("display_name must be at most %d characters", MaxDisplayNameLength)
	}
	if position, r, found := firstDisallowedRune(tool.DisplayName); found {
		return controlCharacterError("display_name", r, position)
	}
	if tool.Match.Regex != "" {
		if err := b.check("match.regex", tool.Match.Regex); err != nil {
			return err
		}
	}
	if tool.Exclude != "" {
		if err := b.check("exclude", tool.Exclude); err != nil {
			return err
		}
	}
	// Checked before resolveIcon, whose URL escaping would hide these characters.
	// Surrounding whitespace is ignored because resolveIcon trims it.
	if position, r, found := firstDisallowedRune(strings.TrimSpace(tool.IconSlug)); found {
		return controlCharacterError("icon_slug", r, position)
	}
	resolved := Tool{
		ImageKey:   tool.ImageKey,
		ImageURL:   tool.ImageURL,
		IconSlug:   tool.IconSlug,
		IconSource: tool.IconSource,
	}
	resolveIcon(&resolved)
	imageKeyField := "resolved image_key"
	if tool.ImageKey != "" {
		imageKeyField = "image_key"
	}
	imageURLField := "resolved image_url"
	if tool.ImageURL != "" {
		imageURLField = "image_url"
	}
	if utf8.RuneCountInString(resolved.ImageKey) > MaxImageValueLength {
		return fmt.Errorf("%s must be at most %d characters", imageKeyField, MaxImageValueLength)
	}
	// image_url is validated as an absolute HTTP(S) URL below, which since
	// #444 also rejects control, C1, and bidi runes explicitly — url.ParseRequestURI
	// alone rejects only raw ASCII controls, and that gap let U+202E through to
	// the wire. image_key still needs its own check here: it is free text with no
	// URL parse step at all (#422 review — this was the one field
	// ValidateCustomTool did not gate, and it reached the wire unsanitized).
	if position, r, found := firstDisallowedRune(resolved.ImageKey); found {
		return controlCharacterError(imageKeyField, r, position)
	}
	if utf8.RuneCountInString(resolved.ImageURL) > MaxImageValueLength {
		return fmt.Errorf("%s must be at most %d characters", imageURLField, MaxImageValueLength)
	}
	if resolved.ImageURL != "" {
		if err := ValidateHTTPURL(resolved.ImageURL); err != nil {
			return fmt.Errorf("%s %w", imageURLField, err)
		}
	}
	if err := ValidateButtons(tool.Buttons); err != nil {
		return err
	}
	return nil
}

// ValidateHTTPURL requires an absolute HTTP or HTTPS URL. url.ParseRequestURI
// rejects ASCII control characters but nothing else, so it does not by itself
// stop a C1 control or a Unicode bidi formatting control (e.g. U+202E
// RIGHT-TO-LEFT OVERRIDE) from reaching the wire in an image or button URL,
// where it could make the visible link text read differently from the
// address it resolves to (#444). normalizeActivity deliberately does not
// sanitize URLs — sanitizing one would corrupt it — so this config-load
// check is the only defence, and it rejects rather than strips: silently
// rewriting a URL is worse than refusing it.
//
// The error is worded to follow the name of the field that holds the URL.
func ValidateHTTPURL(value string) error {
	errInvalid := errors.New("must be a valid absolute http/https URL")
	parsed, err := url.ParseRequestURI(value)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errInvalid
	}
	if _, _, found := firstDisallowedRune(value); found {
		return errInvalid
	}
	// Hostname is percent-decoded, so an escaped character is caught here too.
	for _, r := range parsed.Hostname() {
		// net/url lets an ASCII space through only in an IPv6 zone, where Windows uses it.
		if r != ' ' && (unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || terminaltext.IsControlOrBidi(r)) {
			return fmt.Errorf("host must not contain whitespace or invisible characters (found U+%04X)", r)
		}
	}
	if port := parsed.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return errors.New("port must be from 1 to 65535")
		}
	}
	return nil
}

// Tools returns a copy of the registry entries.
func (r *Registry) Tools() []Tool {
	tools := make([]Tool, len(r.tools))
	for i, tool := range r.tools {
		tools[i] = tool.withoutPrivateFields()
	}
	return tools
}

// Match returns the highest-priority matching tool for an executable name.
func (r *Registry) Match(name string) (Tool, bool) {
	return r.MatchProcess(ProcessInfo{Name: name})
}

// MatchProcess returns the highest-priority matching tool for process identity fields.
func (r *Registry) MatchProcess(process ProcessInfo) (Tool, bool) {
	tool, ok := r.matchProcess(splitProcessTitle(process, false))
	// With arguments, neither call splits argv0, so the answer would be the same.
	if !ok && !HasArguments(process.Argv) && titleArgument.MatchString(process.Argv0) {
		tool, ok = r.matchProcess(splitProcessTitle(process, true))
	}
	return tool, ok
}

func (r *Registry) matchProcess(process ProcessInfo) (Tool, bool) {
	var (
		best Tool
		ok   bool
	)
	identity := processIdentityForMatch(process)

	for _, tool := range r.tools {
		if !tool.matchesProcess(identity) {
			continue
		}
		if !ok || compareTools(tool, best) > 0 {
			best = tool
			ok = true
		}
	}

	return best.withoutPrivateFields(), ok
}

func newFromTools(tools []Tool) (*Registry, error) {
	compiled := make([]Tool, len(tools))
	copy(compiled, tools)

	for i := range compiled {
		if compiled[i].order == 0 && i > 0 {
			compiled[i].order = i
		}
		compiled[i].Buttons = append([]Button(nil), compiled[i].Buttons...)
		resolveIcon(&compiled[i])
		if compiled[i].Match.Regex != "" {
			re, err := compileUserRegex("match.regex", compiled[i].Match.Regex)
			if err != nil {
				return nil, err
			}
			compiled[i].Match.compiled = re
		}
		if compiled[i].Exclude != "" {
			re, err := compileUserRegex("exclude", compiled[i].Exclude)
			if err != nil {
				return nil, err
			}
			compiled[i].compiledExclude = re
		}
	}

	sort.SliceStable(compiled, func(i, j int) bool {
		return compiled[i].order < compiled[j].order
	})

	return &Registry{tools: compiled}, nil
}

func (t Tool) matchesProcess(identity processIdentity) bool {
	if identity.shellInterpreter {
		return false
	}

	matched := false

	if t.Match.Name != "" {
		matchName := normalizeName(t.Match.Name)
		for _, candidate := range identity.identities {
			if strings.EqualFold(normalizeName(candidate), matchName) {
				matched = true
				break
			}
		}
	}

	if !matched && t.Match.compiled != nil {
		for _, candidate := range identity.identities {
			if len(t.Match.runtimeExeEntrypoints) > 0 && candidate == identity.runtimeExe &&
				!slices.ContainsFunc(t.Match.runtimeExeEntrypoints, func(name string) bool {
					return strings.EqualFold(name, identity.entrypoint)
				}) {
				continue
			}
			// Catalog regexes are written with Unix separators; normalize Windows paths.
			if t.Match.compiled.MatchString(strings.ReplaceAll(candidate, `\`, "/")) {
				matched = true
				break
			}
		}
	}
	if !matched {
		return false
	}

	if t.compiledExclude != nil {
		excludeSurfaces := identity.identities
		if identity.subcommand != "" {
			excludeSurfaces = append(append([]string(nil), identity.identities...), identity.subcommand)
		}
		for _, surface := range excludeSurfaces {
			if t.compiledExclude.MatchString(strings.ReplaceAll(surface, `\`, "/")) {
				return false
			}
		}
	}
	return true
}

// titleArgument finds the first word of a joined command line that is clearly
// an argument: an absolute path, a flag, a URI or a key=value pair. Other words
// may belong to a directory name with spaces.
var titleArgument = regexp.MustCompile(`\s+(?:/|-\S|\S*(?:://|=))`)

// optionWord matches a word that is an option or key=value pair, not part of a
// folder name such as "Code -old/venv" or "Code (v=2)/venv".
var optionWord = regexp.MustCompile(`^(?:-[^/]+$|-\w/|-*[\w-]+=)`)

var titleWord = regexp.MustCompile(`\S+`)

// pathEnd returns where the path that starts text ends, given that its folders
// can contain spaces and that other arguments can follow it. If longest is set,
// an option does not end the path: "/w/Code -old stuff/tool" and
// "/w/tool -f conf/name" have the same form.
func pathEnd(text string, longest bool) int {
	end, inBin, option := 0, false, false
	for i, loc := range titleWord.FindAllStringIndex(text, -1) {
		word := text[loc[0]:loc[1]]
		bin := strings.Contains(word, "/bin/")
		if i > 0 {
			if word[0] == '/' || strings.Contains(word, "://") || strings.Contains(word, "=/") {
				break
			}
			option = option || optionWord.MatchString(word)
			// After an option, only the bin folder every installed script
			// has shows that the path goes on.
			if !strings.Contains(word, "/") || (option && !longest && (inBin || !bin)) {
				continue
			}
		}
		end = loc[1]
		inBin = inBin || bin
	}
	return end
}

// splitProcessTitle undoes setproctitle, which joins argv into argv0. Without
// this, the last path segment of an argument is read as the program's name (#690).
func splitProcessTitle(process ProcessInfo, longestPath bool) ProcessInfo {
	title := strings.TrimSpace(process.Argv0)
	loc := titleArgument.FindStringIndex(title)
	// A folder such as "Code -old" looks the same in an untouched argv0, but
	// setproctitle blanks the other entries and the title starts with the program.
	if loc == nil || HasArguments(process.Argv) {
		return process
	}
	program := title[:max(loc[0], pathEnd(title, longestPath))]
	for !titleNamesProgram(program, cmp.Or(process.Exe, process.Name)) {
		// Words after the program can lack any mark, such as a relative script.
		space := strings.LastIndex(program, " ")
		if space < 0 {
			return process
		}
		program = program[:space]
	}
	if normalizeName(process.Name) == normalizeName(title) {
		process.Name = program // macOS takes a long name from argv0.
	}
	process.Argv0 = program
	process.Argv = append([]string{program}, strings.Fields(title[len(program):])...)

	if flags, ok := toolInterpreterFlags(program); ok {
		script, index := flags.entrypoint(process.Argv)
		if index > 0 && script == process.Argv[index] {
			tail := strings.Join(process.Argv[index:], " ")
			end := pathEnd(tail, longestPath)
			process.Argv = append(append(process.Argv[:index:index], tail[:end]), strings.Fields(tail[end:])...)
		}
	}
	return process
}

// titleNamesProgram reports whether program is how a title names exe: the same
// name, "nginx: master process" for nginx, or python for python3.12.
func titleNamesProgram(program, exe string) bool {
	program, exe = strings.ToLower(normalizeName(program)), strings.ToLower(normalizeName(exe))
	if program == "" || exe == "" {
		return false
	}
	_, runtime := toolInterpreterFlags(program)
	return program == exe || strings.HasPrefix(program, exe+":") ||
		(runtime && (strings.HasPrefix(program, exe) || strings.HasPrefix(exe, program)))
}

func processIdentityForMatch(process ProcessInfo) processIdentity {
	if isShellInterpreterProcess(process) {
		return processIdentity{shellInterpreter: true}
	}
	identities, subcommand := processMatchIdentity(process)
	runtimeExe, entrypoint := "", ""
	if flags, ok := toolInterpreterFlags(BoundIdentityField(process.Argv0)); ok && process.Argv0 != process.Exe {
		runtimeExe = process.Exe
		entrypoint, _ = flags.entrypoint(process.Argv)
	}
	return processIdentity{
		identities: identities,
		subcommand: subcommand,
		runtimeExe: runtimeExe,
		entrypoint: normalizeName(entrypoint),
	}
}

func processMatchIdentity(process ProcessInfo) ([]string, string) {
	argv := process.Argv
	cmdlineArgv0 := ""
	if len(argv) == 0 {
		// Fallback only: Cmdline can be unquoted, so splitting it can cut a path at a space (#687).
		argv = argvFromCmdline(process.Cmdline)
		cmdlineArgv0 = argv0FromCmdline(process.Cmdline)
	}
	identities := uniqueNonEmpty(process.Name, process.Argv0, process.Exe, cmdlineArgv0)
	if len(argv) == 0 {
		return identities, ""
	}

	entrypointIndex := 0
	if flags, ok := toolInterpreterFlags(BoundIdentityField(argv[0])); ok {
		var entrypoint string
		entrypoint, entrypointIndex = flags.entrypoint(argv)
		if entrypointIndex == 0 {
			return identities, ""
		}
		identities = uniqueNonEmpty(append(identities, entrypoint)...)
	}

	subcommandIndex := entrypointIndex + 1
	if subcommandIndex < len(argv) {
		return identities, BoundIdentityField(argv[subcommandIndex])
	}
	return identities, ""
}

func uniqueNonEmpty(values ...string) []string {
	unique := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

func isShellInterpreterProcess(process ProcessInfo) bool {
	for _, candidate := range []string{process.Name, process.Argv0, process.Exe} {
		name := normalizeName(candidate)
		if name == "" {
			continue
		}
		_, ok := shellInterpreterNames[strings.ToLower(name)]
		return ok
	}
	return false
}

func compareTools(left, right Tool) int {
	if left.Priority != right.Priority {
		if left.Priority < right.Priority {
			return -1
		}
		return 1
	}
	return right.order - left.order
}

func (t Tool) withoutPrivateFields() Tool {
	t.order = 0
	t.Match.compiled = nil
	t.compiledExclude = nil
	t.Buttons = append([]Button(nil), t.Buttons...)
	return t
}

func normalizeName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	switch strings.ToLower(filepath.Ext(name)) {
	case ".exe", ".com", ".bat", ".cmd":
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	return name
}

func argv0FromCmdline(cmdline string) string {
	argv := argvFromCmdline(cmdline)
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

func argvFromCmdline(cmdline string) []string {
	var (
		argv    []string
		field   strings.Builder
		quote   rune
		started bool
	)
	flush := func() {
		if !started {
			return
		}
		argv = append(argv, field.String())
		field.Reset()
		started = false
	}

	for _, current := range cmdline {
		if quote != 0 {
			if current == quote {
				quote = 0
				continue
			}
			field.WriteRune(current)
			started = true
			continue
		}

		switch current {
		case '\'', '"':
			quote = current
			started = true
		case ' ', '\t', '\r', '\n':
			flush()
		default:
			field.WriteRune(current)
			started = true
		}
	}
	flush()
	return argv
}

func resolveIcon(tool *Tool) {
	if strings.TrimSpace(tool.ImageURL) != "" || strings.TrimSpace(tool.ImageKey) != "" {
		return
	}

	slug := strings.TrimSpace(tool.IconSlug)
	if slug == "" {
		tool.ImageURL = GenericLogoURL
		return
	}

	source := strings.ToLower(strings.TrimSpace(tool.IconSource))
	if source == "" {
		if strings.HasPrefix(slug, "http://") || strings.HasPrefix(slug, "https://") {
			source = IconSourceURL
		} else {
			source = IconSourceSimpleIcons
		}
	}

	switch source {
	case IconSourceSimpleIcons:
		tool.ImageURL = fmt.Sprintf(simpleIconsURLTemplate, url.QueryEscape(slug))
	case IconSourceLobeHub:
		// url.PathEscape (not QueryEscape) matches how the slug is used here:
		// it is templated into a URL path segment, not a query value. It
		// escapes '/' as %2F, so a slug such as "../../../../@evil/pkg@1.0.0/payload"
		// can no longer leave the intended package path, and it also
		// neutralizes '?', '#', and raw spaces the same way #489 closed the
		// equivalent hole in the Simple Icons branch above (#575).
		tool.ImageURL = fmt.Sprintf(lobehubURLTemplate, url.PathEscape(slug))
	case IconSourceURL:
		tool.ImageURL = slug
	case IconSourceKey:
		tool.ImageKey = slug
	default:
		tool.ImageURL = GenericLogoURL
	}
}

func builtinTools() ([]Tool, error) {
	var entries []catalogTool
	if err := json.Unmarshal(catalogJSON, &entries); err != nil {
		return nil, fmt.Errorf("load registry catalog: %w", err)
	}

	tools := make([]Tool, 0, len(entries))
	for i, entry := range entries {
		tools = append(tools, Tool{
			ID:          entry.ID,
			DisplayName: entry.DisplayName,
			Match: MatchSpec{
				Name:  entry.Match.Name,
				Regex: entry.Match.Regex,

				runtimeExeEntrypoints: entry.Match.RuntimeExeEntrypoints,
			},
			Exclude:    entry.Exclude,
			ImageKey:   entry.ImageKey,
			ImageURL:   entry.ImageURL,
			IconSlug:   entry.IconSlug,
			IconSource: entry.IconSource,
			Priority:   entry.Priority,
			Buttons:    append([]Button(nil), entry.Buttons...),
			order:      i,
		})
	}
	return tools, nil
}

type catalogTool struct {
	ID          string       `json:"id"`
	DisplayName string       `json:"display_name"`
	Match       catalogMatch `json:"match"`
	Exclude     string       `json:"exclude"`
	ImageKey    string       `json:"image_key"`
	ImageURL    string       `json:"image_url"`
	IconSlug    string       `json:"icon_slug"`
	IconSource  string       `json:"icon_source"`
	Priority    int          `json:"priority"`
	Buttons     []Button     `json:"buttons"`
}

type catalogMatch struct {
	Name  string `json:"name"`
	Regex string `json:"regex"`
	// RuntimeExeEntrypoints limits when the regex sees a runtime's resolved
	// executable that argv0 reaches by another path: only when the runtime runs
	// one of these scripts or modules. Virtualenvs share that file (#693).
	RuntimeExeEntrypoints []string `json:"runtime_exe_entrypoints"`
}
