// Package cli implements the CLI verbs mirroring the TUI (FR-022), with
// output suitable for scripting.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/term"

	"github.com/0xGosu/herdr-auto-pilot/internal/buildinfo"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonlock"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/tasklocator"
)

// ErrUnhealthy signals that the daemon is not in a state the caller asked for:
// `hap status` found it hung (a held lock with a stale heartbeat), or
// `hap daemon --restart` could not confirm the daemon it started. Both print
// the human detail themselves; main maps this sentinel to a non-zero exit
// WITHOUT an "error:" prefix, so scripted health checks can detect it.
var ErrUnhealthy = errors.New("daemon unhealthy")

// deprecationOut is where the "this verb moved" note goes. It is stderr rather
// than the command's own writer so the tab-separated listings these verbs print
// stay machine-parseable; a var so tests can capture it.
var deprecationOut io.Writer = os.Stderr

// Run dispatches one CLI verb against the shared front-end layer, through the
// command registry (help.go) so that every verb carries its own help text and
// "Next steps" footer.
//
// Two arguments are handled here rather than by any verb: `--help`/`-h`
// anywhere in the arguments prints the verb's guide, and `--no-hints` (like
// HAP_NO_HINTS=1) suppresses the footers for scripts parsing the listings.
// The footers are also gated by config `cli.ai_agent_friendly_output`.
func Run(ctx context.Context, app *frontend.App, out io.Writer, verb string, args []string) error {
	args, wantHints := stripHintFlag(args)

	// Help is documentation, not command output: its footer is part of the
	// guide, so neither the config flag nor the suppression switches apply.
	if verb == "help" || verb == "--help" || verb == "-h" {
		return help(&hintWriter{Writer: out, on: true}, args)
	}
	// A `hap config` topic is a TWO-word command ("config rules"), so the longer
	// spelling is resolved first and its own handler runs directly — the parent
	// verb never has to route to it, and `hap config rules --help` reaches the
	// topic's page rather than the parent's.
	cmd, ok := Lookup(verb)
	if len(args) > 0 {
		if sub, subOK := Lookup(verb + " " + args[0]); subOK {
			cmd, ok, args = sub, true, args[1:]
		}
	}
	if !ok {
		return UnknownCommandError(verb)
	}
	if wantsHelp(args) {
		PrintHelp(&hintWriter{Writer: out, on: true}, cmd)
		return nil
	}
	// Everything that writes config.toml moved under `hap config`. The old
	// top-level spellings still work; say so once, on STDERR, because these
	// verbs print tab-separated listings that scripts parse and a note on
	// stdout would corrupt them.
	if MovedFromSpelling(cmd, verb) {
		fmt.Fprintf(deprecationOut, "note: `hap %s` is now `hap %s` — the old spelling still works\n",
			verb, cmd.Name)
	}

	// app is carried, not read: the config gate is evaluated when a footer is
	// actually printed, so a `config set` of the switch obeys its own result.
	hinted := &hintWriter{Writer: out, on: wantHints && envHintsEnabled(), app: app}
	if cmd.Handler == nil {
		// A `Core` entry documented here but dispatched by main (daemon, tui,
		// mcp, version): reaching Run means main's own switch missed it.
		return fmt.Errorf("command %q is not available here — run: hap %s", verb, verb)
	}
	if err := cmd.Handler(ctx, app, hinted, args); err != nil {
		return err
	}
	// SelfHints verbs print a footer built from live ids; adding the static one
	// would double it. Bare verbs print a single value for `$(…)` capture.
	if !cmd.SelfHints && !cmd.Bare {
		PrintNextSteps(hinted, cmd.Next)
	}
	return nil
}

// help implements `hap help [command]`.
func help(out io.Writer, args []string) error {
	if wantsHelp(args) {
		// `hap help --help`: the guide for help itself, not the overview.
		if cmd, ok := Lookup("help"); ok {
			PrintHelp(out, cmd)
			return nil
		}
	}
	if len(args) == 0 {
		Overview(out)
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		// A dashed arg is normally a flag aimed at help itself — but a
		// registered dashed ALIAS (--skill) names a command being asked
		// about, so `hap --skill --help` answers with that guide.
		if cmd, ok := Lookup(args[0]); ok {
			PrintHelp(out, cmd)
			return nil
		}
		Overview(out)
		return nil
	}
	// `hap help config rules` — same two-words-first resolution Run uses, so a
	// topic is asked about the way it is typed.
	if len(args) > 1 {
		if cmd, ok := Lookup(args[0] + " " + args[1]); ok {
			PrintHelp(out, cmd)
			return nil
		}
	}
	cmd, ok := Lookup(args[0])
	if !ok {
		return UnknownCommandError(args[0])
	}
	PrintHelp(out, cmd)
	return nil
}

// wantsHelp reports whether the arguments ask for the verb's guide.
func wantsHelp(args []string) bool {
	for i, a := range args {
		if a != "--help" && a != "-h" && a != "-help" {
			continue
		}
		if i > 0 && valueFlagSet()[args[i-1]] {
			continue
		}
		return true
	}
	return false
}

// stripHintFlag removes a `--no-hints` argument wherever it appears and
// reports whether footers are still wanted.
func stripHintFlag(args []string) ([]string, bool) {
	on := true
	kept := make([]string, 0, len(args))
	for i, a := range args {
		// Same rule as wantsHelp: a `--no-hints` sitting in a value-taking
		// flag's slot is that flag's VALUE, not our flag.
		isValue := i > 0 && valueFlagSet()[args[i-1]]
		isFlag := (a == "--no-hints" || a == "-no-hints") && !isValue
		if isFlag {
			on = false
			continue
		}
		kept = append(kept, a)
	}
	if on {
		// Untouched: hand back the caller's slice so nothing depends on a copy.
		return args, true
	}
	return kept, false
}

func capture(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return fmt.Errorf("usage: capture [--node <label|id>] <agent-name-or-pane-id> (see: hap help capture)")
	}
	// No liveness pre-check here any more: CaptureAgent queues the request for
	// the daemon and refuses through requireLiveDaemon, which asks strictly
	// more than this did — a daemon that holds the lock but has stopped making
	// progress, or one whose binary was replaced underneath it, both read as
	// "running" to a version compare and drain nothing. With --node the same
	// question is asked of THAT machine's heartbeat instead.
	agent, err := app.CaptureAgentOn(ctx, nodeID, rest[0])
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "capture queued for %s%s (%s, %s); check: hap escalations\n",
		rest[0], label, agent.AgentID, agent.Status)
	return nil
}

// mode reads or sets a live agent's permission mode.
//
// `hap mode <agent>` prints the mode alone so a script can capture it
// (`$(hap mode reviewer)`); `hap mode <agent> <mode>` rotates the agent there
// and prints what changed. The set form is deliberately IDEMPOTENT — an agent
// already in the target mode sends no keystrokes at all — which is what makes it
// safe to call unconditionally at the top of a script.
func mode(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	skipConfirm := false
	var rest []string
	for _, a := range args {
		if a == "--yes" || a == "-y" {
			skipConfirm = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) == 0 || len(rest) > 2 || strings.TrimSpace(rest[0]) == "" {
		return fmt.Errorf("usage: mode <agent-name-or-pane-id> [<mode>] [--yes] (see: hap help mode)")
	}
	target := rest[0]
	if len(rest) == 1 {
		report, err := app.AgentMode(ctx, target)
		if err != nil {
			return modeReadError(report, target, err)
		}
		fmt.Fprintln(out, report.Mode)
		return nil
	}

	want := rest[1]
	// Read FIRST, so an agent already in the target mode is reported as a no-op
	// without prompting at all. Confirming a change that then prints "already
	// in plan mode" is a prompt for nothing, and it would make the documented
	// idempotence untrue in the interactive case.
	if report, err := app.AgentMode(ctx, target); err == nil && string(report.Mode) == want {
		fmt.Fprintf(out, "%s is already in %s mode\n", report.Label(target), report.Mode)
		modeNextSteps(out, target)
		return nil
	}
	// Confirm before touching a live agent, on the same terms as `hap task
	// send` and `signatures delete`: the mode governs how much the agent asks
	// before acting, so widening it is exactly the change an operator wants to
	// have meant. Scripted (non-TTY) runs opt in with --yes.
	if !skipConfirm {
		if stdin == os.Stdin && !stdinIsTTY() {
			return fmt.Errorf("confirmation needs a terminal; rerun as: mode %s %s --yes", target, want)
		}
		fmt.Fprintf(out, "set %s to %s mode? [y/N] ", target, want)
		answer := ""
		if _, err := fmt.Fscanln(stdin, &answer); err != nil {
			answer = "" // EOF or a bare newline both read as the default No
		}
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(out, "aborted — mode unchanged")
			return nil
		}
	}
	change, err := app.SetAgentMode(ctx, target, want, frontend.ModeOptions{})
	if err != nil {
		return modeReadError(change.ModeReport, target, err)
	}
	if change.Presses == 0 {
		fmt.Fprintf(out, "%s is already in %s mode\n", change.Label(target), change.Mode)
	} else {
		fmt.Fprintf(out, "%s: %s -> %s (%d shift+tab)\n",
			change.Label(target), change.From, change.Mode, change.Presses)
	}
	modeNextSteps(out, target)
	return nil
}

func modeNextSteps(out io.Writer, target string) {
	PrintNextSteps(out, []Hint{
		{Cmd: "hap mode " + target, Why: "confirm the mode the agent now reports"},
		{Cmd: "hap agents", Why: "see every agent's mode alongside its status"},
	})
}

// modeReadError turns the frontend's sentinel refusals into advice. The two
// that need it are the ones an operator meets in normal use and would otherwise
// read as a bug: an agent type with no toggle, and a pane whose footer is
// covered by a modal.
func modeReadError(r frontend.ModeReport, target string, err error) error {
	switch {
	case errors.Is(err, frontend.ErrModeUnsupported):
		return fmt.Errorf("%s is a %q agent, which has no shift+tab mode toggle (claude, codex and agy do)",
			r.Label(target), r.AgentType)
	case errors.Is(err, frontend.ErrModeUnreadable):
		// Say what was SEEN, not what is presumed. This message used to assert
		// that an approval or form was up; it was reported firing on a pane
		// plainly showing its composer, which sends the operator looking for a
		// modal that is not there.
		return fmt.Errorf("could not read %s's mode: no composer footer this build recognises at the "+
			"bottom of its pane — a form or approval may be covering it, or the footer may carry "+
			"something new (run `hap capture %s` to see the pane)", r.Label(target), target)
	case errors.Is(err, frontend.ErrModeUnsafe):
		return fmt.Errorf("%s is not at its composer, so shift+tab would answer whatever is on screen "+
			"instead of changing the mode — refusing to send it", r.Label(target))
	}
	return err
}

func signatures(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "list":
		return signaturesList(ctx, app, out, args)
	case "show":
		return signaturesShow(ctx, app, out, args)
	case "delete":
		return signaturesDelete(ctx, app, out, args)
	case "reset":
		return signaturesReset(ctx, app, out, args)
	case "confirm":
		return signaturesConfirm(ctx, app, out, args)
	case "reembed":
		return signaturesReembed(ctx, app, out, args)
	case "search":
		return signaturesSearch(ctx, app, out, args)
	}
	// Bare `signatures --type X` style: treat unknown leading flag as list.
	if strings.HasPrefix(sub, "-") {
		return signaturesList(ctx, app, out, append([]string{sub}, args...))
	}
	return fmt.Errorf("usage: signatures [list|search <query>|show <sig-or-prefix>|delete <sig-or-prefix> [--yes]|reset <sig-or-prefix> [--yes]|confirm <sig-or-prefix> [--delta N]|reembed [--force]] (see: hap help signatures)")
}

// signaturesReembed re-computes stored signature embeddings for the
// currently configured model: via a daemon nudge when one is running (the
// daemon owns signature_embeddings writes), in-process otherwise.
func signaturesReembed(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("signatures reembed", flag.ContinueOnError)
	force := fs.Bool("force", false, "re-run even when no drift is detected (retries a previously failed pass)")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	drift, err := app.EmbeddingDrift(ctx)
	if err != nil {
		return err
	}
	if drift.ModelID == "" {
		return fmt.Errorf("embedding is disabled in config — nothing to re-embed")
	}
	if drift.ModelMissing {
		return fmt.Errorf("embedding model %s not found — fix embedding.model_path first", drift.ModelName)
	}
	if !drift.Detected && !*force {
		fmt.Fprintf(out, "all %d stored signature embeddings match model %s — nothing to do (--force re-runs anyway)\n",
			drift.Total, drift.ModelName)
		return nil
	}
	if drift.Detected {
		fmt.Fprintf(out, "%d of %d stored signature embeddings need re-compute for model %s\n",
			drift.Stale, drift.Total, drift.ModelName)
	}

	if app.DaemonInfo != nil {
		if running, _, ver := app.DaemonInfo(); running {
			// A daemon from an older binary ignores the reembed nudge
			// (unknown control kind), so "nudged" would wait forever.
			// Replacing it re-embeds anyway: startup reconciles the rows.
			if ver != buildinfo.Version {
				return fmt.Errorf("daemon is STALE (running %s, binary is %s) — run: hap daemon --ensure (its startup re-embeds automatically)",
					daemonlock.VersionLabel(ver), buildinfo.Version)
			}
			if err := app.RequestReembed(ctx); err != nil {
				return err
			}
			fmt.Fprintln(out, "daemon nudged — re-embedding runs in the background")
			PrintNextSteps(out, []Hint{
				{Cmd: "hap status", Why: "the drift line clears when it finishes"},
			})
			return nil
		}
	}

	res, err := app.ReembedStandalone(ctx, func(done, total int, sig string, rowErr error) {
		if rowErr != nil {
			fmt.Fprintf(out, "  %s: %v\n", sig, rowErr)
		} else if done%25 == 0 || done == total {
			fmt.Fprintf(out, "  %d/%d\n", done, total)
		}
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "re-embedded %d, kept %d, downgraded %d (text-only) — model %s\n",
		res.Reembedded, res.Kept, res.Downgraded, drift.ModelName)
	if res.TooShort > 0 {
		// Say what was excluded rather than letting it vanish between the
		// counts: these rules are matched by text and exact hash from now on.
		fmt.Fprintf(out, "%d rule(s) below `embedding.min_salient_chars` excluded from similarity search (text matching only)\n",
			res.TooShort)
	}
	if res.PersistFailed > 0 {
		// Covers both passes: a row re-embedded under the live model and a
		// below-floor row cleared of its vector can each fail to persist.
		fmt.Fprintf(out, "WARNING: %d row(s) failed to persist and stay stale — re-run: hap signatures reembed\n",
			res.PersistFailed)
	}
	PrintNextSteps(out, []Hint{
		{Cmd: "hap status", Why: "confirm the drift line is gone"},
		{Cmd: "hap signatures list", Why: "the rules that were re-embedded"},
	})
	return nil
}

// signaturesSearch finds learned rules by keyword (substring over the rule's
// fields and its salient text) or, with --semantic, by embedding the query and
// ranking rules by cosine similarity. Keyword is the default; --semantic needs
// the configured embedding model.
// shellJoin renders argv words as a copy-pasteable command tail, single-quoting
// any word a shell would otherwise re-split or interpret.
//
// The hints it feeds are commands an operator is invited to run, and for a
// screen search the argv boundaries ARE the semantics: one entry is one term,
// so a quoted phrase re-emitted bare becomes several independent terms and
// matches screens the original query would not. Quoting is applied to every
// mode's hint, not just --screen, so a suggested command always reproduces the
// query it claims to re-run.
//
// Single quotes are the safe shell form — nothing inside them is expanded —
// with an embedded quote closed, escaped and reopened ('\”).
func shellJoin(words []string) string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		if w != "" && !strings.ContainsAny(w, " \t\n'\"\\$`*?[]{}()<>|&;#~!") {
			out = append(out, w)
			continue
		}
		out = append(out, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
	}
	return strings.Join(out, " ")
}

func signaturesSearch(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("signatures search", flag.ContinueOnError)
	semantic := fs.Bool("semantic", false, "embedding search: rank rules by meaning (needs the embedding model)")
	screen := fs.Bool("screen", false, "search the captured pane (raw, unmasked) instead of the rule's masked salient")
	limit := fs.Int("limit", frontend.DefaultSemanticSearchLimit, "semantic/screen: max matches to return")
	minScore := fs.Float64("min-score", frontend.DefaultSemanticSearchFloor, "semantic: minimum cosine score in (0,1]; 0 uses the default")
	situation := fs.String("type", "", "filter by situation type (idle|approval|choice|error)")
	mode := fs.String("mode", "", "filter by mode (shadow|autonomous)")
	agentType := fs.String("agent-type", "", "filter by agent type")
	minConf := fs.Float64("min-conf", 0, "filter by minimum live confidence")
	fs.SetOutput(out)
	// Go's flag parser stops at the first non-flag argument, so a natural
	// `search <query words> --semantic` would leave --semantic unparsed inside
	// the query. Permute: peel positional words off and keep parsing the rest,
	// so flags may appear before, after, or among the query words.
	var words []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		words = append(words, rest[0])
		rest = rest[1:]
	}
	// words is kept ALONGSIDE the joined query, not replaced by it: a screen
	// search treats each argv entry as one term, so a shell-quoted
	// `"npm install"` is a phrase that must match contiguously while three bare
	// words are three independent terms. Joining and re-splitting downstream
	// collapses those into the same search.
	query := strings.TrimSpace(strings.Join(words, " "))
	if query == "" {
		return fmt.Errorf("usage: signatures search <query> [--screen] [--semantic] [--limit N] [--min-score S] [filters] (see: hap help signatures)")
	}
	// The cross-mode hints below are meant to be copy-pasted, so they re-quote
	// the ORIGINAL argv words rather than echoing the joined query: a screen
	// search reads each argv entry as one term, so re-running an unquoted
	// `"npm install" force` as three bare words silently widens the phrase and
	// can match screens the operator's own command would not.
	quoted := shellJoin(words)
	switch *situation {
	case "", "idle", "approval", "choice", "error":
	default:
		return fmt.Errorf("invalid --type %q (idle|approval|choice|error)", *situation)
	}
	switch *mode {
	case "", string(domain.ModeShadow), string(domain.ModeAutonomous):
	default:
		return fmt.Errorf("invalid --mode %q (shadow|autonomous)", *mode)
	}
	results, stats, err := app.SearchSignaturesWithStats(ctx, query,
		frontend.SignatureSearchOpts{
			Semantic: *semantic, Screen: *screen, Terms: words,
			Limit: *limit, MinScore: *minScore,
		},
		domain.SignatureFilter{
			SituationType: domain.SituationType(*situation),
			AgentType:     *agentType,
			Mode:          domain.Mode(*mode),
			MinConfidence: *minConf,
		})
	if err != nil {
		return err
	}
	kind := "keyword"
	switch {
	case *semantic:
		kind = "semantic"
	case *screen:
		kind = "screen"
	}
	// The denominator earns its line: it is what separates "nothing matched"
	// from "there was nothing to match against" — a herd whose rules all
	// predate snapshots searches 0 screens and would otherwise read as a
	// working search that found nothing.
	searched := ""
	if *screen {
		unit := "screens"
		if stats.ScreensSearched == 1 {
			unit = "screen"
		}
		searched = fmt.Sprintf(" (%d %s searched)", stats.ScreensSearched, unit)
	}
	if len(results) == 0 {
		fmt.Fprintf(out, "no rules match the %s search %q%s\n", kind, query, searched)
		hints := []Hint{{Cmd: "hap signatures list", Why: "every learned rule, unfiltered"}}
		if *screen {
			hints = append(hints,
				Hint{Cmd: "hap signatures search " + quoted,
					Why: "the rule's own fields and its masked salient instead"},
				Hint{Cmd: "hap signatures search " + quoted + " --semantic",
					Why: "search by meaning instead of exact words"})
		} else if !*semantic {
			hints = append(hints,
				Hint{Cmd: "hap signatures search " + quoted + " --screen",
					Why: "search the captured screens, where literal paths and commands survive"},
				Hint{Cmd: "hap signatures search " + quoted + " --semantic",
					Why: "search by meaning instead of exact words"})
		} else if drift, derr := app.EmbeddingDrift(ctx); derr == nil && drift.Detected {
			// Rules exist but their vectors were embedded by a previous model,
			// so semantic search skips them all — this reads as "no rules" until
			// they are re-embedded for the current model.
			hints = append(hints, Hint{Cmd: "hap signatures reembed",
				Why: "rules embedded with an older model are skipped until re-embedded"})
		}
		PrintNextSteps(out, hints)
		return nil
	}
	graduationN := graduationN(app)
	for _, r := range results {
		if *semantic {
			fmt.Fprintf(out, "sem=%.2f\t", r.Score)
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%d/%d\tconf=%s\ttop=%q\t%s",
			shortSignature(r.Signature), r.SituationType, orDash(r.AgentType), r.Mode,
			r.ConsecutiveConfirmations, graduationN, r.ConfidenceLabel(),
			r.TopAction, r.UpdatedAt.Format("01-02 15:04:05"))
		// A screen match names a signature and nothing an operator recognizes,
		// so it carries the hit itself. Appended as a trailing field, never
		// inserted, so the existing columns scripts parse keep their positions.
		if *screen {
			fmt.Fprintf(out, "\tmatch=%q", r.Match)
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "\n%d %s match(es) for %q%s\n", len(results), kind, query, searched)
	prefix := strings.TrimSuffix(shortSignature(results[0].Signature), "…")
	hints := []Hint{{Cmd: "hap signatures show " + prefix, Why: "the original situation, plus recent decisions"}}
	if *screen {
		hints = append(hints, Hint{Cmd: "hap signatures search " + quoted,
			Why: "the same words over the rule's fields and masked salient"})
	} else if !*semantic {
		hints = append(hints, Hint{Cmd: "hap signatures search " + quoted + " --semantic",
			Why: "the same query, ranked by meaning"})
	}
	hints = append(hints, Hint{Cmd: "hap signatures list", Why: "every learned rule, unfiltered"})
	PrintNextSteps(out, hints)
	return nil
}

