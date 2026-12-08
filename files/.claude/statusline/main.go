// Claude Code status line. Build the binary with `go build` in this directory.
// The program reads the session JSON from stdin and runs git for the branch and
// the diff counts. It prints two lines and omits the empty segments:
//
//	{model}[{context size}]:{effort} | {tokens} {bar} | {5h limit} | {7d limit}
//	⎇ {repo} on {branch} [+N|-N] ↑N↓N | {cost}
//
// Outside a repository the second line shows the directory instead.
//
// A limit segment reads "×1.8 ◼◼◼◼◼◻◻◻◻◻ 2:00": the pace, the usage, and the
// time until the reset. The bar and the multiplier answer different questions,
// so both earn their place. The bar reports what is already spent, while the
// multiplier and the color report where the current rate lands. See pace.
package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// --- ANSI colors ---
const (
	reset  = "\x1b[0m"
	green  = "\x1b[32m"
	yello  = "\x1b[33m"
	orange = "\x1b[38;5;208m"
	red    = "\x1b[31m"
	blue   = "\x1b[34m"
	cyan   = "\x1b[36m"      // the auto-compact window, unlike any band color
	money  = "\x1b[38;5;78m" // soft green for the cost in dollars

	// RPG rarity colors (256-color) for the model families.
	// Rare is Haiku, Epic is Sonnet, Legendary is Opus.
	// Danger (crimson) marks Fable and Mythos, the high-cost models.
	rarityRare      = "\x1b[38;5;69m"
	rarityEpic      = "\x1b[38;5;135m"
	rarityLegendary = "\x1b[38;5;220m"
	colorDanger     = "\x1b[38;2;220;20;60m" // crimson #DC143C, a cost warning
	colorFallback   = "\x1b[38;5;246m"       // unknown model
)

type limit struct {
	UsedPercentage *float64 `json:"used_percentage"`
	ResetsAt       *int64   `json:"resets_at"`
}

type input struct {
	Workspace struct {
		CurrentDir string `json:"current_dir"`
	} `json:"workspace"`
	Model struct {
		ID string `json:"id"`
	} `json:"model"`
	Effort struct {
		Level string `json:"level"`
	} `json:"effort"`
	ContextWindow struct {
		UsedPercentage    *float64 `json:"used_percentage"` // share of the auto-compact window since v2.1.336
		TotalInputTokens  *float64 `json:"total_input_tokens"`
		ContextWindowSize *float64 `json:"context_window_size"`
	} `json:"context_window"`
	// The field name changed between Claude Code versions. Read all three spellings.
	Cost struct {
		TotalCostUsd *float64 `json:"total_cost_usd"`
		TotalCostCC  *float64 `json:"totalCost"`
		TotalCost    *float64 `json:"total_cost"`
	} `json:"cost"`
	RateLimits struct {
		FiveHour limit `json:"five_hour"`
		SevenDay limit `json:"seven_day"`
	} `json:"rate_limits"`
}

// view holds the segments of both lines. Each segment carries its own color.
type view struct {
	Dir     string
	Branch  string
	Diff    string
	Model   string
	Ctx     string
	Cost    string
	Limit5h string
	Limit7d string
}

// layout places the segments. gitStatus sets Branch and Diff together, so one
// guard covers both. The join function drops the empty segments of line 1.
const layout = `{{join .Model .Ctx .Limit5h .Limit7d}}
{{.Dir}}{{with .Branch}} on {{.}} {{$.Diff}}{{end}}{{with .Cost}} | {{.}}{{end}}
`

var statusLine = template.Must(template.New("statusline").
	Funcs(template.FuncMap{"join": join}).Parse(layout))

// join concatenates the segments that are not empty, separated by " | ".
func join(segments ...string) string {
	return strings.Join(slices.DeleteFunc(segments, func(s string) bool { return s == "" }), " | ")
}