func signaturesList(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("signatures list", flag.ContinueOnError)
	situation := fs.String("type", "", "filter by situation type (idle|approval|choice|error)")
	mode := fs.String("mode", "", "filter by mode (shadow|autonomous)")
	agentType := fs.String("agent-type", "", "filter by agent type")
	minConf := fs.Float64("min-conf", 0, "filter by minimum live confidence")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *situation {
	case "", "idle", "approval", "choice", "error":
	default:
		return fmt.Errorf("invalid --type %q (idle|approval|choice|error)", *situation)
	}
	switch *mode {
	case "", string(domain.ModeShadow), string(domain.ModeAutonomous):
	default:
		return fmt.Errorf("invalid --mode %q (shadow|autonomous)", *mode)
	}
	filtered := *situation != "" || *mode != "" || *agentType != "" || *minConf > 0
	rows, err := app.Signatures(ctx, domain.SignatureFilter{
		SituationType: domain.SituationType(*situation),
		AgentType:     *agentType,
		Mode:          domain.Mode(*mode),
		MinConfidence: *minConf,
	})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		if filtered {
			fmt.Fprintln(out, "no signatures match the filter")
			PrintNextSteps(out, []Hint{
				{Cmd: "hap signatures list", Why: "every learned rule, unfiltered"},
			})
		} else {
			fmt.Fprintln(out, "no learned signatures yet — confirm suggestions to teach hap")
			PrintNextSteps(out, []Hint{
				{Cmd: "hap escalations", Why: "confirming a suggestion here is what creates a rule"},
			})
		}
		return nil
	}
	graduationN := graduationN(app)
	for _, r := range rows {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%d/%d\tconf=%s\ttop=%q\t%s\n",
			shortSignature(r.Signature), r.SituationType, orDash(r.AgentType), r.Mode,
			r.ConsecutiveConfirmations, graduationN, r.ConfidenceLabel(),
			r.TopAction, r.UpdatedAt.Format("01-02 15:04:05"))
	}
	fmt.Fprintf(out, "\n%d signature(s)\n", len(rows))
	// A real prefix from the first row, so the follow-ups are copy-pasteable.
	prefix := shortSignature(rows[0].Signature)
	prefix = strings.TrimSuffix(prefix, "…")
	PrintNextSteps(out, []Hint{
		{Cmd: "hap signatures show " + prefix, Why: "the original situation, plus recent decisions"},
		{Cmd: "hap signatures reset " + prefix + " --yes", Why: "back to shadow: it must re-earn graduation before acting alone"},
		{Cmd: "hap signatures delete " + prefix + " --yes", Why: "erase the rule and its decisions"},
		{Cmd: "hap signatures list --mode autonomous", Why: "only the rules that act without asking"},
	})
	return nil
}

func signaturesShow(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: signatures show <sig-or-prefix> (see: hap signatures list)")
	}
	row, history, err := app.SignatureDetail(ctx, args[0])
	if err != nil {
		return err
	}
	printSignatureRow(out, row, graduationN(app))
	if row.PaneExcerpt != "" {
		fmt.Fprintln(out, "original situation:")
		for _, line := range strings.Split(strings.TrimRight(row.PaneExcerpt, "\n"), "\n") {
			fmt.Fprintf(out, "  %s\n", line)
		}
	} else {
		fmt.Fprintln(out, "original situation: (not captured yet — recorded on the rule's next sighting)")
	}
	if len(history) > 0 {
		fmt.Fprintln(out, "recent decisions (newest first):")
		for _, d := range history {
			marker := ""
			if d.IsCorrection {
				marker = "\tCORRECTION"
			}
			fmt.Fprintf(out, "  #%d\t%s\t%q\tsource=%s%s\n",
				d.ID, d.CreatedAt.Format("01-02 15:04:05"), d.ChosenAction, d.Source, marker)
		}
	}
	if a := row.LastAudit; a != nil {
		fmt.Fprintf(out, "last audit #%d (%s): %s — %s\n",
			a.ID, a.Status, a.Action, a.Rationale)
	}
	hints := []Hint{
		{Cmd: "hap signatures reset " + row.Signature + " --yes", Why: "back to shadow: it must re-earn graduation before acting alone"},
		{Cmd: "hap signatures delete " + row.Signature + " --yes", Why: "erase the rule and its decisions"},
	}
	if a := row.LastAudit; a != nil {
		hints = append(hints, Hint{
			Cmd: fmt.Sprintf("hap resolve %d --action TEXT", a.ID),
			Why: "teach it a different answer from that decision",
		})
	}
	hints = append(hints, Hint{Cmd: "hap signatures list", Why: "every learned rule"})
	PrintNextSteps(out, hints)
	return nil
}

func signaturesDelete(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	prefix, rest := splitLeadingID(args)
	fs := flag.NewFlagSet("signatures delete", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "skip the interactive confirmation")
	fs.SetOutput(out)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if prefix == "" && fs.NArg() > 0 {
		prefix = fs.Arg(0)
	}
	if prefix == "" {
		return fmt.Errorf("usage: signatures delete <sig-or-prefix> [--yes] (see: hap signatures list)")
	}
	// target holds the exact key once shown to the operator: the confirmed
	// row and the deleted row must be the same even if the daemon learns
	// another signature sharing the prefix while the operator types.
	target := prefix
	if !*yes {
		row, _, err := app.SignatureDetail(ctx, prefix)
		if err != nil {
			return err
		}
		target = row.Signature
		printSignatureRow(out, row, graduationN(app))
		if !stdinIsTTY() {
			return fmt.Errorf("deleting a signature erases its learned history; rerun as: signatures delete %s --yes", row.Signature)
		}
		// TotalDecisions, not Decisions: the delete erases every row the rule
		// holds, floor or no floor.
		fmt.Fprintf(out, "type 'yes' to delete %s and its %d decision(s): ", shortSignature(row.Signature), row.TotalDecisions)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("read confirmation: %w", err)
		}
		if strings.TrimSpace(line) != "yes" {
			fmt.Fprintln(out, "aborted")
			return nil
		}
	}
	sig, decisions, err := app.DeleteSignature(ctx, target)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "deleted signature %s and %d decision(s); audit rows kept\n", sig, decisions)
	PrintNextSteps(out, []Hint{
		{Cmd: "hap signatures list", Why: "confirm it is gone"},
		{Cmd: "hap escalations", Why: "this situation escalates again until it is re-learned"},
	})
	return nil
}

// signaturesReset returns a signature to a fresh rule: shadow mode, zero
// consecutive-confirmation count, and a cleared confidence (pre-reset decisions
// stop counting). Decision history is kept and the learned answer is retained;
// the rule must re-earn N confirmations to re-graduate.
func signaturesReset(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	prefix, rest := splitLeadingID(args)
	fs := flag.NewFlagSet("signatures reset", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "skip the interactive confirmation")
	fs.SetOutput(out)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if prefix == "" && fs.NArg() > 0 {
		prefix = fs.Arg(0)
	}
	if prefix == "" {
		return fmt.Errorf("usage: signatures reset <sig-or-prefix> [--yes] (see: hap signatures list)")
	}
	target := prefix
	if !*yes {
		row, _, err := app.SignatureDetail(ctx, prefix)
		if err != nil {
			return err
		}
		target = row.Signature
		printSignatureRow(out, row, graduationN(app))
		if !stdinIsTTY() {
			return fmt.Errorf("resetting a signature clears its confidence and streak; rerun as: signatures reset %s --yes", row.Signature)
		}
		fmt.Fprintf(out, "type 'yes' to reset %s to a fresh rule (shadow, streak → 0, confidence cleared): ", shortSignature(row.Signature))
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("read confirmation: %w", err)
		}
		if strings.TrimSpace(line) != "yes" {
			fmt.Fprintln(out, "aborted")
			return nil
		}
	}
	sig, err := app.ResetSignatureGraduation(ctx, target)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "reset signature %s to a fresh rule (shadow, streak 0, confidence cleared); decision history kept\n", sig)
	PrintNextSteps(out, []Hint{
		{Cmd: "hap signatures show " + sig, Why: "confirm the mode and streak"},
		{Cmd: "hap escalations", Why: "it asks again now; confirm the right answer to re-teach it"},
	})
	return nil
}

// signaturesConfirm moves a rule's confirmation streak by --delta (default +1)
// and re-evaluates its mode: reaching graduation_n graduates it when live
// confidence also clears the threshold, and falling below graduation_n demotes
// a graduated rule back to shadow. The CLI twin of the Rules tab's `+`/`-`.
//
// There is deliberately NO --yes gate. `delete` and `reset` have one because
// they destroy history; this keeps every decision row, the decision floor and
// the cached snapshot, and is undone by the opposite delta.
func signaturesConfirm(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	prefix, rest := splitLeadingID(args)
	fs := flag.NewFlagSet("signatures confirm", flag.ContinueOnError)
	delta := fs.Int("delta", 1, "signed change to the confirmation streak (e.g. -1)")
	fs.SetOutput(out)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if prefix == "" && fs.NArg() > 0 {
		prefix = fs.Arg(0)
	}
	if prefix == "" {
		return fmt.Errorf("usage: signatures confirm <sig-or-prefix> [--delta N] (see: hap signatures list)")
	}
	if *delta == 0 {
		return fmt.Errorf("--delta 0 would change nothing; pass a non-zero value")
	}
	got, err := app.AdjustSignatureConfirmations(ctx, prefix, *delta)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "signature %s %s\n", got.Signature, got.Summary())
	hints := []Hint{{Cmd: "hap signatures show " + got.Signature, Why: "confirm the mode and streak"}}
	switch {
	case got.Graduated():
		hints = append(hints, Hint{Cmd: "hap signatures reset " + got.Signature + " --yes",
			Why: "back to shadow if it acts wrongly"})
	case got.ConfidenceBlocked():
		hints = append(hints, Hint{Cmd: "hap escalations",
			Why: "confirm this situation to give the rule the decision history it needs"})
	}
	PrintNextSteps(out, hints)
	return nil
}

func printSignatureRow(out io.Writer, r frontend.SignatureRow, graduationN int) {
	fmt.Fprintf(out, "signature:   %s\n", r.Signature)
	fmt.Fprintf(out, "situation:   %s\tagent type: %s\n", r.SituationType, orDash(r.AgentType))
	fmt.Fprintf(out, "mode:        %s\tstreak: %d/%d\tconfidence: %s\n",
		r.Mode, r.ConsecutiveConfirmations, graduationN, r.ConfidenceLabel())
	fmt.Fprintf(out, "top action:  %q over %d decision(s)\n", r.TopAction, r.Decisions)
	fmt.Fprintf(out, "updated:     %s\n", r.UpdatedAt.Format(time.RFC3339))
	// Only with aging on (frontend.RuleAging): where the rule stands on the
	// decay clock and what happens to it next, which is otherwise the one
	// thing about a score that the decisions listed below cannot explain.
	if r.Aging != "" {
		fmt.Fprintf(out, "aging:       %s\n", r.Aging)
	}
}

// graduationN reads the live graduation threshold for streak display.
func graduationN(app *frontend.App) int {
	if cfg, err := app.Config(); err == nil && cfg.Learning.GraduationN > 0 {
		return cfg.Learning.GraduationN
	}
	return config.Default().Learning.GraduationN
}

// shortSignature abbreviates a signature for one-line listings.
func shortSignature(sig string) string {
	return domain.ShortSignature(sig)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// stdinIsTTY reports whether stdin is an interactive terminal;
// scripted/non-TTY deletes must pass --yes explicitly.
func stdinIsTTY() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

func rename(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return fmt.Errorf("usage: rename [--node <label|id>] <agent-or-name> <new-name> (see: hap agents)")
	}
	res, err := app.RenameAgentOn(ctx, nodeID, rest[0], rest[1])
	if err != nil {
		return err
	}
	// res.Name, not the requested one: agent_names is unique PER NODE, so a
	// collision resolves in a namespace the operator may not be able to see.
	fmt.Fprintf(out, "agent %q%s is now named %q (task-source selectors match this name)\n",
		rest[0], label, res.Name)
	if res.SessionSyncMayRevert {
		fmt.Fprintf(out, "note: that node syncs agent names from Claude session names, "+
			"so this one may be re-adopted on its next capture\n")
	}
	return nil
}

func setAgentDisabled(ctx context.Context, app *frontend.App, out io.Writer,
	args []string, disabled bool) error {
	verb := "enable"
	state := "enabled"
	if disabled {
		verb = "disable"
		state = "disabled"
	}
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return fmt.Errorf("usage: %s [--node <label|id>] <agent-name-or-pane-id> (see: hap agents)", verb)
	}
	if err := app.SetAgentDisabledOn(ctx, nodeID, rest[0], disabled); err != nil {
		return err
	}
	fmt.Fprintf(out, "agent %q%s %s\n", rest[0], label, state)
	return nil
}

// setAgentSnoozed is setAgentDisabled's sibling for the quiet switch. Kept
// separate rather than parameterised further: the two verbs say different things
// to the operator and their messages have to be able to diverge.
func setAgentSnoozed(ctx context.Context, app *frontend.App, out io.Writer,
	args []string, snoozed bool) error {
	verb := "unsnooze"
	state := "unsnoozed"
	if snoozed {
		verb = "snooze"
		state = "snoozed"
	}
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return fmt.Errorf("usage: %s [--node <label|id>] <agent-name-or-pane-id> (see: hap agents)", verb)
	}
	if err := app.SetAgentSnoozedOn(ctx, nodeID, rest[0], snoozed); err != nil {
		return err
	}
	fmt.Fprintf(out, "agent %q%s %s\n", rest[0], label, state)
	if snoozed {
		fmt.Fprintf(out, "its approvals are still answered; the snooze lifts by itself when it next works\n")
	}
	return nil
}

// declareWait is the AGENT-facing verb of the three per-agent switches: `hap
// disable` and `hap snooze` are things an operator does TO an agent, this is
// something an agent says ABOUT ITSELF (#508).
//
// Which is why it defaults its target to HERDR_PANE_ID rather than requiring
// one. An agent id IS its herdr pane id, so an agent running this inside its
// own pane needs no argument and — more to the point — cannot accidentally
// name a sibling: the id comes from the environment herdr set, not from
// anything the model wrote. An operator declaring on someone else's behalf
// passes --agent explicitly.
func declareWait(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	// Parsed by hand rather than with a FlagSet, and the reason is the whole
	// call shape: `hap wait 20m --reason "cold build"` is what an agent will
	// write, and flag.Parse stops at the first non-flag argument, so the
	// duration first would swallow --reason as a second positional. Reordering
	// is not an answer either — the natural spelling has to work.
	var (
		agent, reason string
		clear         bool
		positional    []string
	)
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		value := func(name string) (string, error) {
			if v, ok := strings.CutPrefix(arg, name+"="); ok {
				return v, nil
			}
			if i+1 >= len(rest) {
				return "", fmt.Errorf("%s requires a value", name)
			}
			i++
			return rest[i], nil
		}
		switch {
		case arg == "--clear":
			clear = true
		case arg == "--agent" || strings.HasPrefix(arg, "--agent="):
			if agent, err = value("--agent"); err != nil {
				return err
			}
		case arg == "--reason" || strings.HasPrefix(arg, "--reason="):
			if reason, err = value("--reason"); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("unknown flag %q; see `hap help wait`", arg)
		default:
			positional = append(positional, arg)
		}
	}
	target := strings.TrimSpace(agent)
	if target == "" && nodeID != "" {
		// HERDR_PANE_ID names a pane on THIS machine. Pane ids are compact and
		// node-local, so sending it to another node would declare a wait on
		// whichever agent happens to hold the same id over there.
		return fmt.Errorf("--node needs --agent: this pane's id means nothing on another machine (see: hap agents)")
	}
	if target == "" {
		target = strings.TrimSpace(os.Getenv("HERDR_PANE_ID"))
	}
	if target == "" {
		return fmt.Errorf("no agent to declare for: run this inside the agent's own herdr pane, or pass --agent <agent-name-or-pane-id> (see: hap agents)")
	}

	var d time.Duration
	switch {
	case clear:
		if len(positional) > 0 {
			return fmt.Errorf("--clear takes no duration; it ends the wait now")
		}
	case len(positional) != 1:
		return fmt.Errorf("usage: hap wait [--node <label|id>] [--agent <agent>] <duration> [--reason <text>]  (or: hap wait --clear)")
	default:
		d, err = time.ParseDuration(positional[0])
		if err != nil {
			return fmt.Errorf("%q is not a duration: write it with a unit, e.g. 20m, 45m or 1h30m", positional[0])
		}
	}
	if err := domain.ValidateWaitDuration(d); err != nil {
		return err
	}
	if err := app.DeclareAgentWaitOn(ctx, nodeID, target, d, reason); err != nil {
		return err
	}
	if d == 0 {
		fmt.Fprintf(out, "wait cleared for agent %q%s\n", target, label)
		return nil
	}
	fmt.Fprintf(out, "agent %q%s is waiting for %s\n", target, label, d)
	fmt.Fprintf(out, "hap will not offer it work or raise notices about its queue until then; its prompts are still answered\n")
	return nil
}

func status(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	stderrTail := fs.Bool("stderr", false, "also print the captured daemon stderr (the crash output the status line only names)")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (usage: hap status [--stderr])", fs.Arg(0))
	}
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		if h := app.AssessDaemonHealth(); h.StartingExplains(err) {
			printStarting(out, h)
			return ErrUnhealthy
		}
		return err
	}
	state := "running"
	if st.Paused {
		state = "PAUSED (kill switch active)"
	}
	fmt.Fprintf(out, "automation:          %s\n", state)
	switch {
	case !st.FullSelfPrompting:
		fmt.Fprintf(out, "full self-prompting: off\n")
	case st.FullSelfPromptingBlocked != "":
		fmt.Fprintf(out, "full self-prompting: ON but INACTIVE — %s\n", st.FullSelfPromptingBlocked)
	default:
		fmt.Fprintf(out, "full self-prompting: ON — escalations with a proposed answer are answered automatically\n")
	}
	// Daemon health combines the lock, heartbeat, and crash-loop breaker into
	// one assessment shared with the TUI banner (frontend.AssessDaemonHealth),
	// so CLI and TUI can never disagree about whether the daemon is healthy.
	h := app.AssessDaemonHealth()
	if app.DaemonInfo != nil {
		label := fmt.Sprintf("running %s (pid %d)", daemonlock.VersionLabel(h.Version), h.PID)
		switch {
		case !h.Running && h.GaveUp:
			// Respawns are suppressed until the [embedding] config changes.
			fmt.Fprintf(out, "daemon:              NOT STARTING — crash-loop breaker gave up: %s\n", h.Reason)
		case !h.Running && h.CrashLooping:
			// Down with a recent boot cluster: crashing and being respawned.
			fmt.Fprintf(out, "daemon:              DOWN — crash-looping (%d restarts recently); recent output: %s\n",
				h.RecentRestarts, h.StderrLog)
		case !h.Running:
			fmt.Fprintf(out, "daemon:              not running\n")
		case h.Hung:
			// A held lock with a dead heartbeat: alive but not progressing (or
			// mid-crash-loop). Point at the captured stderr for the reason; if
			// it is also a different binary, keep the --ensure remedy visible.
			line := fmt.Sprintf("%s — NOT RESPONDING (last heartbeat %s ago); recent output: %s",
				label, roundDuration(h.HeartbeatAge), h.StderrLog)
			if h.VersionStale {
				line += fmt.Sprintf(" [also STALE: binary is %s; run: hap daemon --ensure]", buildinfo.Version)
			}
			fmt.Fprintf(out, "daemon:              %s\n", line)
		case h.BinaryReplaced:
			// Alive and beating, but its own binary is gone: it can no longer
			// spawn the MCP server or the embed worker, so every consult comes
			// back empty. Worse than STALE; the same remedy fixes it.
			fmt.Fprintf(out, "daemon:              %s — BINARY REMOVED (upgraded underneath it); LLM consults cannot run; run: hap daemon --ensure\n",
				label)
		case h.VersionStale:
			// A holder from another binary keeps old bugs alive; make the
			// mismatch and the remedy impossible to miss.
			fmt.Fprintf(out, "daemon:              %s — STALE, binary is %s; run: hap daemon --ensure\n",
				label, buildinfo.Version)
		default:
			fmt.Fprintf(out, "daemon:              %s\n", label)
		}
	}
	if len(st.Nodes) > 1 {
		// Fleet-wide under a shared store, so say how many are this machine's.
		fmt.Fprintf(out, "pending escalations: %d (%d on this node)\n", st.PendingEscalations, st.PendingEscalationsHere)
	} else {
		fmt.Fprintf(out, "pending escalations: %d\n", st.PendingEscalations)
	}
	// The count alone cannot say whether 0 means "nothing is running" or
	// "nobody has looked", which is the whole reason the roster records when
	// it was published.
	if problem := st.RosterProblem(); problem != "" {
		fmt.Fprintf(out, "monitored agents:    %d (unknown — %s)\n", len(st.MonitoredAgents), problem)
	} else {
		fmt.Fprintf(out, "monitored agents:    %d\n", len(st.MonitoredAgents))
	}
	// Only when the store is shared: one node is the normal case and needs
	// no line. Paused remote nodes are named — a paused herd somewhere else is
	// exactly what an operator looking at one screen would otherwise miss.
	if total, stale := st.RemoteNodes(time.Now()); total > 0 {
		fmt.Fprintf(out, "other nodes:         %d (%d stale, %d agents)", total, stale, len(st.RemoteAgents))
		var paused []string
		for id := range st.PausedNodes {
			paused = append(paused, st.NodeLabel(id))
		}
		if len(paused) > 0 {
			sort.Strings(paused)
			fmt.Fprintf(out, "; paused: %s", strings.Join(paused, ", "))
		}
		fmt.Fprintln(out)
	}
	// Where task lists live, and why they cannot be reached when they cannot.
	// `hap status` is the surface an operator runs first, so a broken store
	// becomes visible without having to think to run `task-source provider`.
	if cfg, cfgErr := app.Config(); cfgErr == nil {
		printTaskStoreLine(out, cfg)
	}
	// The crash-loop breaker's auto-disable is the authoritative state and
	// replaces the config-derived line (which can't know matching was forced
	// off); it latches until the [embedding] config changes.
	switch {
	case h.EmbeddingAutoDisabled:
		fmt.Fprintf(out, "semantic matching:   AUTO-DISABLED by crash-loop breaker — %s\n", h.Reason)
	case st.Embedding != "":
		fmt.Fprintf(out, "semantic matching:   %s\n", st.Embedding)
	}
	// The re-ranking judge, when one is configured. It sits between cosine and
	// BM25, so it belongs right under the semantic-matching line — and it has to
	// be printed at all because its failure mode is invisible: a judge that
	// errors on every call silently degrades to the plain cosine answer.
	if cfg, cfgErr := app.Config(); cfgErr == nil {
		if line := frontend.RerankSummary(cfg); line != "" {
			fmt.Fprintf(out, "rule re-ranking:     %s\n", line)
		}
	}
	// A running embedder can still be soft-degraded (embed calls latched to
	// text fallback) — the config-derived line above would otherwise hide it.
	if h.EmbedderDegraded {
		fmt.Fprintf(out, "embedder health:     DEGRADED at runtime — %s\n", h.EmbedderNote)
	}
	if h.FleetSyncLine != "" {
		fmt.Fprintf(out, "fleet sync:          %s\n", h.FleetSyncLine)
	}
	for i, line := range h.ChatLines {
		label := "chat:"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(out, "%-20s %s\n", label, line)
	}
	// A pause has the same CONSEQUENCE as isolation and a completely different
	// remedy, so it says both: what is not happening, and the one key that
	// ends it. Not a warning — the operator asked for this.
	if h.FleetSyncPaused {
		fmt.Fprintf(out, "  fleet sync PAUSED — the other nodes' escalations and agents are not visible here,\n"+
			"                     and this node's are not reaching them. Resume with:\n"+
			"                     hap config set database.sync_paused false\n")
	}
	// What an isolated node means, not just that a handshake failed: every
	// fleet read on this machine is silently incomplete while it lasts, and
	// nothing else on this page says so.
	if h.FleetSyncIsolated {
		fmt.Fprintf(out, "  fleet sync ISOLATED — the other nodes' escalations and agents are not visible here,\n"+
			"                       and this node's are not reaching them\n")
	}
	// The evidence: the descriptor budget as it stood at the failure, and
	// whether an automatic restart has already been spent on it.
	for _, line := range h.FleetSyncDiagLines {
		fmt.Fprintf(out, "  fleet sync %s\n", line)
	}
	if h.OrchestratorLine != "" {
		fmt.Fprintf(out, "orchestrator:        %s\n", h.OrchestratorLine)
	}
	// agy asks approval per file outside its start directory, so an agent
	// launched in the wrong one turns every file read into a round trip. The
	// remedy is in the line because the observation alone is not actionable:
	// an operator seeing two directory paths would not know that RESTARTING
	// the agent is what stops the prompts.
	for _, line := range h.AgyWorkspaceLines {
		fmt.Fprintf(out, "  agy workspace: %s\n", line)
	}
	// The evidence behind the state: which budgets are in force, how many calls
	// hit them, and the last error. Printed even when NOT degraded, so a run of
	// timeouts is visible before the latch trips (the diag lines are empty
	// unless something actually failed).
	for _, line := range h.EmbedderDiagLines {
		fmt.Fprintf(out, "  embedder %s\n", line)
	}
	if st.Drift.Detected {
		// Same shape as the STALE-daemon line: the mismatch and the remedy
		// in one glance.
		fmt.Fprintf(out, "embedding drift:     %d of %d rules embedded with a previous model; run: hap signatures reembed\n",
			st.Drift.Stale, st.Drift.Total)
	}
	if st.LatestKill != nil {
		fmt.Fprintf(out, "last kill event:     %s by %s at %s\n",
			st.LatestKill.State, st.LatestKill.Author, st.LatestKill.CreatedAt.Format(time.RFC3339))
	}
	if cfg, err := config.Load(app.ConfigPath); err == nil {
		printDiskLine(out, app.StateDir, cfg)
	}
	// The full crash output, on request. The health lines above name the log
	// file but only ever quote a one-line summary of it, which was enough to
	// know something crashed and never enough to know why — reading the whole
	// tail was TUI-only until now.
	if *stderrTail {
		path, tail := app.DaemonStderrTail()
		fmt.Fprintf(out, "\ndaemon stderr (%s):\n", orDash(path))
		if tail == "" {
			fmt.Fprintln(out, "  (empty — the daemon has written nothing to stderr)")
		} else {
			for _, line := range strings.Split(tail, "\n") {
				fmt.Fprintf(out, "  %s\n", line)
			}
		}
	}
	// The footer is built from what this status actually found, so the first
	// suggestion is always the one that matters: revive the daemon, lift the
	// kill switch, or work the queue.
	var hints []Hint
	if app.DaemonInfo != nil && (!h.Running || h.Hung || h.VersionStale || h.BinaryReplaced) {
		// --ensure is a no-op for a HUNG daemon at the current version and
		// path (EnsureFresh returns early on "already the binary we would
		// start"), which is the state this hint most often fires in, so name
		// the flag that always acts.
		hints = append(hints, Hint{Cmd: "hap daemon --restart", Why: "stop the daemon whatever state it is in, and start a fresh one"})
	}
	if st.Paused {
		hints = append(hints, Hint{Cmd: "hap resume", Why: "lift the kill switch so hap answers again"})
	}
	if st.Drift.Detected {
		hints = append(hints, Hint{Cmd: "hap signatures reembed", Why: "re-embed rules for the current model"})
	}
	if st.FullSelfPrompting && st.FullSelfPromptingBlocked != "" {
		hints = append(hints, Hint{Cmd: "hap config set " + frontend.FSPFieldKey + " false",
			Why: "full self-prompting is inactive (" + st.FullSelfPromptingBlocked + "); fix the precondition or turn it off"})
	}
	if st.PendingEscalations > 0 {
		hints = append(hints, Hint{Cmd: "hap escalations", Why: fmt.Sprintf("answer the %d waiting decision(s)", st.PendingEscalations)})
	} else {
		hints = append(hints, Hint{Cmd: "hap escalations", Why: "the queue of decisions hap wants a human for"})
	}
	hints = append(hints,
		Hint{Cmd: "hap agents", Why: "which agents are watched, and their state"},
		Hint{Cmd: "hap audit --limit 20", Why: "what hap decided recently, and why"})
	PrintNextSteps(out, hints)

	// A hung daemon or a latched crash-loop give-up is a failure state: exit
	// non-zero so scripted checks and the operator notice, even though the
	// status body already explained it.
	if h.Hung || h.GaveUp || h.CrashLooping || h.BinaryReplaced {
		return ErrUnhealthy
	}
	return nil
}

// printStarting is the status of a daemon that is still opening the shared
// database: nothing can be read from the store yet, only how far it is.
func printStarting(out io.Writer, h frontend.DaemonHealth) {
	fmt.Fprintf(out, "automation:          not yet — no agent is watched until hap has started\n")
	since := ""
	if h.StartupFor > 0 {
		since = ", " + roundDuration(h.StartupFor) + " so far"
	}
	fmt.Fprintf(out, "daemon:              starting %s (pid %d%s)\n", daemonlock.VersionLabel(h.Version), h.PID, since)
	fmt.Fprintf(out, "progress:            %s\n", h.Startup.Line())
	if h.Hung {
		fmt.Fprintf(out, "                     NOT RESPONDING: last reported %s ago — run `hap daemon --restart`\n", roundDuration(h.HeartbeatAge))
	}
	if h.FleetSyncLine != "" {
		fmt.Fprintf(out, "fleet sync:          %s\n", h.FleetSyncLine)
		fmt.Fprintf(out, "                     hap keeps trying; if this does not go away, check the [database] settings\n")
	}
	PrintNextSteps(out, []Hint{{Cmd: "hap status", Why: "see how far it is; it carries on in the background"}})
}

// roundDuration renders a heartbeat age compactly for status output ("45s",
// "2m0s"), dropping sub-second noise and flooring at zero.
func roundDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

func agents(ctx context.Context, app *frontend.App, out io.Writer) error {
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		return err
	}
	// One clock reading for the whole listing: a declared wait is compared
	// against it in both loops, and two readings could render the same agent
	// as waiting in one and lapsed in the other.
	now := time.Now()
	if len(st.MonitoredAgents) == 0 {
		// "Nothing is running" and "nobody has looked" are different answers,
		// and since the herd is read from what the daemon publishes, the
		// second is now the likelier one. Reporting it as an empty herd sends
		// an operator looking for agents that are running fine.
		if problem := st.RosterProblem(); problem != "" {
			fmt.Fprintf(out, "%s\n", problem)
			PrintNextSteps(out, []Hint{
				{Cmd: "hap daemon --restart", Why: "start the daemon, or replace one that has stopped reporting"},
				{Cmd: "hap status", Why: "see whether it is running and subscribed"},
			})
			return nil
		}
		fmt.Fprintln(out, "no agents detected (is herdr running?)")
		PrintNextSteps(out, []Hint{
			{Cmd: "hap status", Why: "check the daemon is running and subscribed"},
			{Cmd: "hap daemon --ensure", Why: "start it if it is not"},
		})
		return nil
	}
	// Working directories are fetched only here (and by the TUI): they cost a
	// `herdr pane get` per agent, so GetStatus does not pay for them.
	app.FillAgentCwds(ctx, &st)
	// Permission modes cost a `herdr pane read` per agent for the same reason,
	// and are read fresh every time: the mode is exactly what an operator flips
	// by hand mid-session, so a cached one would lie.
	app.FillAgentModes(ctx, &st)
	for _, a := range st.MonitoredAgents {
		name := st.AgentName(a.AgentID)
		if name == "" {
			name = "-"
		}
		// A THIRD value in the existing column rather than a new one: the row
		// is tab-separated and scripts parse it by field number, so inserting
		// a column would shift cwd, mode and node for every existing reader.
		// "disabled" wins over "snoozed" — it is the stronger state, and an
		// agent carrying both is one hap will not act on at all. A declared
		// wait comes last of the three: it is the weakest and the shortest
		// lived, and it carries a deadline the other two do not, so it renders
		// as "waiting 14m" rather than a bare word.
		automation := "enabled"
		switch w, waiting := st.AgentWaiting(a.AgentID, now); {
		case st.AgentDisabled(a.AgentID):
			automation = "disabled"
		case st.AgentSnoozed(a.AgentID):
			automation = "snoozed"
		case waiting:
			automation = "waiting " + domain.ShortDuration(w.Remaining(now))
		}
		// Appended AFTER cwd, deliberately: inserting it mid-row would shift
		// cwd from field 6 to field 7 and silently break every existing
		// `cut -f6` / `awk '{print $6}'` that reads a working directory.
		//
		// A dash covers both "this agent type has no mode toggle" and "its
		// footer was not readable just now" — neither is a mode, and inventing
		// one here would be the same mistake the domain parser refuses to make.
		mode := string(st.AgentMode(a.AgentID))
		if mode == "" {
			mode = "-"
		}
		// Working directory last: it is the widest, most variable column, and
		// best-effort — a dash when herdr cannot report one, so the field count
		// stays constant for anything parsing this output.
		cwd := st.AgentCwd(a.AgentID)
		if cwd == "" {
			cwd = "-"
		}
		// The node label is the LAST field, after mode, for the same reason
		// mode came after cwd: nothing already parsing this row moves.
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			name, a.AgentID, a.AgentType, a.Status, automation, cwd, mode, st.NodeLabel(st.NodeID))
	}
	// Other machines' agents, as their daemons published them, after ours.
	// Their mode is never read remotely, and a node whose daemon has stopped
	// reporting says so in the status field rather than pretending to be live.
	for _, r := range st.RemoteAgents {
		automation := "enabled"
		switch {
		case r.Disabled:
			automation = "disabled"
		case r.Snoozed:
			automation = "snoozed"
		case r.Wait.Active(now):
			automation = "waiting " + domain.ShortDuration(r.Wait.Remaining(now))
		}
		status := r.Status
		if r.Stale {
			status += " (stale)"
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			orDash(r.Name), r.AgentID, r.AgentType, status, automation, orDash(r.Cwd), "-", r.NodeLabel)
	}
	// The first column is the handle every other command takes, so the footer
	// spells the follow-ups with <agent> in that position.
	PrintNextSteps(out, []Hint{
		{Cmd: "hap task <agent> list", Why: "the agent's task list, with its numbers"},
		{Cmd: "hap rename <agent-or-pane-id> <name>", Why: "give it a short name task sources can select"},
		{Cmd: "hap capture <agent>", Why: "re-classify its pane now"},
		{Cmd: "hap disable <agent>", Why: "stop hap answering for this one agent"},
	})
	return nil
}