// git runs one git command. It returns an empty string after any failure, for
// example a directory outside a repository or a missing git binary.
func git(cwd string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", cwd, "--no-optional-locks"}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// gitStatus returns the repository name, the colored branch name and the line
// counts of the working tree. All are empty when cwd is outside a repository.
func gitStatus(cwd string) (repo, branch, diff string) {
	// A git process costs about 12 ms and the two commands are independent.
	// The scan starts first and runs while the branch name arrives.
	// One `diff HEAD` scan covers both the staged and the unstaged changes.
	numstat, counts := make(chan string, 1), make(chan string, 1)
	go func() { numstat <- git(cwd, "diff", "--numstat", "HEAD") }()
	go func() { counts <- git(cwd, "rev-list", "--count", "--left-right", "@{upstream}...HEAD") }()

	// One rev-parse prints the common dir and the branch, one per line.
	out := strings.Split(git(cwd, "rev-parse", "--path-format=absolute",
		"--git-common-dir", "--abbrev-ref", "HEAD"), "\n")
	if len(out) != 2 {
		return "", "", ""
	}
	name := out[1]
	if name == "HEAD" { // a detached HEAD has no name, so show the short hash
		name = git(cwd, "rev-parse", "--short", "HEAD")
	}

	// A binary file reports "-". Atoi then fails and the count stays the same.
	var additions, deletions int
	for line := range strings.SplitSeq(<-numstat, "\n") {
		cols := strings.Split(line, "\t")
		if len(cols) < 2 {
			continue
		}
		if n, err := strconv.Atoi(cols[0]); err == nil {
			additions += n
		}
		if n, err := strconv.Atoi(cols[1]); err == nil {
			deletions += n
		}
	}
	return repoName(out[0]), green + name + reset,
		fmt.Sprintf("[%s+%d%s|%s-%d%s]", green, additions, reset, red, deletions, reset) + pushStatus(<-counts)
}

// pushStatus turns the "{behind}\t{ahead}" output of rev-list into " ↑N↓N",
// where ↑ counts the commits to push and ↓ the commits to pull. It leaves out
// a zero count and gives "" for a branch in sync or one with no upstream.
func pushStatus(counts string) string {
	behind, ahead, _ := strings.Cut(counts, "\t")
	out := ""
	if ahead != "0" && ahead != "" {
		out += yello + "↑" + ahead + reset
	}
	if behind != "0" && behind != "" && ahead != "" {
		out += blue + "↓" + behind + reset
	}
	if out == "" {
		return ""
	}
	return " " + out
}

// repoName names the repository after the folder that holds its common git
// dir, so the main checkout and every worktree of it share one name. A bare
// repo "app.git" gives "app".
func repoName(commonDir string) string {
	repo := filepath.Base(commonDir)
	if repo == ".git" {
		repo = filepath.Base(filepath.Dir(commonDir))
	}
	return strings.TrimSuffix(repo, ".git")
}

// pctColor colors a plain percentage: 40 or less green, 50 or less yellow,
// 80 or less orange, above 80 red. It is the fallback for a rate limit with no
// reset time, where usage is all there is to go on.
func pctColor(pct float64) string {
	switch {
	case pct <= 40:
		return green
	case pct <= 50:
		return yello
	case pct <= 80:
		return orange
	default:
		return red
	}
}

// pace returns the usage a rate limit projects at its reset: the share of the
// limit spent divided by the share of the window that has passed. 1.0 lands
// exactly on the limit, so anything below it still fits.
//
// Half the limit in a tenth of the window projects to five limits. The same
// usage an hour later projects lower, so a session that pauses recovers on its
// own. The value tops out at 20, the whole limit against the elapsed floor.
func pace(usedPct, secsLeft, windowSecs float64) float64 {
	if windowSecs <= 0 { // no window is no forecast, so report the plain usage
		return usedPct / 100
	}
	elapsed := (windowSecs - min(secsLeft, windowSecs)) / windowSecs
	// The first minutes of a window carry no signal: any usage divided by an
	// elapsed share near zero projects to a huge number. The floor is 5% of the
	// window, which is 15 minutes of the 5 hour one. It also keeps the divisor
	// away from zero, which an idle window at its very start would otherwise hit.
	return usedPct / 100 / max(elapsed, 0.05)
}

// paceColor keeps the color categorical while the printed multiplier carries
// the precision. A continuous gradient would duplicate what the number already
// says, and it would cost the glance that tells green from red without reading.
func paceColor(projected float64) string {
	switch {
	case projected <= 1.00:
		return green
	case projected <= 1.25:
		return yello
	case projected <= 2.00:
		return orange
	}
	return red
}

// gauge renders "{value} {bar} {suffix}". The percentage sets the fill and the
// caller sets the color, so the bar reports the usage while the color reports
// the pace. An empty value gives "{pct}%"; an empty suffix is left off.
func gauge(usedPct float64, value, suffix, color string) string {
	const barWidth = 10
	pct := int(math.Round(usedPct))
	if value == "" {
		value = fmt.Sprintf("%d%%", pct)
	}
	filled := min(max(pct*barWidth/100, 0), barWidth)
	bar := strings.Repeat("◼", filled) + strings.Repeat("◻", barWidth-filled)
	if suffix != "" {
		suffix = " " + suffix
	}
	return color + value + " " + bar + suffix + reset
}

var numericPrefix = regexp.MustCompile(`^([0-9]+)(?:-([0-9]+))?`)

// modelFamily maps a model id to its family name and rarity color.
func modelFamily(id string) (string, string) {
	for _, f := range []struct{ name, color string }{
		{"fable", colorDanger},
		{"mythos", colorDanger},
		{"opus", rarityLegendary},
		{"sonnet", rarityEpic},
		{"haiku", rarityRare},
	} {
		if strings.Contains(id, f.name) {
			return f.name, f.color
		}
	}
	return "unknown", colorFallback
}

// modelVersion removes "claude-" and the family name, then reads the first two
// numeric segments as a version. claude-opus-4-7 gives "4.7", and
// claude-3-5-sonnet-20241022 gives "3.5".
func modelVersion(id, family string) string {
	s := strings.Trim(strings.ReplaceAll(strings.ReplaceAll(id, "claude-", ""), family, ""), "-")
	m := numericPrefix.FindStringSubmatch(s)
	switch {
	case m == nil:
		return ""
	case m[2] != "":
		return m[1] + "." + m[2]
	}
	return m[1]
}

// modelSegment renders "{family}-{version}[{context size}]:{effort}" in the
// family color, for example "opus-5[1M]:xhigh".
func modelSegment(id, effort string, window *float64) string {
	if id == "" {
		return ""
	}
	id = strings.ToLower(id)
	family, color := modelFamily(id)
	name := family
	if version := modelVersion(id, family); version != "" {
		name = family + "-" + version
	}
	if window != nil {
		name += "[" + tokens(*window) + "]"
	}
	if effort == "" {
		effort = "default"
	}
	return color + name + reset + ":" + color + effort + reset
}

// tokens formats a token count, for example "1M" or "200K".
func tokens(n float64) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.0fM", n/1_000_000)
	}
	return fmt.Sprintf("%.0fK", n/1000)
}