func escalations(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "prune":
			return escalationsPrune(ctx, app, out, args[1:])
		case "retry":
			return escalationsRetry(ctx, app, out, args[1:])
		}
		return fmt.Errorf("usage: escalations [prune [minutes] | retry <audit-id>] (see: hap help escalations)")
	}
	esc, err := app.Escalations(ctx)
	if err != nil {
		return err
	}
	if len(esc) == 0 {
		fmt.Fprintln(out, "no pending escalations")
		PrintNextSteps(out, []Hint{
			{Cmd: "hap status", Why: "is automation running at all?"},
			{Cmd: "hap audit --limit 20", Why: "what hap answered without asking"},
			{Cmd: "hap agents", Why: "which agents are being watched"},
		})
		return nil
	}
	// The status snapshot carries every node's names, so a row another machine
	// raised is labelled name@node rather than mislabelled with a local agent
	// that happens to share its pane id.
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		return err
	}
	rules, gradN := ruleIndex(ctx, app)
	for _, e := range esc {
		agent := st.RecordAgent(e)
		rule := "none yet"
		if row, ok := rules[e.Signature]; ok {
			rule = frontend.RuleSummary(row, gradN)
			// Rule-gated: how this situation resolved to that rule.
			if via := frontend.MatchSummary(e); via != "" {
				rule += "; " + via
			}
		}
		fmt.Fprintf(out, "#%d\t%s\t%s\t%s\tagent=%s\tllm=%s\tsuggestion=%q\trule=[%s]\tnode=%s\n",
			e.ID, e.CreatedAt.Format("15:04:05"), e.SituationType, e.Rationale, agent,
			llmConfCLI(e.LLMConfidence), e.Suggestion, rule, st.NodeLabel(e.NodeID))
		// Embedding failure is shown even without a matched rule — it explains
		// why a paraphrase may have failed to match semantically.
		if e.EmbedError != "" {
			fmt.Fprintf(out, "\tembedding failed: %s\n", e.EmbedError)
		}
	}
	fmt.Fprintf(out, "\n%d pending\n", len(esc))
	// The footer carries a REAL id — the first row printed, which is the newest
	// pending one — so a caller can copy a line verbatim instead of translating
	// a placeholder.
	id := esc[0].ID
	hints := []Hint{
		{Cmd: fmt.Sprintf("hap confirm %d --send", id), Why: "the suggestion is right — accept and deliver it"},
		{Cmd: fmt.Sprintf("hap resolve %d --action TEXT --send", id), Why: "it is wrong — record and send the right answer (@noop = no reply needed)"},
		{Cmd: fmt.Sprintf("hap dismiss %d", id), Why: "drop it; nothing sent or learned"},
		{Cmd: "hap escalations prune 120", Why: "dismiss everything older than 2 hours"},
	}
	// When the escalation whose id the footer carries was forced by a builtin
	// (seed) never-auto rule tripping on this repo's benign wording, point at the
	// exact command to silence just that one rule. Gated on esc[0] — the SAME row
	// as the confirm/dismiss ids above — so the hint always refers to the
	// escalation being acted on, never an unrelated older row in a mixed queue.
	// Gated on the rule having FORCED this escalation, not merely being named
	// in its rationale: the variance guard appends the same diagnostic to its
	// own, so a [variance_guard] row would otherwise get a hint offering to
	// disable a rule that is not why it escalated.
	if rule, ok := domain.SeedRuleForcedEscalation(esc[0].Rationale); ok {
		hints = append(hints, Hint{
			Cmd: fmt.Sprintf("hap config rules disable-seed %s", domain.SeedRuleID(rule.Pattern)),
			Why: fmt.Sprintf("a builtin safety rule blocked escalation #%d — silence it if it is too aggressive for this repo", id),
		})
	}
	PrintNextSteps(out, hints)
	return nil
}

// escalationsPrune dismisses pending escalations older than the given age
// in minutes (default 360). Audit rows are kept; nothing is sent or learned.
//
// Without --node it prunes EVERY node, matching the queue `hap escalations`
// prints. --node scopes it to one machine.
func escalationsPrune(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	// Whether --node was SPELLED, which splitNodeFlag cannot answer on its own:
	// it collapses `--node <this machine>` to an empty node id, the same value
	// it returns when the flag is absent. For rename and friends those two are
	// the same request; here they are opposites — one prunes this node, the
	// other prunes the fleet.
	scoped := slices.ContainsFunc(args, func(arg string) bool {
		return arg == "--node" || strings.HasPrefix(arg, "--node=")
	})
	// splitNodeFlag, not nodeFlag: this verb takes a positional [minutes], and
	// nodeFlag refuses any leftover argument.
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return err
	}
	minutes := frontend.DefaultPruneMinutes
	if len(rest) > 1 {
		return fmt.Errorf("usage: escalations prune [minutes] [--node <label|id>] (see: hap help escalations)")
	}
	if len(rest) == 1 {
		v, err := strconv.Atoi(rest[0])
		if err != nil || v <= 0 {
			return fmt.Errorf("invalid age %q — whole minutes, e.g. escalations prune 120", rest[0])
		}
		minutes = v
	}
	var n int64
	scope := ""
	if scoped {
		if label == "" {
			label = " on this node"
		}
		scope = label
		n, err = app.PruneEscalationsOn(ctx, time.Duration(minutes)*time.Minute, nodeID)
	} else {
		if nodes, e := app.Store.ListNodes(ctx); e == nil && len(nodes) > 1 {
			scope = fmt.Sprintf(" across %d nodes", len(nodes))
		}
		n, err = app.PruneEscalations(ctx, time.Duration(minutes)*time.Minute)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "pruned %d escalation(s)%s older than %d minute(s); audit rows kept as dismissed\n", n, scope, minutes)
	PrintNextSteps(out, []Hint{
		{Cmd: "hap escalations", Why: "what is still pending"},
		{Cmd: "hap audit --limit 20", Why: "the pruned rows are kept here as dismissed"},
	})
	return nil
}

// escalationsRetry re-invokes the operator LLM on an escalation whose consult
// failed or timed out (or re-runs a failed learn-from-correction), which was
// previously reachable only from the TUI. The request is queued; the daemon
// re-drives the consult against the agent's LIVE pane on its next reload, so
// the answer reflects the screen as it is now, not the one that failed.
func escalationsRetry(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: escalations retry <audit-id> (see: hap escalations)")
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid audit id %q", args[0])
	}
	if err := app.RetryLLM(ctx, id); err != nil {
		return err
	}
	fmt.Fprintf(out, "LLM re-consult queued for escalation #%d\n", id)
	PrintNextSteps(out, []Hint{
		{Cmd: "hap escalations", Why: "the queue — the row updates once the daemon re-consults"},
		{Cmd: "hap status", Why: "the daemon must be running to pick the retry up"},
	})
	return nil
}

// dismiss removes pending escalations from the queue without responding.
func dismiss(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: dismiss <audit-id> [<audit-id>...] (see: hap escalations)")
	}
	for _, arg := range args {
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid audit id %q", arg)
		}
		if err := app.Dismiss(ctx, id); err != nil {
			return err
		}
		fmt.Fprintf(out, "dismissed escalation #%d (audit row kept; nothing sent or learned)\n", id)
	}
	return nil
}

// llmConfCLI renders an audit/escalation row's LLM confidence: the 0-100
// score, or "-" when the row carries no LLM score.
func llmConfCLI(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

// ruleIndex loads the learned signatures keyed by signature, plus the
// graduation N, for annotating escalation/audit rows with their matched
// rule. Degrades to an empty index on error — the listing must not fail
// because rule enrichment did.
func ruleIndex(ctx context.Context, app *frontend.App) (map[string]frontend.SignatureRow, int) {
	gradN := 5
	if cfg, err := app.Config(); err == nil {
		gradN = cfg.Learning.GraduationN
	}
	rows, err := app.Signatures(ctx, domain.SignatureFilter{})
	if err != nil {
		return map[string]frontend.SignatureRow{}, gradN
	}
	return frontend.IndexSignatures(rows), gradN
}

func audit(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	limit := fs.Int("limit", 30, "number of records")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	recs, err := app.Audit(ctx, *limit)
	if err != nil {
		return err
	}
	// The audit log is fleet-wide under a shared store, so each row names the
	// machine it happened on — APPENDED, so every existing field keeps its
	// position for the parsers reading this listing.
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		return err
	}
	rules, _ := ruleIndex(ctx, app)
	for _, r := range recs {
		rule := "-"
		if row, ok := rules[r.Signature]; ok {
			rule = string(row.Mode)
		}
		// agent= and by= are APPENDED rather than folded into the positional
		// columns: these rows are tab-separated and parsed by scripts, so a new
		// keyed token beside node= cannot shift a field anything already reads.
		// node= stays LAST, as every fleet listing ends with its machine.
		// by= names who settled the row (operator / orchestrator), "-" when
		// nobody is named.
		fmt.Fprintf(out, "#%d\t%s\t%s\t%s\t%s\tconf=%s\tllm=%s\trule=%s\t%s\tagent=%s\tby=%s\tnode=%s\n",
			r.ID, r.CreatedAt.Format("01-02 15:04:05"), frontend.AuditStatusLabel(r), r.SituationType,
			r.Action, frontend.ConfidenceLabel(r.Confidence), llmConfCLI(r.LLMConfidence), rule, r.Rationale,
			st.RecordAgent(r), orDash(r.Actor), st.NodeLabel(r.NodeID))
	}
	return nil
}

// confirmNextSteps is the footer for a confirm that actually confirmed. It is
// shared with the registry entry, which renders it on the --help page.
var confirmNextSteps = []Hint{
	{Cmd: "hap escalations", Why: "see what is still pending"},
	{Cmd: "hap signatures list", Why: "check whether the rule graduated"},
	{Cmd: "hap audit --limit 10", Why: "verify the action was recorded/delivered"},
}

func confirm(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	idArg, rest := splitLeadingID(args)
	fs := flag.NewFlagSet("confirm", flag.ContinueOnError)
	send := fs.Bool("send", false, "also deliver the confirmed action to the agent pane")
	fs.SetOutput(out)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if idArg == "" && fs.NArg() > 0 {
		idArg = fs.Arg(0)
	}
	if idArg == "" {
		return fmt.Errorf("usage: confirm <audit-id> [--send] (see: hap escalations)")
	}
	id, err := strconv.ParseInt(idArg, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid audit id %q", idArg)
	}
	// Detect a generated-task suggestion up front so the success line can say
	// the tasks were queued to the agent's declared list. Without --send they
	// are only appended (the daemon delivers the first on the agent's next
	// idle), so confirming without --send is the way to accept a suggestion for
	// a busy agent without interrupting it (issue #180).
	genTask := false
	where := ""
	if audit, gerr := app.Store.GetAudit(ctx, id); gerr == nil && audit != nil {
		genTask = strings.HasPrefix(audit.Suggestion, domain.SuggestTaskPrefix)
		where = remoteNodeSuffix(ctx, app, audit)
	}
	if err := app.Confirm(ctx, id, *send); err != nil {
		// A [no_task_source] row with no suggestion is a NOTICE, not a failed
		// command: nothing was ever answerable, and the fix is a config change.
		// Print what to do and exit 0 — an `error:` prefix and a non-zero status
		// would say the plugin broke, which is how this used to read.
		var notice *frontend.NoTaskSourceNotice
		if errors.As(err, &notice) {
			fmt.Fprintln(out, notice.Guidance())
			return nil
		}
		return err
	}
	switch {
	case genTask && *send:
		fmt.Fprintf(out, "confirmed escalation #%d — added the suggested task(s) to the agent's task list and sent the first%s\n", id, where)
	case genTask:
		fmt.Fprintf(out, "confirmed escalation #%d — added the suggested task(s) to the agent's task list (not sent)%s\n", id, where)
	default:
		fmt.Fprintf(out, "confirmed escalation #%d (recorded as a learning event)%s\n", id, where)
	}
	PrintNextSteps(out, confirmNextSteps)
	return nil
}

func resolve(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	idArg, rest := splitLeadingID(args)
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	action := fs.String("action", "", "the response the agent should have received (@noop = no reply was needed; nothing is ever sent)")
	send := fs.Bool("send", false, "also deliver the action to the agent pane")
	fs.SetOutput(out)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if idArg == "" && fs.NArg() > 0 {
		idArg = fs.Arg(0)
	}
	if idArg == "" || *action == "" {
		return fmt.Errorf("usage: resolve <audit-id> --action TEXT [--send] (see: hap escalations)")
	}
	id, err := strconv.ParseInt(idArg, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid audit id %q", idArg)
	}
	where := ""
	if audit, gerr := app.Store.GetAudit(ctx, id); gerr == nil && audit != nil {
		where = remoteNodeSuffix(ctx, app, audit)
	}
	if err := app.Resolve(ctx, id, *action, *send); err != nil {
		return err
	}
	fmt.Fprintf(out, "recorded correction for audit #%d: %q%s\n", id, *action, where)
	return nil
}

// remoteNodeSuffix names the machine whose daemon acts on an escalation that
// belongs to another node, so an operator answering from here reads where the
// answer went. "" for this node's own rows (and rows predating node ids).
func remoteNodeSuffix(ctx context.Context, app *frontend.App, audit *domain.AuditRecord) string {
	if audit == nil || audit.NodeID == "" || audit.NodeID == app.Store.NodeID() {
		return ""
	}
	return " — on node " + app.NodeLabelFor(ctx, audit.NodeID)
}

// splitLeadingID lets verbs accept `<id>` before flags (Go's flag package
// stops parsing at the first positional argument).
func splitLeadingID(args []string) (id string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func killHistory(ctx context.Context, app *frontend.App, out io.Writer) error {
	events, err := app.KillHistory(ctx, 100)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		fmt.Fprintln(out, "no pause/kill events recorded")
		return nil
	}
	// Fleet-wide history: the node is appended so a pause landed on another
	// machine (`hap pause --node`) reads as that machine's.
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		return err
	}
	for _, e := range events {
		fmt.Fprintf(out, "#%d\t%s\t%s\tby %s\t%s\tnode=%s\n",
			e.ID, e.CreatedAt.Format(time.RFC3339), e.State, e.Author, e.Scope, st.NodeLabel(e.NodeID))
	}
	return nil
}

func configCmd(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) == 0 || args[0] == "show" {
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		printConfig(out, cfg)
		PrintNextSteps(out, configHints())
		return nil
	}
	switch args[0] {
	case "path":
		// Bare on purpose: `$(hap config path)` must be the path alone.
		fmt.Fprintln(out, app.ConfigPath)
		return nil
	case "env":
		return configEnv(ctx, app, out, args[1:])
	case "fields":
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		for _, key := range frontend.ConfigFieldKeys {
			fmt.Fprintf(out, "%-40s %s\n", key, frontend.FieldValue(cfg, key))
		}
		PrintNextSteps(out, []Hint{
			{Cmd: "hap config set <field> <value>", Why: "change one of the fields above (the daemon reloads)"},
			{Cmd: "hap config set-threshold approval 0.80", Why: "shorthand for the confidence_thresholds fields"},
		})
		return nil
	case "set":
		if len(args) < 3 {
			return fmt.Errorf("usage: config set <field> <value>, config set <command field> --preset <%s|%s>, or config set llm --preset <%s|%s> (see: config fields)",
				strings.Join(frontend.LLMPresetNames, "|"), frontend.LLMPresetAuto,
				frontend.LLMPresetAuto, strings.Join(frontend.LLMSetupPresetNames, "|"))
		}
		// --preset is intercepted BEFORE the join below, which would otherwise
		// flatten it into the value and store the literal string "--preset
		// claude" as a one-word argv template. It bootstraps one of the three
		// [llm] command fields that ship disabled with the built-in recipe for
		// a supported CLI, because the alternative — retyping a ~1 KB prompt
		// onto this line — is not a real one. Only an UNSET field takes one;
		// changing a configured command stays a config.toml job.
		//
		// The FIELD gates the dispatch, not the word alone. `config set`
		// stores whatever follows the key, so for every other scalar key
		// "--preset" is an ordinary value — `config set
		// llm.rewrite_action_fallback_template --preset noop` has always
		// stored the literal string "--preset noop", and a word-only check
		// would turn that into an error. A key WITH presets gives the word its
		// flag meaning and loses nothing: an argv template whose first word is
		// "--preset" is not a command anyone can run.
		if args[2] == "--preset" && frontend.HasLLMPresets(args[1]) {
			return configSetPreset(ctx, app, out, args[1], args[3:])
		}
		// `config set llm --preset …` is first-run setup: every unset [llm]
		// command at once. "llm" is a section, never a settable field, so
		// the word cannot shadow a stored value.
		if args[1] == "llm" && args[2] == "--preset" {
			return configSetLLMPreset(ctx, app, out, args[3:])
		}
		value := strings.Join(args[2:], " ")
		// A moved key still resolves; say so once, on STDERR, for the same
		// reason a moved VERB does — `config set` output is parsed and a note
		// on stdout would corrupt it. Printed before the write so the note
		// still appears when the write is refused (the enable gate).
		key, moved := frontend.CanonicalConfigKey(args[1])
		if moved {
			fmt.Fprintf(deprecationOut, "note: config key `%s` is now `%s` — the old spelling still works\n",
				args[1], key)
		}
		reloaded, err := app.SetField(ctx, args[1], value)
		if err != nil {
			return err
		}
		shown := value
		if key == "database.turso_auth_token" || key == "database.libsql_auth_token" || key == "chat.turn_password" {
			// A secret, and this line is what lands in a terminal scrollback.
			shown = "(set)"
		}
		fmt.Fprintf(out, "%s set to %s%s\n", key, shown, reloadNote(reloaded))
		// sync_paused is the one key in the section the running daemon
		// re-reads (the sync loop asks the live snapshot before every
		// operation), so telling the operator to restart for it would be
		// false — and a restart is exactly what a pause exists to avoid.
		if strings.HasPrefix(key, "database.") && key != "database.sync_paused" {
			// The store is opened once per process, so a reload cannot apply
			// this; said on stderr like the other notes, since stdout is parsed.
			// --ensure is the WRONG verb here and was, until --restart existed,
			// the only one on offer: the running daemon is already this binary
			// at this path, so EnsureFresh returns early and the operator is
			// left with a daemon serving the old store while `hap status` looks
			// entirely healthy.
			fmt.Fprintln(deprecationOut, "note: [database] is read when a process opens its store — "+
				"run `hap daemon --restart` and reopen the TUI for it to take effect")
		}
		if key == "chat.enabled" {
			if cfg, err := app.Config(); err == nil && cfg.Chat.Enabled {
				if err := config.ChatRemoteError(cfg); err != nil {
					fmt.Fprintf(deprecationOut, "note: agents on this machine can chat now. To include other machines: %v\n", err)
				}
			}
		}
		if key == "chat.enabled" || strings.HasPrefix(key, "database.") && key != "database.sync_paused" {
			if cfg, err := app.Config(); err == nil {
				if notice := config.ChatEgressNotice(cfg); notice != "" {
					fmt.Fprintf(deprecationOut, "note: %s\n", notice)
				}
			}
		}
		PrintNextSteps(out, configHints())
		return nil
	case "set-threshold":
		if len(args) != 3 {
			return fmt.Errorf("usage: config set-threshold <minimum|idle|approval|choice|error> <value> (see: hap help config)")
		}
		v, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return fmt.Errorf("invalid threshold %q", args[2])
		}
		reloaded, terr := app.SetThreshold(ctx, args[1], v)
		if terr != nil {
			return terr
		}
		fmt.Fprintf(out, "threshold %s set to %.2f%s\n", args[1], v, reloadNote(reloaded))
		PrintNextSteps(out, configHints())
		return nil
	}
	// The topics are named here too: reaching this line means `hap config <x>`
	// resolved to no two-word command, and "rule" for "rules" is the likeliest
	// way to get here.
	return fmt.Errorf("usage: config [show|fields|path|set <field> <value>|set-threshold <situation> <value>|env …]\n" +
		"  topics: config rules | config task-source | config classifier | config capture-delay\n" +
		"  (see: hap help config)")
}

// configHints are the follow-ups printed after a config read or edit; `config
// path` deliberately gets none (a script captures it with $(...)).
func configHints() []Hint {
	return []Hint{
		{Cmd: "hap config fields", Why: "every settable field, with its current value"},
		{Cmd: "hap config set <field> <value>", Why: "change one (the daemon reloads, no restart)"},
		{Cmd: "hap status", Why: "confirm the daemon picked the change up"},
	}
}

// paths prints the resolved config and state paths, labeled, for human use.
// The discrete `state-dir` and `config path` verbs stay bare for scripting.
func paths(out io.Writer, app *frontend.App) error {
	fmt.Fprintf(out, "config:    %s\n", app.ConfigPath)
	fmt.Fprintf(out, "state:     %s\n", app.StateDir)
	return nil
}

func printConfig(out io.Writer, cfg config.Config) {
	fmt.Fprintf(out, "confidence thresholds: minimum=%.2f idle=%.2f approval=%.2f choice=%.2f error=%.2f\n",
		cfg.ConfidenceThresholds.Minimum, cfg.ConfidenceThresholds.Idle, cfg.ConfidenceThresholds.Approval,
		cfg.ConfidenceThresholds.Choice, cfg.ConfidenceThresholds.Error)
	fmt.Fprintf(out, "learning:   graduation_n=%d confirmation_weight=%g\n", cfg.Learning.GraduationN, cfg.Learning.ConfirmationWeight)
	// The EFFECTIVE aging policy, defaults applied, in days — the three keys
	// are optional and an operator reading this wants what is in force.
	grace, span, removal := cfg.Learning.ConfidenceDecay()
	const day = 24 * time.Hour
	fmt.Fprintf(out, "            confidence_decay_grace_days=%d confidence_decay_days=%d stale_rule_removal_days=%d\n",
		int(grace/day), int(span/day), int(removal/day))
	limitsNote := ""
	if cfg.FullSelfPrompting.Enabled && !cfg.FullSelfPrompting.HonourLimits {
		// Printing three ceilings that nothing enforces reads as a broken
		// plugin. But this function sees only CONFIG, and inertness needs the
		// mode to be ACTIVE (daemon.limitsInert): a mode enabled without an
		// llm.command or stood down by the ceiling latch has reverted to the ordinary flow, which still enforces
		// every one of these. So the note is phrased CONDITIONALLY — a flat
		// "not enforced" would tell an operator a live safety control is off.
		// `hap status` is what reports whether the mode is actually active.
		limitsNote = " (not enforced while full self-prompting is active: honour_limits = false)"
	}
	fmt.Fprintf(out, "limits:     consecutive=%d per_minute=%d error_retries=%d%s\n",
		cfg.Limits.MaxConsecutiveAutoPrompts, cfg.Limits.MaxAutoPromptsPerMinute,
		cfg.Limits.MaxErrorRetries, limitsNote)
	fmt.Fprintf(out, "llm:        configured=%v timeout=%ds auto_act_confidence_threshold=%d\n",
		len(cfg.LLM.Command) > 0, cfg.LLM.TimeoutSeconds, cfg.LLM.AutoActConfidenceThreshold)
	for _, env := range cfg.LLM.EnvSummaries() {
		// Names and the file path only — these variables carry API keys, so
		// no value ever reaches an operator-facing surface.
		fmt.Fprintf(out, "llm env:    %s: %s\n", env.Scope, describeEnvSummary(env))
	}
	seedCount := domain.SeedNeverAutoRuleCount()
	if cfg.Safety.DisableNeverAutoSeedPatterns {
		seedCount = 0
	}
	fmt.Fprintf(out, "task sources: %d, operator never-auto rules: %d (+%d seed)\n",
		len(cfg.TaskSources), len(cfg.Safety.NeverAutoPatterns)+len(cfg.Safety.NeverAutoRules), seedCount)
	printTaskStoreLine(out, cfg)
	printDatabaseLine(out, cfg)
}

// printDatabaseLine reports the store engine, only when it is not the default
// local file — the same rule as printTaskStoreLine, for the same reason. The
// token is never printed; whether one is set is.
func printDatabaseLine(out io.Writer, cfg config.Config) {
	d := cfg.Database
	if d.EngineOrDefault() == config.EngineSQLite {
		return
	}
	token, urlKey, interval := "none", "database.turso_database_url", "sync"
	hasToken := d.AuthToken() != ""
	if d.IsLibSQL() {
		urlKey, interval, hasToken = "database.libsql_url", "poll", d.LibSQLToken() != ""
	}
	if hasToken {
		token = "set"
	}
	label := d.NodeLabel
	if label == "" {
		label = "(hostname)"
	}
	fmt.Fprintf(out, "database:   engine=%s url=%s token=%s %s=%s node_label=%s\n",
		d.EngineOrDefault(), frontend.FieldValue(cfg, urlKey), token, interval,
		d.SyncInterval(), label)
	if err := config.ValidateDatabase(cfg); err != nil {
		fmt.Fprintf(out, "database:   MISCONFIGURED — %v\n", err)
	}
}

// printTaskStoreLine reports where task lists live, and why they cannot be
// reached when they cannot.
//
// Printed only when something selects a non-default backend: `hap status` is
// the surface an operator runs first, so a line saying "local, as always" would
// be noise on every install that never touched the setting. When a remote
// backend IS configured, this is where a broken one becomes visible without
// having to think to run `hap config task-source provider`.
func printTaskStoreLine(out io.Writer, cfg config.Config) {
	if !cfg.AnyNonDefaultProvider() {
		return
	}
	def := cfg.ResolveProvider(config.TaskSource{})
	fmt.Fprintf(out, "task store: default %s", def.Name)
	if def.Egress() {
		fmt.Fprintf(out, " gist=%s env_file=%s", shortGistID(def.GistID), describeEnvFile(def.EnvFile))
	}
	overrides := 0
	for _, src := range cfg.TaskSources {
		if src.Provider != "" || src.GistID != "" {
			overrides++
		}
	}
	if overrides > 0 {
		fmt.Fprintf(out, "; %d source(s) override it", overrides)
	}
	fmt.Fprintln(out)
	// The same message every other surface reports, so an operator does not
	// have to reconcile two wordings for one problem.
	if err := config.ValidateResolvedProvider(cfg, -1, config.TaskSource{}); err != nil {
		fmt.Fprintf(out, "task store: MISCONFIGURED — %v\n", err)
	}
}

// taskSourceLocation renders where one source's list lives, as a labelled token
// for `task-source list`. Under a remote provider the label changes from path=
// to gist_file=, because a value that is neither a path nor even a fixed string
// must not be presented as one.
func taskSourceLocation(p config.ResolvedProvider, path string) string {
	if !p.Remote() {
		return "path=" + path
	}
	// A list inside a store: a gist file, or a row in the hap database.
	key := "gist_file"
	if p.Name == config.ProviderDatabase {
		key = "db_list"
	}
	if path == "" {
		// The literal angle brackets are the point: this row has no single
		// file, it has one per matched agent.
		return key + "=<agent-name>.md (per matched agent)"
	}
	return fmt.Sprintf("%s=%q", key, path)
}

// printDiskLine reports what hap is using disk for, and under what retention.
// It rides on `hap status` rather than `hap config`: an operator who has just
// noticed the state directory is large is looking at the state of things, not
// at settings, and `hap gc` points here.
func printDiskLine(out io.Writer, stateDir string, cfg config.Config) {
	fp := measureStateDir(stateDir)
	if len(fp) == 0 {
		return
	}
	retention := "off"
	if window, ok := cfg.Logging.AuditExcerptRetention(); ok {
		retention = humanDays(window)
	}
	fmt.Fprintf(out, "disk:       %s in %s (largest: %s %s); excerpt retention: %s\n",
		humanBytes(totalBytes(fp)), stateDir, fp[0].name, humanBytes(fp[0].bytes), retention)
}

// describeEnvSummary renders one command's environment for display. It prints
// variable NAMES and the `.env` path only: the values are credentials, so they
// must never reach the terminal (nor a log, nor the audit trail). The file's
// contents are deliberately not read here — the count of variables it defines
// is not worth opening a secrets file to display.
func describeEnvSummary(env config.LLMEnvSummary) string {
	var parts []string
	if len(env.Keys) > 0 {
		parts = append(parts, fmt.Sprintf("%d var(s) [%s]", len(env.Keys), strings.Join(env.Keys, ", ")))
	}
	if env.File != "" {
		parts = append(parts, "file "+env.File)
	}
	return strings.Join(parts, ", ")
}

func rules(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) == 0 || args[0] == "list" {
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		if cfg.Safety.DisableNeverAutoSeedPatterns {
			fmt.Fprintln(out, "# shipped never-auto rules disabled by safety.disable_never_auto_seed_patterns=true")
		} else {
			fmt.Fprintln(out, "# shipped never-auto rules (silence one: hap config rules disable-seed <id>)")
			disabled := make(map[string]bool, len(cfg.Safety.DisabledSeedPatterns))
			for _, p := range cfg.Safety.DisabledSeedPatterns {
				disabled[p] = true
			}
			for _, r := range domain.SeedNeverAutoRules() {
				state := ""
				if disabled[r.Pattern] {
					state = " [disabled]"
				}
				fmt.Fprintf(out, "seed %s\t%s%s\t%s\n", domain.SeedRuleID(r.Pattern), r.Kind, state, r.Pattern)
			}
		}
		for i, p := range cfg.Safety.NeverAutoPatterns {
			fmt.Fprintf(out, "operator #%d\t%s\n", i, p)
		}
		for i, r := range cfg.Safety.NeverAutoRules {
			scope := "*"
			if len(r.AgentTypes) > 0 {
				scope = strings.Join(r.AgentTypes, ",")
			}
			fmt.Fprintf(out, "operator scoped #%d\tagent_types=%s\t%s\n", i, scope, r.Pattern)
		}
		// The ACTION rules are listed under their own heading and their own
		// index space: they answer a different question from everything above
		// (what hap may SEND, not what it may act on), and `remove-action`
		// addresses them.
		if cfg.Safety.EnableNeverAutoActionSeeds {
			fmt.Fprintln(out, "# shipped never-auto ACTION rules (refuse a scope-widening menu option)")
			disabled := make(map[string]bool, len(cfg.Safety.DisabledSeedPatterns))
			for _, p := range cfg.Safety.DisabledSeedPatterns {
				disabled[p] = true
			}
			for _, r := range domain.SeedNeverAutoActionRules {
				state := ""
				if disabled[r.Pattern] {
					state = " [disabled]"
				}
				fmt.Fprintf(out, "seed action %s\t%s%s\t%s\n", domain.SeedRuleID(r.Pattern), r.Kind, state, r.Pattern)
			}
		} else {
			fmt.Fprintln(out, "# shipped never-auto ACTION rules are OFF (enable: hap config set safety.enable_never_auto_action_seeds true)")
		}
		for i, r := range cfg.Safety.NeverAutoActionRules {
			scope := "*"
			if len(r.AgentTypes) > 0 {
				scope = strings.Join(r.AgentTypes, ",")
			}
			fmt.Fprintf(out, "operator action #%d\tagent_types=%s\t%s\n", i, scope, r.Pattern)
		}
		PrintNextSteps(out, []Hint{
			{Cmd: "hap config rules add --action <regex>", Why: "refuse an ANSWER hap might send (e.g. an \"always allow\" menu option)"},
			{Cmd: "hap config rules remove-action <index>", Why: "drop one of the action rules listed above"},
			{Cmd: "hap config rules add <regex>", Why: "force a matching situation to always ask a human"},
			{Cmd: "hap config rules remove <index>", Why: "drop one of the operator patterns listed above"},
			{Cmd: "hap config rules remove-scoped <index>", Why: "drop one of the agent-scoped rules listed above"},
			{Cmd: "hap config rules disable-seed <id>", Why: "silence one builtin (seed <id>) rule that is too aggressive here"},
		})
		return nil
	}
	switch {
	case args[0] == "add":
		return rulesAdd(ctx, app, out, args[1:])
	case args[0] == "remove-scoped" && len(args) == 2:
		return rulesRemoveScoped(ctx, app, out, args[1])
	case args[0] == "remove-action" && len(args) == 2:
		return rulesRemoveAction(ctx, app, out, args[1])
	case args[0] == "disable-seed" && len(args) == 2:
		return rulesSeedToggle(ctx, app, out, args[1], true)
	case args[0] == "enable-seed" && len(args) == 2:
		return rulesSeedToggle(ctx, app, out, args[1], false)
	case args[0] == "remove" && len(args) == 2:
		idx, err := strconv.Atoi(args[1])
		if err != nil {
			return fmt.Errorf("invalid pattern index %q (see: hap config rules list)", args[1])
		}
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		if idx < 0 || idx >= len(cfg.Safety.NeverAutoPatterns) {
			return fmt.Errorf("no operator never-auto pattern #%d (see: hap config rules list)", idx)
		}
		expected := cfg.Safety.NeverAutoPatterns[idx]
		if err := app.RemoveNeverAutoPattern(ctx, idx, expected); err != nil {
			return err
		}
		fmt.Fprintf(out, "operator never-auto pattern #%d removed: %s\n", idx, expected)
		PrintNextSteps(out, rulesEditedHints())
		return nil
	}
	return fmt.Errorf("usage: hap config rules [list|add [--action] [--agent-type T] <regex>|remove <index>|remove-scoped <index>|remove-action <index>|disable-seed <id>|enable-seed <id>] (see: hap help config rules)")
}

// rulesAdd appends an operator never-auto pattern. With --agent-type it lands
// in the SCOPED list ([[safety.never_auto_rules]]) instead of the flat one:
// same safety meaning, but limited to the named agent types, so a phrase that
// is only dangerous in one agent's TUI does not make every other agent ask.
// The two lists are listed and removed separately (`remove` vs
// `remove-scoped`) because each has its own index space.
func rulesAdd(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	action, args := splitActionFlag(args)
	agentTypes, rest, err := splitAgentTypeFlag(args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return fmt.Errorf("usage: hap config rules add [--action] [--agent-type T[,T]] <regex> (see: hap help config rules)")
	}
	pattern := rest[0]
	// An ACTION rule matches what hap is about to SEND, not the screen it is
	// answering, so it has one list and one index space whether or not it is
	// scoped — unlike the situation rules above, whose flat/scoped split is a
	// backward-compatibility artefact.
	if action {
		var types []string
		if strings.TrimSpace(agentTypes) != "" {
			types = strings.Split(agentTypes, ",")
		}
		if err := app.AddNeverAutoActionRule(ctx, pattern, types); err != nil {
			return err
		}
		scope := "*"
		if len(types) > 0 {
			scope = strings.Join(types, ",")
			warnUnseenAgentTypes(ctx, app, out, types)
		}
		fmt.Fprintf(out, "never-auto action rule added: agent_types=%s\t%s\n", scope, pattern)
		PrintNextSteps(out, rulesEditedHints())
		return nil
	}
	if strings.TrimSpace(agentTypes) == "" {
		if err := app.AddNeverAutoPattern(ctx, pattern); err != nil {
			return err
		}
		fmt.Fprintf(out, "never-auto pattern added: %s\n", pattern)
		PrintNextSteps(out, rulesEditedHints())
		return nil
	}
	types := strings.Split(agentTypes, ",")
	if err := app.AddNeverAutoRule(ctx, pattern, types); err != nil {
		return err
	}
	fmt.Fprintf(out, "scoped never-auto rule added: agent_types=%s\t%s\n",
		strings.Join(types, ","), pattern)
	warnUnseenAgentTypes(ctx, app, out, types)
	PrintNextSteps(out, rulesEditedHints())
	return nil
}

// splitAgentTypeFlag pulls --agent-type out of `rules add`'s arguments by hand
// and returns everything else as positional.
//
// flag.Parse cannot be used here: a never-auto pattern is a REGEX and may
// legitimately begin with a dash (`--force`, `--no-verify`, `-rf /`), which the
// parser would reject as an unknown flag. Before --agent-type existed the
// pattern was read positionally and those patterns worked; a safety rule that
// can no longer be ADDED is protection silently absent, so the flag is carved
// out instead of the pattern being handed to a parser. A literal `--`
// terminator still works for the pathological pattern that IS "--agent-type".
func splitAgentTypeFlag(args []string) (agentTypes string, rest []string, err error) {
	const flagName = "agent-type"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			return agentTypes, rest, nil
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if strings.HasPrefix(a, "-") && name == flagName {
			if hasValue {
				agentTypes = value
				continue
			}
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("--%s needs a value (comma-separated agent types)", flagName)
			}
			i++
			agentTypes = args[i]
			continue
		}
		rest = append(rest, a)
	}
	return agentTypes, rest, nil
}

// warnUnseenAgentTypes prints a non-blocking notice when a scoped rule names an
// agent type no watched agent reports.
//
// A typo here fails OPEN, unlike everywhere else in the safety configuration: a
// scoped rule NARROWS a never-auto control, so `--agent-type claude-code` is
// accepted, listed, and never applies — the failure direction is hap answering
// something it should have escalated. There is no canonical agent-type list to
// validate against (herdr can report any type), so this observes rather than
// refuses, and stays silent whenever the agent list could not be read — an
// absent herdr must never read as "that type does not exist".
func warnUnseenAgentTypes(ctx context.Context, app *frontend.App, out io.Writer, types []string) {
	st, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil || !st.AgentsKnown {
		return
	}
	seen := make(map[string]bool, len(st.MonitoredAgents))
	for _, a := range st.MonitoredAgents {
		seen[strings.ToLower(strings.TrimSpace(a.AgentType))] = true
	}
	for _, t := range types {
		if !seen[strings.ToLower(strings.TrimSpace(t))] {
			fmt.Fprintf(out, "note: no watched agent reports type %q — this rule does not apply to anything yet\n", t)
		}
	}
}

// rulesRemoveScoped deletes one agent-scoped never-auto rule by the index
// `rules list` printed for it ("operator scoped #N"). It is a separate verb
// from `remove` because the scoped rules have their own index space — sharing
// one verb would make `rules remove 0` ambiguous between two different safety
// rules.
func rulesRemoveScoped(ctx context.Context, app *frontend.App, out io.Writer, arg string) error {
	idx, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
	if err != nil {
		return fmt.Errorf("invalid scoped rule index %q (see: hap config rules list)", arg)
	}
	cfg, err := app.Config()
	if err != nil {
		return err
	}
	if idx < 0 || idx >= len(cfg.Safety.NeverAutoRules) {
		return fmt.Errorf("no scoped never-auto rule #%d (see: hap config rules list)", idx)
	}
	expected := cfg.Safety.NeverAutoRules[idx]
	if err := app.RemoveNeverAutoRule(ctx, idx, expected); err != nil {
		return err
	}
	fmt.Fprintf(out, "scoped never-auto rule #%d removed: agent_types=%s\t%s\n",
		idx, strings.Join(expected.AgentTypes, ","), expected.Pattern)
	PrintNextSteps(out, rulesEditedHints())
	return nil
}

// splitActionFlag pulls a bare --action out of `rules add`'s arguments.
//
// Parsed by hand for the same reason splitAgentTypeFlag is: a never-auto
// pattern is a REGEX and may legitimately begin with a dash, so the arguments
// can never be handed to flag.Parse. The `--` terminator is preserved for
// splitAgentTypeFlag, which runs next, so the pathological pattern that IS
// "--action" is still addable as `rules add --action -- --action`.
func splitActionFlag(args []string) (action bool, rest []string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return action, append(rest, args[i:]...)
		}
		if args[i] == "--action" || args[i] == "-action" {
			action = true
			continue
		}
		rest = append(rest, args[i])
	}
	return action, rest
}