// ctxColor colors the full context window by how much room is left, so each
// band names an action: green fills it freely, yellow spends it deliberately,
// orange wraps up the current task, red compacts by hand. It applies only with
// auto-compact off, since with it on Claude Code compacts on its own.
func ctxColor(usedPct float64) string {
	switch {
	case usedPct < 40:
		return green
	case usedPct < 50:
		return yello
	case usedPct < 60:
		return orange
	default:
		return red
	}
}

// contextGauge shows the tokens in use, a bar and the limit it fills toward.
// With auto-compact on that limit is the auto-compact window in cyan, for
// example "70K ◼◻◻◻◻◻◻◻◻◻ 400K". With it off the bar fills toward the full
// context window and takes the ctxColor band, for example "70K ◼◻◻◻◻◻◻◻◻◻ 1M".
// Since v2.1.336 used_percentage is of the auto-compact window, so the token
// count comes from total_input_tokens.
func contextGauge(usedPct, inputTokens, size *float64, autoCompact bool) string {
	if usedPct == nil {
		return ""
	}
	if inputTokens == nil {
		return gauge(*usedPct, "", "", "")
	}
	value := tokens(*inputTokens)
	if !autoCompact && size != nil && *size > 0 {
		pct := *inputTokens * 100 / *size
		return gauge(pct, value, tokens(*size), ctxColor(pct))
	}
	window := ""
	if w := compactWindow(*usedPct, *inputTokens); w != "" {
		window = cyan + w + reset
	}
	return gauge(*usedPct, value, window, "")
}