// rulesRemoveAction deletes one never-auto ACTION rule by the index
// `rules list` printed for it ("operator action #N"). Its own verb because the
// action rules have their own index space — sharing `remove` would make
// `rules remove 0` ambiguous between two different safety rules.
func rulesRemoveAction(ctx context.Context, app *frontend.App, out io.Writer, arg string) error {
	idx, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
	if err != nil {
		return fmt.Errorf("invalid action rule index %q (see: hap config rules list)", arg)
	}
	cfg, err := app.Config()
	if err != nil {
		return err
	}
	if idx < 0 || idx >= len(cfg.Safety.NeverAutoActionRules) {
		return fmt.Errorf("no never-auto action rule #%d (see: hap config rules list)", idx)
	}
	expected := cfg.Safety.NeverAutoActionRules[idx]
	if err := app.RemoveNeverAutoActionRule(ctx, idx, expected); err != nil {
		return err
	}
	fmt.Fprintf(out, "never-auto action rule #%d removed: agent_types=%s\t%s\n",
		idx, strings.Join(expected.AgentTypes, ","), expected.Pattern)
	PrintNextSteps(out, rulesEditedHints())
	return nil
}

// rulesSeedToggle disables (or re-enables) one shipped seed never-auto rule by
// its durable domain.SeedRuleID (as listed by `rules list`). Resolving the id
// to its pattern rejects an unknown or stale id — one whose pattern no longer
// ships — instead of acting on whatever rule happens to sit at a position, and
// the rule is stored by pattern so the setting is stable across a reorder.
func rulesSeedToggle(ctx context.Context, app *frontend.App, out io.Writer, id string, disable bool) error {
	rule, ok := domain.SeedRuleByID(id)
	if !ok {
		return fmt.Errorf("no seed rule %q (see: hap config rules list)", id)
	}
	if disable {
		if err := app.DisableSeedRule(ctx, rule.Pattern); err != nil {
			return err
		}
		fmt.Fprintf(out, "seed rule %s disabled: %s\n", id, rule.Pattern)
	} else {
		if err := app.EnableSeedRule(ctx, rule.Pattern); err != nil {
			return err
		}
		fmt.Fprintf(out, "seed rule %s re-enabled: %s\n", id, rule.Pattern)
	}
	PrintNextSteps(out, rulesEditedHints())
	return nil
}

// rulesEditedHints are the follow-ups after a never-auto pattern changed: the
// list is what renumbers, and the daemon applies it on its next reload.
func rulesEditedHints() []Hint {
	return []Hint{
		{Cmd: "hap config rules list", Why: "the full set, with the indexes `remove` takes"},
		{Cmd: "hap escalations", Why: "matching situations now always land here"},
	}
}

func taskSource(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) > 0 && args[0] == "list" {
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		if len(cfg.TaskSources) == 0 {
			fmt.Fprintln(out, "no task sources configured")
			// The empty state is where an operator is most stuck, so it points
			// at the command that ends it rather than at the listing they just
			// ran and found empty.
			PrintNextSteps(out, []Hint{
				{Cmd: "hap agents", Why: "the agent names `--agent` takes"},
				{Cmd: "hap config task-source add --agent <name>", Why: "give an agent its own checklist (add `--provider local_fs ./docs/tasks.md` for a file on disk)"},
			})
			return nil
		}
		// The header and the provider token appear ONLY when something selects
		// a non-default backend. An install that has never touched the setting
		// keeps byte-identical output, which is what every existing script and
		// the copy-pasteable "#0" convention depend on.
		showProvider := cfg.AnyNonDefaultProvider()
		if showProvider {
			def := cfg.ResolveProvider(config.TaskSource{})
			fmt.Fprintf(out, "provider default: %s", def.Name)
			if def.Egress() {
				fmt.Fprintf(out, " gist_id=%s env_file=%s", shortGistID(def.GistID), describeEnvFile(def.EnvFile))
			}
			fmt.Fprintln(out)
		}
		for i, src := range cfg.TaskSources {
			fmt.Fprintf(out, "#%d\tagent=%q workspace=%q", i, src.Agent, src.Workspace)
			p := cfg.ResolveProvider(src)
			if showProvider {
				// Inherited and overridden are always distinguished, even when
				// the value is identical: otherwise an operator cannot predict
				// what changing the default will do to this row.
				origin := "override"
				if p.NameInherited {
					origin = "inherited"
				}
				fmt.Fprintf(out, " provider=%s(%s)", p.Name, origin)
				// The default's gist is already in the header; repeating it on
				// every row is noise, so only an override is shown.
				if p.Egress() && !p.GistIDInherited {
					fmt.Fprintf(out, " gist_id=%s(override)", shortGistID(p.GistID))
				}
			}
			fmt.Fprintf(out, " %s", taskSourceLocation(p, src.Path))
			if src.NextTaskTemplate != "" {
				fmt.Fprintf(out, " template=%q", src.NextTaskTemplate)
			}
			// Only shown when on: it is the one source setting that makes hap
			// hand out tasks unprompted, so it must be visible here. Set it
			// with `task-source add --auto-send-when-idle`, or on an existing
			// source with `task-source set <index> auto-send-when-idle <bool>`.
			if src.EnableAutoSendTaskWhenIdle {
				fmt.Fprint(out, " auto_send_when_idle=true")
			}
			// Always shown, unlike auto_send_when_idle above: the omitted state
			// there is the safe one, but here it is the permissive one (tasks
			// sent with no judgement step), so it must be readable on every
			// listing. Resolved through the accessor — the field is a *bool,
			// and %v on it would print a pointer address.
			fmt.Fprintf(out, " enable_llm_review_before_auto_send=%v", src.ReviewBeforeAutoSendEnabled())
			// The cap is always shown, resolved through MaxTasksLimit so the
			// number printed is the one the daemon enforces even for a config
			// written before the cap was filled in on save.
			fmt.Fprintf(out, " max_tasks=%d", src.MaxTasksLimit())
			fmt.Fprintln(out)
		}
		// The footer carries a REAL index — 0, which every listing has — and a
		// real agent name where there is one, so the follow-up can be copied
		// verbatim instead of translating a placeholder. This listing is the
		// ONLY place the index `set` and `remove` take is published, so telling
		// the operator to run `list` again (the previous static footer) left
		// them exactly where they started.
		// The follow-ups name a REAL source, addressed the way the operator
		// most likely wants to: by the agent it feeds, falling back to the
		// index for a source with no agent selector (workspace-scoped, or
		// "any agent"), which has no name to be addressed by.
		// The name is used only when it resolves UNIQUELY. Two sources feeding
		// one agent is legal, and a footer naming that agent would print a
		// command resolveTaskSourceRef refuses — failing on the very screen
		// meant to resolve the ambiguity.
		ref, agent := "0", cfg.TaskSources[0].Agent
		if _, err := resolveTaskSourceRef(cfg, agent); err == nil {
			ref = agent
		}
		if strings.TrimSpace(agent) == "" {
			agent = "<agent>"
		}
		PrintNextSteps(out, []Hint{
			{Cmd: "hap config task-source set " + ref + " <key> <value>", Why: "edit that source — `hap help config task-source` lists the keys"},
			{Cmd: "hap config task-source remove " + ref, Why: "drop it (the checklist file itself is kept)"},
			{Cmd: "hap task " + agent + " list", Why: "the items that source will hand out"},
		})
		return nil
	}
	if len(args) > 0 && args[0] == "set" {
		return taskSourceSet(ctx, app, out, args[1:])
	}
	if len(args) > 0 && args[0] == "provider" {
		if len(args) != 1 {
			return fmt.Errorf("usage: task-source provider (read-only; set with `hap config set task_source_provider.…`)")
		}
		return taskSourceProvider(app, out)
	}
	if len(args) > 0 && args[0] == "remove" {
		if len(args) != 2 {
			return fmt.Errorf("usage: hap config task-source remove <index|agent> (see: hap config task-source list)")
		}
		cfg, err := app.Config()
		if err != nil {
			return err
		}
		idx, err := resolveTaskSourceRef(cfg, args[1])
		if err != nil {
			return err
		}
		expected := cfg.TaskSources[idx]
		if err := app.RemoveTaskSource(ctx, idx, expected); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d removed: %s\n", idx, expected.Path)
		// Removing RENUMBERS every later source, so the listing is the only
		// safe next step before another index-keyed edit.
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	}
	if len(args) > 0 && args[0] == "add" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("task-source", flag.ContinueOnError)
	agent := fs.String("agent", "", "agent short name, id, or type this source applies to")
	workspace := fs.String("workspace", "", "workspace name this source applies to (\"*\" wildcards, e.g. \"codex-*\")")
	template := fs.String("template", "", "next-task prompt template ({next_task_content}, {task_list_path}, {task_list_path_quoted}, {task_source_index}, {agent_name}, {cwd} placeholders)")
	autoSend := fs.Bool("auto-send-when-idle", false, "also hand out tasks on the periodic idle poll, not only on a herdr attention event")
	llmReview := fs.Bool("enable-llm-review-before-auto-send", false, "let the configured [llm].command revise the task list and pick the task, immediately before the daemon auto-sends one (never applies to a manual `task send`)")
	maxTasks := fs.Int("max-tasks", config.DefaultMaxTasks, "cap on how many checklist items this source may hold before task generation stops refilling it")
	provider := fs.String("provider", "", "where THIS source's list is stored: "+strings.Join(config.ValidTaskSourceProviders, " | ")+"; omit to inherit the [task_source_provider] default and keep inheriting it")
	gistID := fs.String("gist-id", "", "store this source's list in a specific gist instead of the default one (github_gist only)")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		// Go's flag parsing stops at the first non-flag argument, so a flag
		// written AFTER the path is silently not applied — say so instead of
		// printing the generic usage line, which never mentions the ordering.
		for _, extra := range fs.Args()[1:] {
			if strings.HasPrefix(extra, "-") {
				return fmt.Errorf("flags must come before <checklist.md>: %s was read as an argument, not a flag", extra)
			}
		}
		return fmt.Errorf("usage: hap config task-source [add] [--agent A] [--workspace W] [--template T] [--provider P] [--gist-id ID] [--auto-send-when-idle] [--enable-llm-review-before-auto-send] [--max-tasks N] [<checklist.md>] | list | set <index|agent> <key> <value> | remove <index|agent> (see: hap help config task-source)")
	}
	*provider = config.CanonicalProvider(*provider)
	if *provider != "" && !slices.Contains(config.ValidTaskSourceProviders, *provider) {
		return fmt.Errorf("--provider must be one of %s, got %q",
			strings.Join(config.ValidTaskSourceProviders, ", "), *provider)
	}
	// Whether the positional is required depends on the provider this source
	// will actually run under, which may be inherited.
	cfg, err := app.Config()
	if err != nil {
		return err
	}
	effective := cfg.ResolveProvider(config.TaskSource{Provider: *provider, GistID: *gistID})
	if fs.NArg() == 0 && !effective.Remote() {
		return fmt.Errorf("a checklist path is required under provider=%s: "+
			"hap config task-source add [flags] <checklist.md>", effective.Name)
	}
	if *gistID != "" && effective.Name != config.ProviderGitHubGist {
		// Refused rather than ignored: a silently dropped flag would leave the
		// operator believing this source targets a gist it does not.
		return fmt.Errorf("--gist-id has no meaning under provider=%s", effective.Name)
	}
	var opts []frontend.TaskSourceOption
	if *provider != "" {
		opts = append(opts, frontend.Provider(*provider))
	}
	if *gistID != "" {
		opts = append(opts, frontend.GistID(*gistID))
	}
	if *autoSend {
		opts = append(opts, frontend.AutoSendWhenIdle())
	}
	// Passed unconditionally: guarding on "differs from the default" would
	// couple this to AddTaskSource's own default and silently drop an explicit
	// --max-tasks 20 the day either moves.
	opts = append(opts, frontend.MaxTasks(*maxTasks))
	// Unconditional for the same reason: a source records the review gate it
	// actually runs under rather than leaving the key absent on disk.
	opts = append(opts, frontend.ReviewBeforeAutoSend(*llmReview))
	if err := app.AddTaskSource(ctx, *agent, *workspace, fs.Arg(0), *template, opts...); err != nil {
		return err
	}
	fmt.Fprintf(out, "task source added: %s (max_tasks=%d)\n",
		describeAddedSource(effective, fs.Arg(0), *provider == ""), *maxTasks)
	// Unprompted hand-out is the one setting that makes hap act without a herdr
	// event, so say so plainly instead of leaving it to `task-source list`.
	if *autoSend {
		fmt.Fprintln(out, autoSendOnMessage)
	}
	if *llmReview {
		fmt.Fprintln(out, llmReviewOnMessage)
	}
	PrintNextSteps(out, taskSourceEditedHints())
	return nil
}

// resolveTaskSourceRef turns the token an operator typed into a task-source
// INDEX. It accepts the index itself ("0" or the copy-pasteable "#0") or an
// AGENT NAME, which is how an operator actually thinks about a source: "the
// task list for brave-otter", not "source #2".
//
// The index alone was a poor address. It is POSITIONAL, so removing a source
// renumbers every one after it and a remembered number silently means a
// different entry; and it says nothing about what it points at, so every edit
// began with a listing and a careful eye. Both remain true of the index — this
// gives the common case a name that does not move.
//
// The two forms cannot collide: a herdr agent name must start with a lowercase
// LETTER (`invalid_agent_name`), so a purely numeric token is never one. An
// agent must match exactly one source; zero or several is refused with the
// index form named, since that is what disambiguates two sources feeding one
// agent — and a workspace-scoped source has no agent to be addressed by at all.
func resolveTaskSourceRef(cfg config.Config, ref string) (int, error) {
	token := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "#"))
	if token == "" {
		return 0, fmt.Errorf("a task source index or agent name is required (see: hap config task-source list)")
	}
	if idx, err := strconv.Atoi(token); err == nil {
		if idx < 0 || idx >= len(cfg.TaskSources) {
			return 0, fmt.Errorf("no task source #%d (see: hap config task-source list)", idx)
		}
		return idx, nil
	}
	var matches []int
	for i, src := range cfg.TaskSources {
		if src.Agent != "" && src.Agent == token {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		// A source may be scoped by the agent's ID or TYPE rather than its short
		// name, in which case it exists but is not addressable this way — so
		// the listing leads, and "add one" comes second. Leading with `add`
		// steers toward creating a SECOND source for an agent that already has
		// one, which is the state this resolver then refuses to address.
		return 0, fmt.Errorf("no task source is scoped to agent %q — it may be scoped by the "+
			"agent's id or type instead, so check `hap config task-source list` and address it "+
			"by index; or add one: hap config task-source add --agent %s",
			token, token)
	default:
		idxs := make([]string, len(matches))
		for i, m := range matches {
			idxs[i] = fmt.Sprintf("#%d", m)
		}
		return 0, fmt.Errorf("agent %q matches %d task sources (%s) — address the one you mean by index",
			token, len(matches), strings.Join(idxs, ", "))
	}
}

// taskSourceEditedHints are the follow-ups after a source is added, edited or
// removed. The listing leads because it publishes the INDEX every other
// index-keyed command takes — and because a remove renumbers every source
// after it, so a remembered index is stale the moment one is dropped.
func taskSourceEditedHints() []Hint {
	return []Hint{
		{Cmd: "hap config task-source list", Why: "every source, with the index or agent name `set` and `remove` take"},
		{Cmd: "hap task <agent> list", Why: "the items that source will hand out"},
	}
}

// describeAddedSource renders where a newly added source's list will live, in
// terms an operator can check against their config.
func describeAddedSource(p config.ResolvedProvider, path string, inherited bool) string {
	var where string
	switch {
	case !p.Remote():
		where = path
	case p.Name == config.ProviderDatabase && path != "":
		where = fmt.Sprintf("%q in the hap database (shared by every agent this source matches)", path)
	case p.Name == config.ProviderDatabase:
		where = fmt.Sprintf("one list per matched agent (%q in the hap database, created on first hand-out)",
			"<agent-name>.md")
	case path != "":
		where = fmt.Sprintf("%q in gist %s (shared by every agent this source matches)",
			path, shortGistID(p.GistID))
	default:
		where = fmt.Sprintf("one list per matched agent (%q in gist %s, created on first hand-out)",
			"<agent-name>.md", shortGistID(p.GistID))
	}
	if inherited && p.Remote() {
		// Say what they got: they named no provider, so the default decided.
		where += fmt.Sprintf(" [provider inherited: %s]", p.Name)
	}
	return where
}

// shortGistID renders a gist id as a recognizable prefix. A secret gist's URL
// is effectively a capability, so hap does not echo one in full outside the
// config file the operator wrote it into.
func shortGistID(id string) string {
	const keep = 8
	if id == "" {
		return "(not set)"
	}
	if len(id) <= keep {
		return id
	}
	return id[:keep] + "…"
}

// autoSendOnMessage and llmReviewOnMessage explain a delivery-gate flag the
// moment it is switched on. `task-source add` and `task-source set` both print
// them, so they are shared rather than duplicated: the add path went on
// promising "a decline is escalated to you" for two releases after #255 made
// the review a pre-delivery filter that never escalates, purely because the two
// copies could drift.
const (
	autoSendOnMessage = "auto-send when idle is ON: matching idle agents are handed their next pending task without an attention event"

	// providerChangeMessage is printed whenever a source's storage moves. Kept
	// beside its two siblings so the three cannot drift apart.
	providerChangeMessage = "the existing list is NOT migrated: hap reads this source from the new " +
		"store from now on, and the old copy is left exactly where it is. Copy the items across " +
		"yourself before the next hand-out, or the agent will be handed whatever the new store " +
		"already holds — possibly nothing."

	// retargetMessage is printed when a source's path or one of its selectors
	// changes. Nothing moves and nothing is lost, but the NEXT hand-out comes
	// from somewhere else — or goes to somebody else — which is worth saying
	// out loud rather than leaving to a re-listing.
	retargetMessage = "this re-points the source: the next hand-out is read from the new list, " +
		"or given to whoever the new selector matches. Nothing is copied or removed — check " +
		"`hap config task-source list` and `hap task <agent> list`."

	llmReviewOnMessage = "LLM review before auto-send is ON: immediately before the daemon sends a task, " +
		"the configured [llm].command may revise the list and pick which task goes. A review that fails " +
		"or scores below auto_act_confidence_threshold sends the original task unchanged — it never " +
		"escalates. A task you send by hand is never reviewed."
)

// taskSourceProvider reports where task lists are stored. Read-only on purpose:
// the values are written through the config registry (`hap config set
// task_source_provider.…` and `hap config task-source set <i> provider …`), and a
// second write path would be a second validation to drift from.
//
// It exists because "is my token wired up?" has no other answer short of
// reading config.toml and stat-ing the file by hand. It never prints the token,
// and elides the gist id — a secret gist's URL is effectively a capability.
func taskSourceProvider(app *frontend.App, out io.Writer) error {
	cfg, err := app.Config()
	if err != nil {
		return err
	}
	def := cfg.ResolveProvider(config.TaskSource{})
	fmt.Fprintf(out, "default provider: %s\n", def.Name)
	if def.Egress() {
		fmt.Fprintf(out, "default gist_id:  %s\n", shortGistID(def.GistID))
		fmt.Fprintf(out, "env_file:         %s\n", describeEnvFile(def.EnvFile))
	}

	local, remote, overridden := 0, 0, 0
	for _, src := range cfg.TaskSources {
		if cfg.ResolveProvider(src).Remote() {
			remote++
		} else {
			local++
		}
		if src.Provider != "" || src.GistID != "" {
			overridden++
		}
	}
	fmt.Fprintf(out, "sources:          %d (%d local, %d remote; %d with their own override)\n",
		len(cfg.TaskSources), local, remote, overridden)

	// Surface the reason it will not work, in the same words the daemon and
	// every other surface use.
	if def.Remote() {
		if err := config.ValidateResolvedProvider(cfg, -1, config.TaskSource{}); err != nil {
			fmt.Fprintf(out, "MISCONFIGURED:    %v\n", err)
		}
	}
	fmt.Fprintf(out, "set default with: hap config set task_source_provider.provider <%s>\n",
		strings.Join(config.ValidTaskSourceProviders, "|"))
	fmt.Fprintln(out, "set per source:   hap config task-source set <index|agent> provider <name>")
	// The two "set …" lines above name an <index> this view never prints, so
	// the footer points at the listing that does.
	PrintNextSteps(out, taskSourceEditedHints())
	return nil
}

// describeEnvFile reports whether the credential file resolves, WITHOUT reading
// it: the path is not a secret, its contents are.
func describeEnvFile(path string) string {
	if strings.TrimSpace(path) == "" {
		return "(not set)"
	}
	expanded := config.ExpandPath(path)
	info, err := os.Stat(expanded)
	switch {
	case err != nil:
		return fmt.Sprintf("%s (UNREADABLE: %v)", path, err)
	case info.IsDir():
		return fmt.Sprintf("%s (UNREADABLE: is a directory)", path)
	default:
		return path + " (configured, readable)"
	}
}

// taskSourceSet edits one setting of an existing task source — the CLI twin of
// the TUI Config tab's enter on a task-source row.
//
// EVERY field is exposed, including the three that re-point the source. A field
// settable only at creation means remove-and-re-add: retyping the rest of the
// entry and renumbering every later source to change one. The TUI still offers
// the shorter list; this is the surface that has to be complete.
func taskSourceSet(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	const usage = "usage: hap config task-source set <index|agent> <path|agent|workspace|template|auto-send-when-idle|enable-llm-review-before-auto-send|max-tasks|provider|gist-id> <value> (see: hap config task-source list, hap help config task-source)"
	if len(args) != 3 {
		return fmt.Errorf("%s", usage)
	}
	// `task-source list` prints indexes as "#0", so the copied-and-pasted form
	// must work (the `hap task` refs accept it too).
	cfg, err := app.Config()
	if err != nil {
		return err
	}
	idx, err := resolveTaskSourceRef(cfg, args[0])
	if err != nil {
		return err
	}
	expected := cfg.TaskSources[idx]
	key, value := args[1], args[2]
	switch key {
	case "auto-send-when-idle", "enable_auto_send_task_when_idle":
		on, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid %s value %q (true|false)", key, value)
		}
		if err := app.SetTaskSourceAutoSend(ctx, idx, expected, on); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: auto_send_when_idle=%v\n", idx, on)
		if on {
			fmt.Fprintln(out, autoSendOnMessage)
		}
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "enable-llm-review-before-auto-send", "enable_llm_review_before_auto_send":
		on, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid %s value %q (true|false)", key, value)
		}
		if err := app.SetTaskSourceReviewBeforeAutoSend(ctx, idx, expected, on); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: enable_llm_review_before_auto_send=%v\n", idx, on)
		if on {
			fmt.Fprintln(out, llmReviewOnMessage)
		}
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "enable-llm-review", "enable_llm_review", "llm-review", "llm_review":
		// Both retired spellings, refused rather than aliased: config.Load
		// migrates `enable_llm_review` away and warns about it, so accepting it
		// here would teach a spelling hap is retiring.
		return fmt.Errorf("task-source key %q was renamed — use enable-llm-review-before-auto-send\n%s", key, usage)
	case "max-tasks", "max_tasks":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid %s value %q (a whole number of tasks)", key, value)
		}
		if err := app.SetTaskSourceMaxTasks(ctx, idx, expected, n); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: max_tasks=%d\n", idx, n)
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "provider":
		// "inherit"/"" clears the override. Without a clearing spelling an
		// override would be a one-way door: nothing else can put a source back
		// to following [task_source_provider].
		name := config.CanonicalProvider(strings.ToLower(strings.TrimSpace(value)))
		if name == "inherit" {
			name = ""
		}
		if name != "" && !slices.Contains(config.ValidTaskSourceProviders, name) {
			return fmt.Errorf("provider must be one of %s, or \"inherit\" to follow the default, got %q",
				strings.Join(config.ValidTaskSourceProviders, ", "), value)
		}
		converted, err := app.SetTaskSourceProvider(ctx, idx, expected, name)
		if err != nil {
			return err
		}
		if name == "" {
			eff := cfg.ResolveProvider(config.TaskSource{})
			fmt.Fprintf(out, "task source #%d: provider now inherits the default (%s)\n", idx, eff.Name)
		} else {
			fmt.Fprintf(out, "task source #%d: provider=%s\n", idx, name)
		}
		if converted != "" {
			fmt.Fprintf(out, "path converted to store file %q (was %s)\n", converted, expected.Path)
		}
		fmt.Fprintln(out, providerChangeMessage)
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "gist-id", "gist_id":
		id := strings.TrimSpace(value)
		if strings.EqualFold(id, "inherit") {
			id = ""
		}
		if err := app.SetTaskSourceGistID(ctx, idx, expected, id); err != nil {
			return err
		}
		if id == "" {
			fmt.Fprintf(out, "task source #%d: gist_id now inherits the default\n", idx)
		} else {
			fmt.Fprintf(out, "task source #%d: gist_id=%s\n", idx, shortGistID(id))
		}
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	// The path, the two selectors, and the template.
	//
	// The first three RE-POINT the source — which list is read, or which agent
	// is fed — so each echoes what it changed FROM and says what follows. They
	// are not withheld for it: `remove` is unguarded by design, so refusing the
	// smaller edit only forced the operator through remove-and-re-add, retyping
	// every other field and renumbering every later source to change one.
	// `template` changes the outbound prompt's FORMAT, not its target, so it
	// carries no such warning.
	case "path":
		// The STORED path is echoed, not the typed one: a local path is
		// absolutized on the way in, so printing the argument beside the
		// previous stored value would compare a relative path against an
		// absolute one and read like a downgrade.
		stored, err := app.SetTaskSourcePath(ctx, idx, expected, value)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: path=%s (was %s)\n", idx, orDash(stored), orDash(expected.Path))
		fmt.Fprintln(out, retargetMessage)
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "agent":
		// Trimmed to match what is stored, for the same reason.
		agent := strings.TrimSpace(value)
		if err := app.SetTaskSourceAgent(ctx, idx, expected, agent); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: agent=%q (was %q)\n", idx, agent, expected.Agent)
		if agent == "" {
			fmt.Fprintln(out, "an empty agent matches ANY agent — this source now feeds all of them")
		}
		fmt.Fprintln(out, retargetMessage)
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "workspace":
		workspace := strings.TrimSpace(value)
		if err := app.SetTaskSourceWorkspace(ctx, idx, expected, workspace); err != nil {
			return err
		}
		fmt.Fprintf(out, "task source #%d: workspace=%q (was %q)\n", idx, workspace, expected.Workspace)
		if workspace == "" || workspace == "*" {
			fmt.Fprintln(out, "an empty (or \"*\") workspace matches ANY workspace")
		}
		fmt.Fprintln(out, retargetMessage)
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	case "template", "next-task-template", "next_task_template":
		if err := app.SetTaskSourceTemplate(ctx, idx, expected, value); err != nil {
			return err
		}
		if strings.TrimSpace(value) == "" {
			fmt.Fprintf(out, "task source #%d: template cleared — the built-in default applies\n", idx)
		} else {
			fmt.Fprintf(out, "task source #%d: template=%q\n", idx, value)
		}
		PrintNextSteps(out, taskSourceEditedHints())
		return nil
	}
	return fmt.Errorf("unknown task-source key %q\n%s", key, usage)
}

// task manages the checklist ITEMS inside a task source's file (as opposed to
// task-source, which manages the source config). The target is either a
// positional <agent> (resolved to its configured task source) or --path <file>
// to operate on any checklist directly. Tasks are addressed by the id the list
// gives them ("3.4"), or by their 1-based position among all items in the file
// ("#3", and a bare number in a list with no ids) — see domain.ResolveTaskRef.
// Every mutating op re-prints the renumbered list so the caller always sees
// fresh numbers.
func task(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	agent, path, node, rest, err := taskTarget(args)
	if err != nil {
		return err
	}
	if node != "" {
		// Another node's database-kept list: resolved to its locator, then
		// handled exactly like a --path target — the locator is the address
		// every op and every hint can re-run verbatim.
		locator, err := app.NodeTaskList(ctx, node, agent)
		if err != nil {
			return err
		}
		agent, path = "", locator
	}
	if err := taskOp(ctx, app, out, agent, path, rest); err != nil {
		return err
	}
	// One footer for every op, spelled with the target the caller used — the
	// op-specific output above already said what changed. `list` gets the
	// shorter set: it has just printed domain.TaskManagementHints, which
	// already covers start/done and how <n> is addressed.
	// `list` has just printed domain.TaskManagementHints, and `get`/`show` lead
	// with a single line a script may capture (its nested detail lines follow):
	// both get the short footer.
	listing := len(rest) > 0 && (rest[0] == "list" || rest[0] == "ls" ||
		rest[0] == "get" || rest[0] == "show")
	PrintNextSteps(out, taskHints(agent, path, listing))
	return nil
}

// taskHints are the follow-ups printed under any `hap task` op. They are built
// from the target the caller addressed the list by (agent name, source index,
// or --path FILE), so each line can be re-run verbatim — which is why an
// index-shaped target is normalized to its bare-digit spelling ('#0' pasted
// unquoted is a shell comment, and the whole command after it vanishes).
func taskHints(agent, path string, listing bool) []Hint {
	target := agent
	idx, isIndex := domain.ParseTaskSourceIndexRef(agent)
	if isIndex {
		target = strconv.Itoa(idx)
	}
	if target == "" {
		target = "--path " + domain.ShellQuote(path)
	}
	var hints []Hint
	if listing {
		hints = []Hint{
			{Cmd: fmt.Sprintf("hap task %s list --status pending", target), Why: "only what is left"},
			{Cmd: fmt.Sprintf("hap task %s add \"<text>\"", target), Why: "queue more work"},
		}
	} else {
		hints = []Hint{
			{Cmd: fmt.Sprintf("hap task %s list", target), Why: "the list with current numbers"},
			{Cmd: fmt.Sprintf("hap task %s start <n>", target), Why: "mark a task in progress when you begin it"},
			{Cmd: fmt.Sprintf("hap task %s done <n>", target), Why: "mark it complete"},
			{Cmd: fmt.Sprintf("hap task %s add \"<text>\"", target), Why: "queue more work"},
		}
	}
	// The send hint names an AGENT: send delivers to a live agent, which an
	// index cannot address (taskSend refuses it), so an index target gets the
	// placeholder form rather than a hint that is a guaranteed refusal.
	switch {
	case agent != "" && !isIndex:
		hints = append(hints, Hint{
			Cmd: fmt.Sprintf("hap task %s send <n> --yes", agent),
			Why: "hand a task to the live agent now (it must be idle)",
		})
	case isIndex:
		hints = append(hints, Hint{
			Cmd: "hap task <agent> send <n> --yes",
			Why: "hand a task to the live agent now (it must be idle)",
		})
	}
	return append(hints, Hint{Cmd: "hap help task", Why: "every op, and how <n> is addressed"})
}

// taskOp runs one checklist operation against an already-resolved target.
func taskOp(ctx context.Context, app *frontend.App, out io.Writer, agent, path string, args []string) error {
	usage := "usage: task [<agent> | <source-index> | --path <file> | --node <node> <agent>] list [--status all|pending|done] | get <n> | add <text> | start <n> | done <n> | undone <n> | update <n> <text> | remove <n> | move <n> <position|up|down> | send <n> [--yes] | drop-list [--yes]\n<n> is a task id from the list (e.g. 3.4), or #<position>; <source-index> is a position from `hap config task-source list` (e.g. 0)\nsee: hap help task"
	if agent == "" && path == "" {
		return fmt.Errorf("%s", usage)
	}
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	op, rest := args[0], args[1:]
	switch op {
	case "drop-list", "delete-list", "rm-list":
		return taskDropList(ctx, app, out, agent, path, rest)
	case "list", "ls":
		return taskList(app, out, agent, path, rest)
	case "get", "show":
		// Resolution already read the item — no second read (and no window
		// for the two to disagree) just to display it.
		it, err := taskItemArg(app, agent, path, rest)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, formatTask(it))
		// `get` is the detail view, so it prints the task WHOLE — the nested
		// sub-items (acceptance criteria, dependencies, notes) that ride along
		// to the agent in the delivered prompt. `list` only marks that they
		// exist; this is where you read them. Stored literal `\n` sequences
		// become real breaks, as the delivery path and the TUI overlay both
		// render them — otherwise the three would disagree about one task.
		for _, line := range it.Detail {
			fmt.Fprintln(out, domain.DecodeTaskNewlines(line))
		}
		return nil
	case "add", "create":
		text := strings.TrimSpace(strings.Join(rest, " "))
		if text == "" {
			return fmt.Errorf("usage: task %s add <text> (see: hap help task)", taskTargetLabel(agent, path))
		}
		items, idx, err := app.AddTask(agent, path, text)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "added task #%d\n", idx)
		printTaskList(out, items, "all")
		return nil
	case "start", "wip":
		return taskStart(app, out, agent, path, rest)
	case "done", "check":
		return taskToggle(app, out, agent, path, rest, true)
	case "undone", "uncheck", "reopen":
		return taskToggle(app, out, agent, path, rest, false)
	case "update", "edit":
		if len(rest) < 2 {
			return fmt.Errorf("usage: task %s update <n> <text> (see: hap help task)", taskTargetLabel(agent, path))
		}
		it, err := taskItemArg(app, agent, path, rest[:1])
		if err != nil {
			return err
		}
		idx := it.Index
		text := strings.TrimSpace(strings.Join(rest[1:], " "))
		items, err := app.EditTask(agent, path, idx, text, it.Text)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "updated task #%d\n", idx)
		printTaskList(out, items, "all")
		return nil
	case "remove", "rm", "delete", "del":
		it, err := taskItemArg(app, agent, path, rest)
		if err != nil {
			return err
		}
		idx := it.Index
		items, err := app.DeleteTask(agent, path, idx, it.Text)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "removed task #%d\n", idx)
		printTaskList(out, items, "all")
		return nil
	case "move", "mv", "reorder":
		return taskMove(app, out, agent, path, rest)
	case "send":
		return taskSend(ctx, app, out, agent, path, rest)
	}
	return fmt.Errorf("unknown task op %q\n%s", op, usage)
}

// stdin is the confirmation input for interactive prompts, injectable so
// tests can script the y/n answer.
var stdin io.Reader = os.Stdin

// taskSend delivers pending task #n to the named live agent — the CLI twin
// of the TUI Tasks tab's enter/y. It asks for y/N confirmation (skipped with
// --yes) and, like the TUI, refuses done/in-progress tasks and agents that
// are not cleanly idle. On success the item is marked [-] in progress (done
// inside App.SendTaskToAgent, guarded against a checklist that changed).
func taskSend(ctx context.Context, app *frontend.App, out io.Writer, agent, path string, rest []string) error {
	skipConfirm := false
	var idxArgs []string
	for _, a := range rest {
		if a == "--yes" || a == "-y" {
			skipConfirm = true
			continue
		}
		idxArgs = append(idxArgs, a)
	}
	if agent == "" {
		return fmt.Errorf("task send needs an agent name (a --path list has no agent to send to)")
	}
	// Guarded here, before item resolution: an index names a SOURCE, and send
	// needs a live AGENT — falling through would end in a misleading "no live
	// agent named \"0\"" after the list was already read.
	if _, isIndex := domain.ParseTaskSourceIndexRef(agent); isIndex {
		return fmt.Errorf("task send needs an agent name — a task-source index names a list, not the agent to send to (see: hap agents)")
	}
	it, err := taskItemArg(app, agent, path, idxArgs)
	if err != nil {
		return err
	}
	idx := it.Index
	if it.Done {
		return fmt.Errorf("task #%d is %q — only a pending [ ] task can be sent", idx, it.Mark)
	}
	status, err := app.GetStatus(ctx, frontend.WithoutAgentStats())
	if err != nil {
		return err
	}
	// Resolve the live agent by id or short name first; fall back to the
	// agent-type selector form (exactly one live agent of that type wins,
	// mirroring resolveTaskFilePath's rules).
	var live *domain.AgentTransition
	for i, a := range status.MonitoredAgents {
		if a.AgentID == agent || status.AgentName(a.AgentID) == agent {
			live = &status.MonitoredAgents[i]
			break
		}
	}
	if live == nil {
		typeMatches := 0
		for i, a := range status.MonitoredAgents {
			if a.AgentType == agent {
				live = &status.MonitoredAgents[i]
				typeMatches++
			}
		}
		if typeMatches > 1 {
			return fmt.Errorf("%d live agents are of type %q — use the agent id or short name", typeMatches, agent)
		}
	}
	if live == nil {
		return fmt.Errorf("no live agent named %q — see: hap agents", agent)
	}
	if domain.AgentBusy(live.Status) {
		return fmt.Errorf("agent %s is %s — a task can only be sent to a cleanly idle agent", agent, live.Status)
	}
	sourcePath, _, err := app.TaskListFor(agent, "")
	if err != nil {
		return err
	}
	if !skipConfirm {
		// Scripted (non-TTY) runs must opt in explicitly, matching the
		// signatures delete/reset confirmations; tests inject stdin.
		if stdin == os.Stdin && !stdinIsTTY() {
			return fmt.Errorf("confirmation needs a terminal; rerun as: task %s send %d --yes", agent, idx)
		}
		// The marker rides along: what gets delivered is the FOLDED task, so a
		// prompt showing only the title would take a "y" for something larger
		// than it displayed. This is the one moment the operator authorizes the
		// send, so it is the last place the count may be omitted.
		fmt.Fprintf(out, "send task #%d (%s%s) to %s? [y/N] ", idx,
			oneLineText(domain.DisplayTaskText(it.Text), 60), detailMarker(it), agent)
		answer := ""
		if _, err := fmt.Fscanln(stdin, &answer); err != nil {
			answer = "" // EOF or a bare newline both read as the default No
		}
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(out, "aborted — task unchanged")
			return nil
		}
	}
	// Filed for this node's daemon, which resolves the pane, the agent type and
	// the source's template from its own config and delivers. The busy check
	// above stays as a fast, friendly refusal; the authoritative one runs in the
	// executor, against a live listing rather than the roster.
	//
	// Remote agents are deliberately not reachable here yet: `hap task` reads
	// the list through this node's [[task_sources]], which never describes
	// another machine's. The TUI's Tasks tab, which renders fleet lists from
	// the shared database, can send them.
	//
	// No extra wrapping: the errors already state the phase. The item is
	// reserved before delivering, so an error here is either a pre-delivery
	// refusal (the agent stopped being idle, the checklist moved) or a delivery
	// failure whose reservation was rolled back — either way the task is not in
	// the agent, and retrying is safe.
	if err := app.SendTaskToAgentOn(ctx, "", agent, sourcePath, idx, it.Text); err != nil {
		return err
	}
	fmt.Fprintf(out, "task #%d sent to %s and marked [-] in progress\n", idx, agent)
	return nil
}