// autoCompactEnabled reads the autoCompactEnabled toggle that /config writes
// to the user settings. A missing file or key means the default, on.
// shortcut: ignores project and managed settings, read them too if the
// toggle ever lives there.
func autoCompactEnabled() bool {
	if os.Getenv("DISABLE_AUTO_COMPACT") != "" {
		return false
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return true
		}
		dir = filepath.Join(home, ".claude")
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return true
	}
	var s struct {
		AutoCompactEnabled *bool `json:"autoCompactEnabled"`
	}
	if json.Unmarshal(data, &s) != nil || s.AutoCompactEnabled == nil {
		return true
	}
	return *s.AutoCompactEnabled
}

// compactWindow derives the auto-compact window from the two numbers Claude
// Code reports, because the input has no field for it and the window resolves
// from env, settings, per-model settings or a tuned "auto" default.
// shortcut: rounded to 10K and hidden below 5% to absorb a rounded percentage;
// read a real field instead if Claude Code ever adds one.
func compactWindow(usedPct, inputTokens float64) string {
	if usedPct < 5 {
		return ""
	}
	return tokens(math.Round(inputTokens*100/usedPct/10_000) * 10_000)
}

// untilReset formats a countdown as "1:39" below one day and "5d 20h" above it.
func untilReset(secsLeft int64) string {
	if hours := secsLeft / 3600; hours >= 24 {
		return fmt.Sprintf("%dd %dh", hours/24, hours%24)
	} else {
		return fmt.Sprintf("%d:%02d", hours, secsLeft%3600/60)
	}
}

// limitGauge shows the time until the limit resets, next to the usage bar. The
// window length turns the countdown into the elapsed share that paceColor needs.
// Without a reset time the color falls back to the plain usage.
func limitGauge(l limit, window time.Duration) string {
	if l.UsedPercentage == nil {
		return ""
	}
	if l.ResetsAt == nil {
		return gauge(*l.UsedPercentage, "", "", pctColor(*l.UsedPercentage))
	}
	secsLeft := max(0, *l.ResetsAt-time.Now().Unix())
	projected := pace(*l.UsedPercentage, float64(secsLeft), window.Seconds())
	value := fmt.Sprintf("×%.1f", projected)
	return gauge(*l.UsedPercentage, value, untilReset(secsLeft), paceColor(projected))
}

// costSegment formats the first cost that the session reports. The value is the
// API price of these tokens.
func costSegment(costs ...*float64) string {
	c := cmp.Or(costs...)
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%s$%.2f%s", money, *c, reset)
}

// dirSegment shortens the home directory to "~" and colors the path.
func dirSegment(dir string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if rest, found := strings.CutPrefix(dir, home); found {
			dir = "~" + rest
		}
	}
	return blue + dir + reset
}

func main() {
	// Stop early when stdin is a terminal. A direct `go run` carries no session JSON.
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "statusline: no input on stdin; Claude Code must run this command")
		os.Exit(1)
	}

	// Empty input ends the decode with io.EOF, which fails here too.
	var in input
	if json.NewDecoder(os.Stdin).Decode(&in) != nil || (in.Workspace.CurrentDir == "" && in.Model.ID == "") {
		fmt.Fprintln(os.Stderr, "statusline: no valid Claude Code session data on stdin")
		os.Exit(1)
	}

	cwd := in.Workspace.CurrentDir
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	repo, branch, diff := gitStatus(cwd)
	dir := dirSegment(cwd)
	if repo != "" {
		dir = blue + "⎇ " + repo + reset
	}
	ctx := in.ContextWindow

	statusLine.Execute(os.Stdout, view{
		Dir:     dir,
		Branch:  branch,
		Diff:    diff,
		Model:   modelSegment(in.Model.ID, in.Effort.Level, ctx.ContextWindowSize),
		Ctx:     contextGauge(ctx.UsedPercentage, ctx.TotalInputTokens, ctx.ContextWindowSize, autoCompactEnabled()),
		Cost:    costSegment(in.Cost.TotalCostUsd, in.Cost.TotalCostCC, in.Cost.TotalCost),
		Limit5h: limitGauge(in.RateLimits.FiveHour, 5*time.Hour),
		Limit7d: limitGauge(in.RateLimits.SevenDay, 7*24*time.Hour),
	})
}