// taskDropList removes a whole checklist from the hap database — the CLI twin
// of the TUI Tasks tab's shift-X, and the forced counterpart of the daemon's
// orphan sweep: no age test, no check that a task source still names the list.
//
// It is spelled drop-list rather than the obvious rm because `remove|rm|delete|
// del` is already the ITEM-level delete on this same verb. A list-level removal
// has to be impossible to type by accident.
//
// Only a list kept in hap's own database can be dropped. A local file and a
// gist entry are the operator's own — hap did not create the directory or the
// gist and must not delete out of either — which the backend says itself; the
// check here is the early, friendlier form of the same refusal.
//
// It is NOT "prevent recreation": a still-configured source recreates its list
// on demand with a fresh header, so the confirmation says so before acting.
func taskDropList(ctx context.Context, app *frontend.App, out io.Writer, agent, path string, rest []string) error {
	skipConfirm := false
	for _, a := range rest {
		switch a {
		case "--yes", "-y":
			skipConfirm = true
		default:
			return fmt.Errorf("task drop-list takes no arguments (got %q) — it removes the WHOLE list; to delete one task use: task %s remove <n>",
				a, targetSpelling(agent, path))
		}
	}
	resolved, _, err := app.TaskListFor(agent, path)
	if err != nil {
		return err
	}
	if !isDBLocator(resolved) {
		return fmt.Errorf("%s is not kept in the hap database, so it is not hap's to delete — remove it yourself "+
			"(only sources whose provider is %q can be dropped)", tasklocator.Display(resolved), config.ProviderDatabase)
	}
	// A missing list is not a failure here — the caller asked for it to be
	// gone and it is — so the count degrades to zero rather than aborting.
	// Without this, dropping an already-gone list errors out before it can
	// report "nothing to delete", which is also the shape a cross-node drop
	// takes under the default engine, where another machine's row is simply
	// not in this database.
	items, err := app.ListTasks("", resolved)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !skipConfirm {
		// Scripted (non-TTY) runs must opt in explicitly, matching task send
		// and the signatures delete/reset confirmations; tests inject stdin.
		if stdin == os.Stdin && !stdinIsTTY() {
			return fmt.Errorf("confirmation needs a terminal; rerun as: task %s drop-list --yes", targetSpelling(agent, path))
		}
		// The item count rides along for the same reason task send prints the
		// task: this is the one moment the operator authorizes the loss, so it
		// is the last place the size of it may be omitted. The recreation note
		// is not a caveat but the answer to the question the operator asks
		// next, and it stops this being filed as a bug.
		fmt.Fprintf(out, "delete task list %s and its %d task(s)? a configured source recreates it empty [y/N] ",
			tasklocator.Display(resolved), len(items))
		answer := ""
		if _, err := fmt.Fscanln(stdin, &answer); err != nil {
			answer = "" // EOF or a bare newline both read as the default No
		}
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(out, "aborted — task list unchanged")
			return nil
		}
	}
	deleted, err := app.DeleteTaskList(ctx, resolved)
	if err != nil {
		return err
	}
	if !deleted {
		// Not an error: the caller asked for it to be gone and it is. Under
		// the default engine each machine has its own database file, so this
		// is also what a cross-node --node/--path drop reports there — the row
		// is not missing, it was never on this machine to begin with.
		fmt.Fprintf(out, "no task list at %s — nothing to delete\n", tasklocator.Display(resolved))
		return nil
	}
	fmt.Fprintf(out, "deleted task list %s (%d task(s))\n", tasklocator.Display(resolved), len(items))
	return nil
}

// targetSpelling renders the target back the way the operator named it, so a
// suggested rerun is one they can paste.
func targetSpelling(agent, path string) string {
	if agent != "" {
		return agent
	}
	return "--path " + path
}

// oneLineText compacts task text for the confirmation prompt, truncating by
// runes so multi-byte text never splits into mojibake.
func oneLineText(s string, limit int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit-1]) + "…"
	}
	return s
}

// taskTarget peels the leading target off a `task` argument list: either
// --path <file> (also --path=<file>) or a positional <agent>. It returns the
// resolved agent/path and the remaining args (the op and its arguments).
func taskTarget(args []string) (agent, path, node string, rest []string, err error) {
	if len(args) == 0 {
		return "", "", "", nil, nil
	}
	switch {
	case args[0] == "--path" || args[0] == "-path":
		if len(args) < 2 {
			return "", "", "", nil, fmt.Errorf("--path requires a file argument")
		}
		return "", args[1], "", args[2:], nil
	case strings.HasPrefix(args[0], "--path="):
		return "", strings.TrimPrefix(args[0], "--path="), "", args[1:], nil
	case args[0] == "--node" || strings.HasPrefix(args[0], "--node="):
		// --node <node> <agent> …: another machine's list, kept in the shared
		// database by a `database`-provider source. The agent (or list name)
		// that follows is required — a node alone names no list.
		var rest []string
		if args[0] == "--node" {
			if len(args) < 2 {
				return "", "", "", nil, fmt.Errorf("--node requires a node (label or id) argument")
			}
			node, rest = args[1], args[2:]
		} else {
			node, rest = strings.TrimPrefix(args[0], "--node="), args[1:]
		}
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return "", "", "", nil, fmt.Errorf("--node %s needs the agent (or list name) whose list to open before the task op", node)
		}
		return rest[0], "", node, rest[1:], nil
	case strings.HasPrefix(args[0], "-"):
		return "", "", "", nil, fmt.Errorf("expected an agent name, a task-source index, --path <file>, or --node <node> <agent> before the task op, got %q", args[0])
	default:
		return args[0], "", "", args[1:], nil
	}
}

func taskTargetLabel(agent, path string) string {
	if path != "" {
		return "--path " + path
	}
	return agent
}

// taskItemArg resolves the first argument into the item it names. The argument
// is a task REFERENCE, not necessarily a position: a checklist that numbers its
// own tasks ("3.4 Implement …") is addressed by those ids, which is what an
// agent reads in its prompt; "#3" always means position 3. domain.ResolveTaskRef
// owns the rules — this only supplies the list.
//
// Every MUTATING caller must pass the returned Text back as the expectText
// guard: resolution happens before the file lock, so a concurrent add/remove
// would otherwise shift positions under the resolved index and rewrite the
// wrong line.
func taskItemArg(app *frontend.App, agent, path string, args []string) (domain.ChecklistItem, error) {
	if err := checkTaskRefArg(args); err != nil {
		return domain.ChecklistItem{}, err
	}
	return app.ResolveTaskRef(agent, path, args[0])
}

// taskItemArgIn is taskItemArg against an ALREADY-READ list, for a caller that
// needs the list too. Resolving from the same snapshot the rest of the command
// reasons about is the point: two reads can straddle a concurrent edit, and
// then the index one half resolved names a different task in the other's list.
func taskItemArgIn(tasks []domain.ChecklistItem, args []string) (domain.ChecklistItem, error) {
	if err := checkTaskRefArg(args); err != nil {
		return domain.ChecklistItem{}, err
	}
	index, err := domain.ResolveTaskRef(tasks, args[0])
	if err != nil {
		return domain.ChecklistItem{}, err
	}
	return tasks[index-1], nil
}

// checkTaskRefArg rejects a missing or syntactically impossible reference. Both
// resolvers call it BEFORE anything reads the checklist, so `done xyz` on a
// missing file reports the typo that caused it rather than the file error.
func checkTaskRefArg(args []string) error {
	if len(args) == 0 {
		return domain.ErrTaskRefRequired
	}
	if !domain.TaskRefSyntaxOK(args[0]) {
		return fmt.Errorf("invalid task number %q — pass a task id from the list (e.g. 3.4) or a position (e.g. '#3')", args[0])
	}
	return nil
}

func taskToggle(app *frontend.App, out io.Writer, agent, path string, rest []string, done bool) error {
	it, err := taskItemArg(app, agent, path, rest)
	if err != nil {
		return err
	}
	idx := it.Index
	items, err := app.SetTaskDone(agent, path, idx, done, it.Text)
	if err != nil {
		return err
	}
	state := "done"
	if !done {
		state = "pending"
	}
	fmt.Fprintf(out, "task #%d marked %s\n", idx, state)
	printTaskList(out, items, "all")
	return nil
}

// taskStart marks item n with the [-] in-progress marker — the op the default
// next-task template tells an agent to run when it begins working a task.
func taskStart(app *frontend.App, out io.Writer, agent, path string, rest []string) error {
	it, err := taskItemArg(app, agent, path, rest)
	if err != nil {
		return err
	}
	idx := it.Index
	items, err := app.MarkTaskInProgress(agent, path, idx, it.Text)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "task #%d marked in-progress\n", idx)
	printTaskList(out, items, "all")
	return nil
}

// taskMove reorders one item. The SOURCE is a task reference (an id like 3.4,
// or '#3' for a position), matching every other `hap task` op; the DESTINATION
// is always a POSITION, because that is the only thing that is unambiguous
// here: after the move the item's own id is unchanged, so naming the target by
// id would ask "put 5 where 2 is" and leave "which 2 — before or after the
// shift?" open. `up`/`down` are the one-step forms the TUI's keys drive.
//
// ONE read of the checklist decides everything (taskMoveIn). Resolving the
// reference and then RE-READING for the destination let a concurrent edit
// answer the two halves from different files: the index one read resolved can
// name a different task in the other's list, so the sibling step, the
// off-the-end check and the reported position could all describe a checklist
// the caller never named. The write itself was never at risk — expectText
// refuses inside the lock — but a command that reports one thing and does
// another is not one an operator can reason about.
func taskMove(app *frontend.App, out io.Writer, agent, path string, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: task %s move <n> <position|up|down> (see: hap help task)",
			taskTargetLabel(agent, path))
	}
	// Before the read, so a typo is reported as a typo even when the file
	// cannot be read — the ordering taskItemArg guarantees for every other op.
	if err := checkTaskRefArg(args[:1]); err != nil {
		return err
	}
	tasks, err := app.ListTasks(agent, path)
	if err != nil {
		return err
	}
	return taskMoveIn(app, out, agent, path, args, tasks)
}

// taskMoveIn is taskMove decided entirely from the `tasks` snapshot: which item
// the reference names, which sibling a relative step lands on, whether that
// step ran off the end, and which position to report. Taking the snapshot as a
// parameter is what makes that single-snapshot property structural — there is
// no second list for the two halves to disagree about, and a test can hand it
// one deliberately at odds with the file on disk.
func taskMoveIn(app *frontend.App, out io.Writer, agent, path string, args []string, tasks []domain.ChecklistItem) error {
	it, err := taskItemArgIn(tasks, args[:1])
	if err != nil {
		return err
	}
	idx := it.Index
	// "down" is one SIBLING, not one position, since the position after a
	// parent is its own first child.
	to, relative, err := moveDestination(args[1], idx, tasks)
	if err != nil {
		return err
	}
	// A relative step off either end is a normal thing to ask for — it is what
	// a repeated `move X up` does when it reaches the top, and equally what it
	// does for a task that has no sibling on that side — so it is reported as
	// "already there" rather than the bare "no task #0" the position validator
	// would raise for a number the caller never typed.
	if n := len(tasks); relative && (to < 1 || to > n) {
		edge := "top"
		if to > idx {
			edge = "bottom"
		}
		fmt.Fprintf(out, "task #%d is already at the %s of its siblings\n", idx, edge)
		return nil
	}
	if to == idx {
		// Short-circuit before the mutation: taskfile.Mutate writes
		// unconditionally, so calling through would rewrite the file (new
		// mtime, new inode) purely to report that nothing changed.
		fmt.Fprintf(out, "task #%d is already at position #%d\n", idx, to)
		return nil
	}
	items, err := app.MoveTask(agent, path, idx, to, it.Text)
	if err != nil {
		return err
	}
	// Report where the task LANDED, not the destination that was asked for.
	// Moving down, the source subtree vacates the positions above the
	// destination, so the item usually ends up earlier than `to` — printing `to`
	// would contradict the list printed on the very next line.
	fmt.Fprintf(out, "moved task #%d to position #%d\n", idx, moveLanding(tasks, idx, to))
	printTaskList(out, items, "all")
	return nil
}

// moveLanding is the position domain.MoveChecklistItem leaves the item at,
// derived from the SAME pre-move snapshot the move was decided from. Moving up
// it is the destination itself; moving down it is the destination shifted back
// by however much more of the list the source subtree occupied than the
// destination's does.
func moveLanding(tasks []domain.ChecklistItem, from, to int) int {
	if to < from {
		return to
	}
	return to + domain.SubtreeSize(tasks, to) - domain.SubtreeSize(tasks, from)
}

// moveDestination resolves a move target to a 1-based position, reporting
// whether it was RELATIVE ("up"/"down", one step from idx) — the caller treats
// a relative step off the end as "already there" rather than an error, since
// walking a task to the top with repeated `up` naturally ends there. An
// absolute position is never clamped: a destination the caller actually typed
// is rejected by name if no such task exists.
//
// A relative step moves one SIBLING, which `tasks` is needed to find: the
// position after a parent is its own first child, and swapping a parent with
// its child is re-parenting, which MoveChecklistItem refuses. Stepping by
// position would make `move X down` fail on every nested list. When the item
// has no sibling that way the result is deliberately off the end in THAT
// direction (0 going up, past the last item going down), so the caller's
// edge check reports the side the operator actually asked for.
//
// `tasks` is the caller's single snapshot — the same one the reference was
// resolved against, so `idx` always names the item the step is computed for.
func moveDestination(arg string, idx int, tasks []domain.ChecklistItem) (to int, relative bool, err error) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "up":
		return domain.SiblingPosition(tasks, idx, -1), true, nil
	case "down":
		if p := domain.SiblingPosition(tasks, idx, 1); p > 0 {
			return p, true, nil
		}
		return len(tasks) + 1, true, nil
	}
	digits := strings.TrimPrefix(strings.TrimSpace(arg), "#")
	// Digits only: strconv.Atoi also accepts a sign, and "+2" reading as
	// position 2 would quietly answer a relative-looking request absolutely.
	if digits == "" || strings.TrimFunc(digits, unicode.IsDigit) != "" {
		return 0, false, fmt.Errorf("invalid destination %q — pass a position (e.g. 2 or '#2'), or up/down", arg)
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0, false, fmt.Errorf("invalid destination %q — pass a position (e.g. 2 or '#2'), or up/down", arg)
	}
	return n, false, nil
}

func taskList(app *frontend.App, out io.Writer, agent, path string, args []string) error {
	fs := flag.NewFlagSet("task list", flag.ContinueOnError)
	status := fs.String("status", "all", "filter by status: all|pending|done")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *status {
	case "all", "pending", "done":
	default:
		return fmt.Errorf("invalid --status %q (all|pending|done)", *status)
	}
	// Resolve the file once and list from it, so the path printed in the hints
	// is exactly the file the items above came from.
	resolved, sourceIndex, err := app.TaskListFor(agent, path)
	if err != nil {
		return err
	}
	items, err := app.ListTasks("", resolved)
	if err != nil {
		return err
	}
	printTaskList(out, items, *status)
	// The task-management instructions are stated here and nowhere else: the
	// next-task prompt only points the agent at `hap task <agent> list`, so it
	// reads them beside the actual task numbers. Only `list` prints them —
	// the mutating ops reprint the list without repeating the instructions.
	// The hints must match where the list actually lives. `resolved` is a
	// LOCATOR: printing it raw would show the agent a gist:// string. The
	// fallback selector the hints offer is the task-source INDEX, which works
	// under every provider — --path reads a local file and under a remote one
	// names something that does not exist.
	switch {
	case agent == "" && isDBLocator(resolved):
		// Another node's database list, opened with --node (or its locator):
		// the agent is not on this machine, so the remote hints' `<agent>`
		// placeholder would send the operator to a name hap here cannot
		// resolve. The locator itself IS re-runnable through --path — a
		// scheme'd string is passed to the store verbatim — so the hints
		// spell that.
		fmt.Fprint(out, "\n"+domain.TaskManagementHints("", resolved, sourceIndex))
	case tasklocator.Remote(resolved):
		fmt.Fprint(out, "\n"+domain.RemoteTaskManagementHints(agent, tasklocator.Display(resolved), sourceIndex))
	default:
		fmt.Fprint(out, "\n"+domain.TaskManagementHints(agent, resolved, sourceIndex))
	}
	return nil
}

// isDBLocator reports whether a resolved task-list address names a list kept in
// the hap database (db://<node>/<name>).
func isDBLocator(locator string) bool {
	_, ok := tasklocator.ParseDB(locator)
	return ok
}

// formatTask renders one item, preserving its raw checkbox rune so an
// in-progress "[-]" (or any non-standard marker) is shown as-is rather than
// collapsed to "[x]". The task id is shown unescaped (domain.DisplayTaskText):
// a listing that printed "8\.1" would read as if the backslash were part of
// the id somebody has to type back.
func formatTask(it domain.ChecklistItem) string {
	return fmt.Sprintf("#%d\t[%s]\t%s", it.Index, it.Mark, domain.DisplayTaskText(it.Text))
}

// detailMarker labels an item that carries nested sub-items, so a one-line
// listing never reads as if the title were the whole task. The count is what
// `get` prints in full and what the delivered prompt folds in; a flat item gets
// nothing. Only the LISTING appends it — `get` prints the lines themselves, so
// announcing them there would be noise.
func detailMarker(it domain.ChecklistItem) string {
	n := len(it.Detail)
	if n == 0 {
		return ""
	}
	if n == 1 {
		return " (+1 detail line)"
	}
	return fmt.Sprintf(" (+%d detail lines)", n)
}

// printTaskList prints items matching the status filter, numbered by absolute
// file position (the number never depends on the filter), then a count summary.
func printTaskList(out io.Writer, items []domain.ChecklistItem, status string) {
	shown, inProgress, done := 0, 0, 0
	for _, it := range items {
		// An in-progress "[-]" item has Done==true (it is no longer pending)
		// but must not be summarized as done.
		switch {
		case it.Mark == domain.MarkInProgress:
			inProgress++
		case it.Done:
			done++
		}
		if status == "pending" && it.Done {
			continue
		}
		if status == "done" && !it.Done {
			continue
		}
		fmt.Fprintln(out, formatTask(it)+detailMarker(it))
		shown++
	}
	if shown == 0 {
		if len(items) == 0 {
			fmt.Fprintln(out, "no tasks in this list")
		} else {
			fmt.Fprintf(out, "no %s tasks (%d total)\n", status, len(items))
		}
		return
	}
	fmt.Fprintf(out, "%d task(s): %d pending, %d in-progress, %d done\n",
		len(items), len(items)-done-inProgress, inProgress, done)
}

func clearData(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) == 0 || args[0] != "--yes" {
		return fmt.Errorf("this permanently clears learned history and audit data; rerun as: clear-data --yes")
	}
	if err := app.ClearData(ctx); err != nil {
		return err
	}
	fmt.Fprintln(out, "learned history and audit data cleared")
	return nil
}

// reloadNote says whether a running daemon picked the change up. It must never
// claim a reload that did not happen: a config write succeeds with no daemon
// listening (the daemon reads config at start), and telling an operator
// "daemon reloaded" while nothing is running hides exactly the state they are
// about to be confused by.
func reloadNote(reloaded bool) string {
	if reloaded {
		return " (daemon reloaded)"
	}
	return " (saved — no daemon running; it takes effect when the daemon starts)"
}
