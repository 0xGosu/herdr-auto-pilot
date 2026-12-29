package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/updatecheck"
)

// The command registry is the single source of truth for dispatch, help, and
// next-step footers: `Run` looks a verb up here instead of switching on it, so
// a verb cannot exist without its documentation.

// Handler runs one CLI verb. out is the writer Run wrapped (see hintWriter),
// so verbs printing their own footer can consult hintsOn.
type Handler func(context.Context, *frontend.App, io.Writer, []string) error

// FlagDoc documents one flag of a verb. Arg is the value placeholder ("" for a
// boolean flag) and Default the value used when the flag is absent.
type FlagDoc struct {
	Name    string
	Arg     string
	Default string
	Desc    string
}

// Command is one CLI verb with everything needed to run and explain it.
type Command struct {
	// Name is the canonical spelling, and may be TWO words for a `hap config`
	// topic ("config rules"). Run resolves the longer spelling first, so a
	// two-word entry is dispatched without its parent verb's handler having to
	// route to it.
	Name    string
	Aliases []string
	// MovedFrom lists former TOP-LEVEL spellings that still dispatch here but
	// print a one-line migration note. Everything that writes config.toml now
	// lives under `hap config`; the old spellings keep working so existing
	// scripts — and hap's own older audit rows and hints — do not break.
	//
	// Distinct from Aliases, which are equal spellings nobody is being moved
	// off (`sigs` for `signatures`): only a MovedFrom hit prints the note.
	MovedFrom []string
	// Hidden keeps the entry out of `hap help`'s command list. The `hap config`
	// topics are hidden because their parent already lists them; they are still
	// fully documented (`hap help config rules`) and Lookup still resolves them.
	Hidden  bool
	Group   string
	Summary string
	// Usage lists every accepted syntax form, including subcommands.
	Usage   []string
	Flags   []FlagDoc
	Details string
	// Examples are copy-pasteable command lines.
	Examples []string
	// Next is the static footer Run prints after a successful run.
	Next []Hint
	// SelfHints marks a verb that prints its own footer (it needs live ids);
	// Run must not add a second one.
	SelfHints bool
	// Bare marks a verb whose stdout is a single value meant to be captured by
	// a script (`hap state-dir`); it never prints a footer.
	Bare bool
	// Handler is nil for verbs dispatched by main (daemon, tui, mcp, …); they
	// are listed here so `hap help` documents them in one place.
	Handler Handler
}

// Command groups, in the order `hap help` prints them.
const (
	groupCore      = "Core"
	groupOperate   = "Operate"
	groupLearning  = "Learning"
	groupConfigure = "Configure"
	groupTasks     = "Tasks"
	groupData      = "Data"
)

var groupOrder = []string{groupCore, groupOperate, groupLearning, groupConfigure, groupTasks, groupData}

var (
	commandsOnce sync.Once
	commandList  []Command
	commandIndex map[string]*Command
)

// Commands returns a copy of the registry. It is built lazily (rather than as a
// package-level var) so an entry may reference a handler that itself reads the
// registry — a var initializer would reject that as an initialization loop. The
// copy keeps callers from mutating the process-wide table.
func Commands() []Command {
	commandsOnce.Do(buildCommands)
	return append([]Command(nil), commandList...)
}

// Lookup resolves a verb or alias to its command.
func Lookup(name string) (*Command, bool) {
	commandsOnce.Do(buildCommands)
	c, ok := commandIndex[name]
	return c, ok
}

func buildCommands() {
	commandList = []Command{
		{
			Name:    "daemon",
			Group:   groupCore,
			Summary: "run the monitoring daemon (the process that watches agents and answers them)",
			Usage:   []string{"hap daemon", "hap daemon --ensure", "hap daemon --ensure --replace-only", "hap daemon --restart", "hap daemon --reload"},
			Flags: []FlagDoc{
				{Name: "--ensure", Desc: "start a daemon only if none is running; replace one left by an older binary or a binary at a different path (this is what herdr's event hook runs, and how you pick up a rebuild). Run from a plugin install that herdr has since replaced, it hands over to the install herdr now runs instead of starting the old build"},
				{Name: "--replace-only", Desc: "with --ensure: replace a running daemon, but never start one when none is running (used by the plugin install step, so installing hap does not bring a daemon up as a side effect)"},
				{Name: "--restart", Desc: "stop the running daemon whatever binary it came from, and start a fresh one from the install herdr runs (starts one if none is running) — the only way to pick up a [database] or [logging] change, apart from database.sync_paused, which applies on a reload. It waits for the new daemon to report healthy, and says so plainly when it does not"},
				{Name: "--reload", Desc: "ask the running daemon to re-read config.toml, without restarting it; fails when no daemon is running"},
			},
			Details: "Without a flag the daemon runs in the foreground and holds the state-dir lock.\n" +
				"Exactly one daemon may run per state dir. --ensure, --restart and --reload are\n" +
				"alternatives; passing more than one is refused.\n\n" +
				"After upgrading or rebuilding hap, run `hap daemon --ensure` — `hap status` reports a\n" +
				"daemon from an older binary as STALE, and one whose own binary an upgrade removed as\n" +
				"BINARY REMOVED. --ensure does nothing when the running daemon is already this binary,\n" +
				"which is why a settings change needs one of the two below instead.\n\n" +
				"--reload vs --restart: most config is re-read on a reload (every `hap config` write\n" +
				"sends the same nudge). [database] and [logging] are NOT — they are read once, when a\n" +
				"process opens its store, so switching engine, pointing at a different shared database,\n" +
				"rotating its token, changing node_label or the log level takes effect only in a NEW\n" +
				"process. Front ends read their store once too, so reopen `hap tui` after a restart.\n" +
				"The ONE exception is database.sync_paused, which applies on a --reload (every\n" +
				"`hap config set` sends one): the sync loop asks the live config before each pull and\n" +
				"push, because taking a machine off the wire must not cost the herd the in-flight work\n" +
				"a restart discards.\n\n" +
				"--restart does not report success on the fork alone: a [database] error exits AFTER the\n" +
				"new daemon takes the lock, so it waits for a heartbeat from the process now holding that\n" +
				"lock. A first start on a shared database copies all of it first: --restart prints the\n" +
				"progress and waits for as long as there is any (Ctrl+C stops the waiting, not the daemon).\n" +
				"Failing to see a healthy one it says so and EXITS NON-ZERO, so `hap daemon --restart && …`\n" +
				"never proceeds on an unknown — run `hap status --stderr` then. It also does not count as a crash: an\n" +
				"operator restarting repeatedly while getting a setting right would otherwise trip the\n" +
				"crash-loop breaker, which auto-disables semantic matching. A breaker that has already\n" +
				"given up still refuses the start, naming the [embedding] change that clears it.",
			Examples: []string{"hap daemon --ensure", "hap daemon --restart", "hap daemon --reload", "hap status"},
			Next: []Hint{
				{Cmd: "hap status", Why: "confirm the daemon is running and healthy"},
				{Cmd: "hap agents", Why: "see which agents it is watching"},
			},
		},
		{
			Name:    "tui",
			Group:   groupCore,
			Summary: "run the interactive TUI control pane",
			Usage:   []string{"hap tui"},
			Details: "Tabs: Agents, Tasks, Escalations, Audit, Chat, Rules, Config, Pause/Kill.\n" +
				"Chat lists the channels and follows an opened one live; it only reads.\n" +
				"Nearly everything the TUI does is also a CLI verb, which is what scripts and AI\n" +
				"agents should use — the Config tab's `hap` symlink shortcut is `hap link`, and\n" +
				"the daemon-stderr viewer (`!`) is `hap status --stderr`.\n" +
				"Only ONE TUI stays open: each instance re-polls the whole state every 2s (30s\n" +
				"once idle for 10 minutes), so\n" +
				"starting one closes the older ones. Raise the cap with `hap config set\n" +
				"tui.max_instances <n>`, or set 0 for no limit.",
			Examples: []string{"hap tui"},
			Next: []Hint{
				{Cmd: "hap status", Why: "the same overview, non-interactive"},
			},
		},
		{
			Name:    "mcp",
			Group:   groupCore,
			Summary: "run the stdio MCP server used by the LLM fallback",
			Usage:   []string{"hap mcp"},
			Details: "Not meant to be run by hand: the consult LLM CLI launches it to call\n" +
				"get_context / submit_decision. Run it manually only to replay a request id.",
			Examples: []string{"HAP_REQUEST_ID=<id> hap mcp"},
			Next: []Hint{
				{Cmd: "hap audit --limit 20", Why: "see what the LLM decided"},
			},
		},
		{
			Name:     "version",
			Group:    groupCore,
			Summary:  "print the hap version",
			Usage:    []string{"hap version"},
			Examples: []string{"hap version"},
			Next: []Hint{
				{Cmd: "hap status", Why: "check the running daemon is the same version"},
			},
		},
		{
			Name:    "skill",
			Aliases: []string{"--skill"},
			Group:   groupCore,
			Summary: "print the bundled hap agent skill document, or install it for coding agents",
			Usage:   []string{"hap skill", "hap skill show", "hap --skill", "hap skill install <claude|codex|agy|agents>..."},
			Details: "The SKILL.md that teaches a coding agent to drive hap ships inside the binary,\n" +
				"so no repo checkout is needed. Without arguments (or with the explicit `show`)\n" +
				"the document is printed to stdout. `install` writes it into the named agents'\n" +
				"skill directories:\n" +
				"  claude → ~/.claude/skills/hap/SKILL.md\n" +
				"  codex  → ~/.codex/skills/hap/SKILL.md\n" +
				"  agy    → ~/.gemini/antigravity-cli/skills/hap/SKILL.md\n" +
				"  agents → ~/.agents/skills/hap/SKILL.md   (other tools sharing ~/.agents)\n" +
				"The TUI's Config tab offers the same install as a quick shortcut.\n" +
				"\n" +
				"The orchestrator session needs no install: hap writes this skill and the\n" +
				"hap-orchestrator one into its working directory (<state>/orchestrator/.claude/\n" +
				"skills/) whenever it checks on it, so the session can re-read them after a\n" +
				"context compaction, and an upgrade refreshes them. Set\n" +
				"full_self_prompting.orchestrator_agent_cwd and hap writes nothing there — it is\n" +
				"your directory — and its brief changes to match, sending the session to\n" +
				"`hap --skill` and `herdr --skill` instead. This install covers the hap skill\n" +
				"anywhere you like; hap-orchestrator goes only into hap's own directory.",
			Examples: []string{"hap skill | less", "hap skill install claude codex"},
			Bare:     true,
		},
		{
			Name:    "help",
			Group:   groupCore,
			Summary: "print this overview, or a full guide for one command",
			Usage:   []string{"hap help", "hap help <command>", "hap <command> --help"},
			Details: "Every command also accepts --help (or -h) anywhere in its arguments.\n" +
				"The \"Next steps\" footers under command output can be turned off three ways:\n" +
				"  hap config set cli.ai_agent_friendly_output false   (persistent, default true)\n" +
				"  HAP_NO_HINTS=1 hap <command>                        (one environment)\n" +
				"  hap <command> --no-hints                            (one invocation)\n" +
				"None of them affect these help pages.",
			Examples: []string{"hap help", "hap help task", "hap escalations --help"},
			Next: []Hint{
				{Cmd: "hap help <command>", Why: "the full guide for one command"},
				{Cmd: "hap status", Why: "is automation running, and is anything waiting?"},
			},
		},

		// ---------------------------------------------------------------- Operate
		{
			Name:    "update",
			Group:   groupOperate,
			Summary: "install the newest hap release",
			Usage:   []string{"hap update", "hap update --force"},
			Flags: []FlagDoc{
				{Name: "--force", Desc: "required when this binary is not a release (a `herdr plugin link` working tree): installing would replace that checkout"},
			},
			Details: "Runs `herdr plugin install " + updatecheck.Repo + " --yes` — the same\n" +
				"upgrade the TUI header points at when it flags a newer version. The running\n" +
				"daemon keeps working on the old binary until it is handed over; `hap daemon\n" +
				"--ensure` does that immediately. herdr installs every update into a new\n" +
				"directory, so a `hap` symlink on your PATH that pointed at the previous\n" +
				"install is repointed at the new one (see `hap link`;\n" +
				"a `hap` that is not one of hap's own installs is never touched). When that\n" +
				"was not possible the printed follow-up names the NEWLY installed binary by\n" +
				"absolute path, so the hand-over cannot restart the old version.\n" +
				"The version check behind the header hint is the plugin's only outbound network\n" +
				"call; turn it off with `hap config set tui.disable_check_for_update true`.\n" +
				"That switch silences the TUI hint; `hap update` still asks GitHub which\n" +
				"version it is installing, because you asked for the upgrade.",
			Next: []Hint{
				{Cmd: "hap daemon --ensure", Why: "hand the running daemon over to the new build now"},
				{Cmd: "hap status", Why: "confirm the daemon is healthy on the new version"},
			},
			Examples: []string{"hap update"},
			Handler:  update,
		},
		{
			Name:    "link",
			Group:   groupOperate,
			Summary: "put `hap` on your PATH: symlink it to this binary",
			Usage:   []string{"hap link"},
			Details: "herdr runs the plugin as ./bin/hap inside its install directory and puts\n" +
				"nothing on PATH, so `hap` in a shell works only through a symlink. This creates\n" +
				"it, or repoints one stranded by a plugin update: herdr installs every update\n" +
				"into a new directory, and from herdr 0.9.5 keeps the previous one until its\n" +
				"server exits — so a stranded `hap` first keeps working as the OLD version, and\n" +
				"only later reads \"command not found\". It is the same action as the TUI Config\n" +
				"tab's Quick Shortcuts row.\n" +
				"An existing `hap` symlink is found wherever it is on PATH and reused; a new one\n" +
				"goes in the first of these you can write: /usr/local/bin, the directory herdr\n" +
				"itself runs from (when it is on PATH), ~/.local/bin (created if missing — the\n" +
				"output says so when that directory is not on PATH).\n" +
				"A stale `hap` symlink in a directory you cannot write (a /usr/local/bin/hap once\n" +
				"made with sudo) is left alone and a new one is created instead; the output then\n" +
				"names the `sudo rm` that stops the old one shadowing it. A regular file named\n" +
				"hap, or a symlink to a binary that is not one of hap's own plugin installs, is\n" +
				"never replaced: remove it yourself first.\n" +
				"When `hap` is already \"command not found\", run the installed binary by path:\n" +
				"`<plugin_root>/bin/hap link`, with plugin_root as `herdr plugin list --json`\n" +
				"reports it for herd-auto-prompter.",
			Examples: []string{"hap link"},
			Next: []Hint{
				{Cmd: "hap version", Why: "confirm `hap` on PATH is this build"},
				{Cmd: "hap status", Why: "check the daemon it talks to"},
			},
			Handler: link,
		},
		{
			Name:    "status",
			Group:   groupOperate,
			Summary: "automation state, daemon health, pending escalations, agent count",
			Usage:   []string{"hap status [--stderr]"},
			Flags: []FlagDoc{
				{Name: "--stderr", Desc: "also print the captured daemon stderr — the crash output the health line only names"},
			},
			Details: "Exits non-zero when the daemon is unhealthy (hung, crash-looping, or the\n" +
				"crash-loop breaker gave up) — the body explains which, without an \"error:\" line.\n" +
				"Also reports semantic-matching state and embedding drift when present.\n" +
				"`--stderr` appends the whole captured tail, for when the one-line summary in\n" +
				"the health line is not enough to say why the daemon died.",
			Next: []Hint{
				{Cmd: "hap escalations", Why: "the queue of decisions hap wants a human for"},
				{Cmd: "hap agents", Why: "which agents are watched, and their state"},
				{Cmd: "hap daemon --ensure", Why: "start or replace the daemon"},
			},
			Examples:  []string{"hap status", "hap status --stderr"},
			SelfHints: true,
			Handler:   status,
		},
		{
			Name:    "agents",
			Group:   groupOperate,
			Summary: "list monitored agents (name, id, type, status, automation, cwd, mode, node)",
			Usage:   []string{"hap agents"},
			Details: "One tab-separated row per agent. \"automation\" is enabled/disabled/snoozed\n" +
				"(see `hap disable` and `hap snooze`); \"mode\" is the agent's own permission mode (see `hap mode`); cwd\n" +
				"is the agent's working directory. Either is \"-\" when it could not be read, so\n" +
				"the field count stays constant for parsers. The last field is the node the\n" +
				"agent runs on: under a shared database (`database.engine = turso` or `libsql`) other\n" +
				"machines' agents follow this machine's, with \"(stale)\" in the status when\n" +
				"that machine's daemon has stopped reporting. Give an agent a short name with\n" +
				"`hap rename` — task sources and `hap task <agent>` address agents by that name.",
			Next: []Hint{
				{Cmd: "hap task <agent> list", Why: "the agent's task list"},
				{Cmd: "hap rename <agent-or-pane-id> <name>", Why: "give it a short name"},
				{Cmd: "hap mode <agent> plan", Why: "put it in plan mode"},
				{Cmd: "hap capture <agent>", Why: "re-classify its pane now"},
			},
			Examples:  []string{"hap agents"},
			SelfHints: true,
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, _ []string) error {
				return agents(ctx, app, out)
			},
		},
		{
			Name:    "capture",
			Group:   groupOperate,
			Summary: "re-run the normal capture pipeline for one live agent",
			Usage:   []string{"hap capture [--node <label|id>] <agent-name-or-pane-id>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "Asks the running daemon to classify that agent's pane right now, as if herdr\n" +
				"had raised an attention event. Use it when an agent looks blocked but nothing\n" +
				"showed up in `hap escalations`. Requires a running, current daemon.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) `--node` acts on an\n" +
				"agent on another machine: the request is queued and that machine's daemon runs\n" +
				"it, so it lands when that node next syncs. Without --node an agent that exists\n" +
				"only on another node is refused rather than guessed — every herdr has a pane 1.",
			Examples: []string{"hap capture vivid-falcon", "hap capture --node laptop %12"},
			Next: []Hint{
				{Cmd: "hap escalations", Why: "see what the capture produced (allow a few seconds)"},
				{Cmd: "hap audit --limit 10", Why: "see the decision even if it did not escalate"},
			},
			Handler: capture,
		},
		{
			Name:    "rename",
			Group:   groupOperate,
			Summary: "give an agent a short name used by task sources and `hap task`",
			Usage:   []string{"hap rename [--node <label|id>] <agent-or-name> <new-name>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "The first argument is the agent's current pane id or short name. Names are how\n" +
				"task sources (`--agent`) and `hap task <agent> …` select an agent, so renaming\n" +
				"an agent re-points those selectors at it. A name is unique per MACHINE, so a\n" +
				"remote rename can come back with a different name than you asked for.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) `--node` acts on an\n" +
				"agent on another machine: the request is queued and that machine's daemon runs\n" +
				"it, so it lands when that node next syncs. Without --node an agent that exists\n" +
				"only on another node is refused rather than guessed — every herdr has a pane 1.",
			Examples: []string{"hap rename %12 vivid-falcon", "hap rename --node laptop 1 reviewer"},
			Next: []Hint{
				{Cmd: "hap agents", Why: "confirm the new name"},
				{Cmd: "hap config task-source list", Why: "check which sources select this name"},
			},
			Handler: rename,
		},
		{
			Name:    "mode",
			Group:   groupOperate,
			Summary: "show or set an agent's permission mode (the shift+tab cycle)",
			Usage: []string{
				"hap mode <agent-name-or-pane-id>",
				"hap mode <agent-name-or-pane-id> <mode> [--yes]",
			},
			Flags: []FlagDoc{
				{Name: "--yes", Desc: "skip the confirmation prompt (required when not on a terminal)"},
			},
			Details: "With one argument it prints the mode alone, for scripts to capture:\n" +
				"  claude: manual | acceptEdits | plan | auto\n" +
				"  codex:  default | plan\n" +
				"  agy:    default | acceptEdits | auto | plan   (agy spells it accept-edits; both work)\n" +
				"With two it presses shift+tab until the agent's own pane reports the mode you\n" +
				"asked for — so it is idempotent: an agent already in that mode is left alone\n" +
				"and no keystroke is sent.\n\n" +
				"The mode is read from the indicator the agent paints in its composer footer;\n" +
				"neither herdr nor the agents report it any other way. That means hap refuses\n" +
				"rather than guesses: if an approval or form is covering the footer, both forms\n" +
				"fail with an explanation instead of pressing keys into a modal (inside one,\n" +
				"shift+tab means \"approve\", not \"change mode\").\n\n" +
				"Claude's launch-time bypass-permissions mode is reported but cannot be set —\n" +
				"the shift+tab cycle does not pass through it. agy's equivalent\n" +
				"(--dangerously-skip-permissions) paints no indicator at all, so such an agy\n" +
				"reports whatever its cycle shows, `default` at launch.",
			Examples: []string{
				"hap mode vivid-falcon",
				"hap mode vivid-falcon plan --yes",
				"test \"$(hap mode vivid-falcon)\" = plan || hap mode vivid-falcon plan --yes",
			},
			// SelfHints, not a static Next: the READ form must print the mode
			// and nothing else, or `$(hap mode reviewer)` captures the footer
			// too and every string comparison against it fails. The set form
			// prints its own footer instead.
			SelfHints: true,
			Handler:   mode,
		},
		{
			Name:    "disable",
			Group:   groupOperate,
			Summary: "stop autonomous actions for one agent (it still escalates)",
			Usage:   []string{"hap disable [--node <label|id>] <agent-name-or-pane-id>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "Per-agent switch. hap keeps watching and escalating, but never answers that\n" +
				"agent on its own. `hap pause` is the global equivalent.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) `--node` acts on an\n" +
				"agent on another machine: the request is queued and that machine's daemon runs\n" +
				"it, so it lands when that node next syncs. Without --node an agent that exists\n" +
				"only on another node is refused rather than guessed — every herdr has a pane 1.",
			Examples: []string{"hap disable vivid-falcon", "hap disable --node laptop reviewer"},
			Next: []Hint{
				{Cmd: "hap enable <agent>", Why: "re-enable autonomous actions"},
				{Cmd: "hap agents", Why: "confirm the automation column"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				return setAgentDisabled(ctx, app, out, args, true)
			},
		},
		{
			Name:    "enable",
			Group:   groupOperate,
			Summary: "re-enable autonomous actions for one agent",
			Usage:   []string{"hap enable [--node <label|id>] <agent-name-or-pane-id>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "Undoes `hap disable`. New agents are enabled by default.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) `--node` acts on an\n" +
				"agent on another machine: the request is queued and that machine's daemon runs\n" +
				"it, so it lands when that node next syncs. Without --node an agent that exists\n" +
				"only on another node is refused rather than guessed — every herdr has a pane 1.",
			Examples: []string{"hap enable vivid-falcon", "hap enable --node laptop reviewer"},
			Next: []Hint{
				{Cmd: "hap agents", Why: "confirm the automation column"},
				{Cmd: "hap status", Why: "check the global kill switch is not also on"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				return setAgentDisabled(ctx, app, out, args, false)
			},
		},
		{
			Name:    "snooze",
			Group:   groupOperate,
			Summary: "stop queue notices for one agent, keeping its prompts answered",
			Usage:   []string{"hap snooze [--node <label|id>] <agent-name-or-pane-id>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "For an agent whose work is finished. hap stops raising notices ABOUT ITS\n" +
				"QUEUE — no_task_source, task_source_exhausted, the hand-out proposal — and\n" +
				"stops offering it work from a task source. Everything about its SCREEN is\n" +
				"unchanged: its approvals and questions are still answered, and anything hap\n" +
				"cannot answer still reaches you.\n\n" +
				"That is the whole difference from `hap disable`, which stops hap acting on\n" +
				"the agent at all — use snooze when the agent is simply done, and disable\n" +
				"when you want hap's hands off it.\n\n" +
				"It lifts BY ITSELF the moment the agent works again, so a pane reused for\n" +
				"new work does not carry its last tenant's silence.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) `--node` acts on an\n" +
				"agent on another machine: the request is queued and that machine's daemon runs\n" +
				"it, so it lands when that node next syncs.",
			Examples: []string{"hap snooze vivid-falcon", "hap snooze --node laptop reviewer"},
			Next: []Hint{
				{Cmd: "hap unsnooze <agent>", Why: "start asking about its queue again"},
				{Cmd: "hap disable <agent>", Why: "stop hap acting on it at all, prompts included"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				return setAgentSnoozed(ctx, app, out, args, true)
			},
		},
		{
			Name:    "unsnooze",
			Group:   groupOperate,
			Summary: "resume queue notices for one agent",
			Usage:   []string{"hap unsnooze [--node <label|id>] <agent-name-or-pane-id>"},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "Undoes `hap snooze`. New agents are not snoozed, and a snooze lifts by\n" +
				"itself when the agent next works, so this is only needed to start asking\n" +
				"about a still-parked agent's queue again.",
			Examples: []string{"hap unsnooze vivid-falcon"},
			Next: []Hint{
				{Cmd: "hap agents", Why: "confirm the automation column"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				return setAgentSnoozed(ctx, app, out, args, false)
			},
		},
		{
			Name:    "whoami",
			Group:   groupOperate,
			Summary: "say which agent runs this command, or that you are the human operator",
			Usage:   []string{"hap whoami"},
			Details: "For an AGENT to learn its own hap name: the one `hap agents` lists, the operator\n" +
				"uses and other agents mention in chat, and the full name@machine that tells it from\n" +
				"an agent on another machine. In a shell with no agent in it, it answers\n" +
				"that you are the human operator. Either way it names the machine: database.node_label,\n" +
				"or the hostname when that is not set.\n\n" +
				"The answer comes from the herdr pane this command runs in, so what you type in an\n" +
				"agent's own pane is answered as that agent, and an agent running outside herdr has no\n" +
				"hap name and is answered as the operator. When hap cannot tell which agent a pane holds,\n" +
				"or has yet to list the one that has just started there, it fails and says so.",
			Examples: []string{"hap whoami"},
			Next: []Hint{
				{Cmd: "hap agents", Why: "every agent, by the same names"},
				{Cmd: "hap rename <agent> <new-name>", Why: "give an agent another name"},
			},
			Handler: whoami,
		},
		{
			Name:    "wait",
			Group:   groupOperate,
			Summary: "declare that an agent is deliberately busy until a deadline",
			Usage: []string{
				"hap wait [--node <label|id>] [--agent <agent>] <duration> [--reason <text>]",
				"hap wait [--node <label|id>] [--agent <agent>] --clear",
			},
			Flags: []FlagDoc{
				{Name: "--agent <agent>", Desc: "declare for another agent; the default is the herdr pane this command runs in"},
				{Name: "--reason <text>", Desc: "what is being waited on — shown in `hap agents`, nothing branches on it"},
				{Name: "--clear", Desc: "end the wait now, for an agent that finished early"},
				{Name: "--node <label|id>", Desc: "act on an agent that lives on another machine sharing this store (see `hap status`)"},
			},
			Details: "For an AGENT to say it is busy on purpose. An agent on a fifteen-minute\n" +
				"cold build or a CI poll looks exactly like a wedged one — herdr reports\n" +
				"the same idle pane either way — so hap offered it more work and, after\n" +
				"enough unstarted hand-outs, escalated it as never having started work it\n" +
				"was doing all along.\n\n" +
				"While the wait stands, hap leaves the agent's QUEUE alone: no hand-outs,\n" +
				"no notices about it having nothing to do, and a task already handed to it\n" +
				"is not reclaimed. Everything about its SCREEN is unchanged — its\n" +
				"approvals and questions are still answered, and anything hap cannot\n" +
				"answer still reaches you.\n\n" +
				"It is BOUNDED, which is the difference from `hap snooze`: it lapses on\n" +
				"its own clock and hap starts asking again, so a wait that is wrong costs\n" +
				"one deadline rather than an operator noticing. It is deliberately NOT\n" +
				"lifted by the agent going back to working — an agent waiting on its own\n" +
				"shells flips idle/working every time one prints a line.\n\n" +
				"Run with no --agent it declares for the pane it runs in, which is what an\n" +
				"agent should do: the id comes from herdr's own environment, so an agent\n" +
				"cannot name a sibling by mistake.",
			Examples: []string{
				"hap wait 20m --reason \"cold cargo build\"",
				"hap wait 45m --reason \"waiting on CI for PR #530\"",
				"hap wait --clear",
				"hap wait --agent vivid-falcon 30m",
			},
			Next: []Hint{
				{Cmd: "hap agents", Why: "see which agents are waiting and until when"},
				{Cmd: "hap snooze <agent>", Why: "an agent is finished, not busy — quiet with no deadline"},
				{Cmd: "hap disable <agent>", Why: "stop hap acting on it at all, prompts included"},
			},
			Handler: declareWait,
		},
		{
			Name:    "escalations",
			Group:   groupOperate,
			Summary: "list what is waiting for an answer; prune old ones",
			Usage: []string{
				"hap escalations",
				"hap escalations prune [minutes] [--node <label|id>]",
				"hap escalations retry <audit-id>",
			},
			Flags: []FlagDoc{
				{Name: "--node <label|id>", Desc: "prune only one machine's escalations (prune only; see `hap status` for the nodes sharing this store)"},
			},
			Details: "Each row is: #id, time, situation type, reason, agent, LLM confidence,\n" +
				"the suggested answer, and the learned rule it matched (if any).\n" +
				"Answer a row with `confirm` (accept the suggestion), `resolve` (supply the right\n" +
				"answer), or `dismiss` (drop it). `prune` dismisses everything older than N minutes\n" +
				"(default 360); audit rows are kept and nothing is sent or learned.\n" +
				"Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) the list spans every\n" +
				"machine, and so does `prune` — it retires exactly what you are looking at.\n" +
				"Pass `--node` to prune one machine instead.\n" +
				"`retry` re-invokes the operator LLM on an escalation whose consult failed or\n" +
				"timed out (and re-runs a failed learn-from-correction). It queues the request:\n" +
				"the running daemon re-consults against the agent's LIVE pane, so the answer\n" +
				"reflects the screen now rather than the one that failed.",
			Next: []Hint{
				{Cmd: "hap confirm <id> --send", Why: "accept the suggestion and deliver it"},
				{Cmd: "hap resolve <id> --action TEXT --send", Why: "send the right answer instead"},
				{Cmd: "hap dismiss <id>", Why: "drop it; nothing sent or learned"},
			},
			Examples: []string{
				"hap escalations", "hap confirm 42 --send",
				"hap escalations prune 120", "hap escalations prune 120 --node laptop",
				"hap escalations retry 42",
			},
			SelfHints: true,
			Handler:   escalations,
		},
		{
			Name:    "confirm",
			Group:   groupOperate,
			Summary: "accept an escalation's suggested action (and optionally deliver it)",
			Usage:   []string{"hap confirm <audit-id> [--send]"},
			Flags: []FlagDoc{
				{Name: "--send", Desc: "also deliver the confirmed action to the agent's pane; without it the confirmation is only recorded (and learned)"},
			},
			Details: "The id is the #number from `hap escalations`. Confirming is a learning event:\n" +
				"after enough consecutive confirmations the rule graduates from shadow to\n" +
				"autonomous (see `hap config` learning.graduation_n).\n" +
				"When the suggestion is generated TASKS, confirm appends them to the agent's task\n" +
				"list; --send also hands the first one over. Confirming without --send is how you\n" +
				"accept work for a busy agent without interrupting it.",
			Examples: []string{"hap confirm 42", "hap confirm 42 --send"},
			// Carried for the --help page even though SelfHints suppresses the
			// runtime footer; the handler prints this same list when it really
			// confirmed something.
			Next: confirmNextSteps,
			// A [no_task_source] notice confirms NOTHING — it prints what to
			// configure and exits 0 — so the static footer would tell the
			// operator to go verify a recorded action and a graduated rule that
			// do not exist. Only the success path earns the footer.
			SelfHints: true,
			Handler:   confirm,
		},
		{
			Name:    "resolve",
			Aliases: []string{"correct"},
			Group:   groupOperate,
			Summary: "record the correct action for an escalation (post-hoc correction)",
			Usage:   []string{"hap resolve <audit-id> --action TEXT [--send]"},
			Flags: []FlagDoc{
				{Name: "--action", Arg: "TEXT", Desc: "the response the agent should have received; @noop means no reply was needed (nothing is ever sent for @noop)"},
				{Name: "--send", Desc: "also deliver the action to the agent's pane"},
			},
			Details: "Use this instead of `confirm` when the suggestion was wrong: the correction is\n" +
				"what hap learns for this situation. For a numbered menu pass the option's LABEL —\n" +
				"hap maps it to the digit the agent's TUI actually needs.",
			Examples: []string{
				"hap resolve 42 --action \"Yes, proceed\" --send",
				"hap resolve 42 --action @noop",
			},
			Next: []Hint{
				{Cmd: "hap escalations", Why: "see what is still pending"},
				{Cmd: "hap signatures show <prefix>", Why: "check what the rule now answers"},
			},
			Handler: resolve,
		},
		{
			Name:    "dismiss",
			Group:   groupOperate,
			Summary: "drop pending escalation(s) without responding",
			Usage:   []string{"hap dismiss <audit-id> [<audit-id>...]"},
			Details: "Nothing is sent and nothing is learned; the audit row is kept as dismissed.\n" +
				"To clear a backlog by age use `hap escalations prune [minutes]`.",
			Examples: []string{"hap dismiss 42", "hap dismiss 42 43 44"},
			Next: []Hint{
				{Cmd: "hap escalations", Why: "see what is still pending"},
				{Cmd: "hap escalations prune 120", Why: "drop everything older than 2 hours"},
			},
			Handler: dismiss,
		},
		{
			Name:    "nodes",
			Group:   groupData,
			Summary: "list the other machines sharing the store; prune the ones offline too long",
			Usage: []string{
				"hap nodes",
				"hap nodes prune [--older-than 7d] [--node <label|id>] [--yes]",
			},
			Flags: []FlagDoc{
				{Name: "--older-than", Arg: "AGE", Default: "7d", Desc: "prune only nodes unheard for longer than this: whole days (7d) or a duration (36h)"},
				{Name: "--node", Arg: "<label|id>", Desc: "prune only this node (it must still be offline longer than --older-than)"},
				{Name: "--yes", Desc: "actually delete; without it `prune` only lists what would go"},
				{Name: "--dry-run", Desc: "list what would go and change nothing, even with --yes"},
			},
			Details: "Under a shared database (`[database] engine = \"turso\"` or `\"libsql\"`) every\n" +
				"machine's daemon registers itself and publishes its agents. A machine that is\n" +
				"switched off or rebuilt leaves those rows behind, frozen: `hap agents` keeps\n" +
				"listing them as stale, and the TUI hides them once their node has been silent\n" +
				"for 24 hours. `hap nodes` lists every other node with when it last reported.\n\n" +
				"`prune` removes the agent data of nodes unheard for longer than --older-than\n" +
				"(default 7 days): their roster, agent names, herdr locations, rate and retry\n" +
				"state and the node row, and dismisses their pending escalations. It is a\n" +
				"shared-database write — every machine stops seeing those rows. Kept: the audit\n" +
				"history, learned rules, task lists, and the names of agents you DISABLED (a node\n" +
				"that comes back reuses its pane ids, and must not get those agents back with\n" +
				"automation on). The node's age is checked again at the moment of the delete,\n" +
				"so a node that reported in the meantime is skipped.\n\n" +
				"A pruned node that comes back simply re-registers. Its agents get fresh names,\n" +
				"so task sources that select them by name need `hap rename` again.\n" +
				"Without --yes nothing is changed: the command lists the candidates.",
			Examples: []string{
				"hap nodes", "hap nodes prune", "hap nodes prune --older-than 30d --yes",
				"hap nodes prune --node old-laptop --older-than 2d --yes",
			},
			SelfHints: true,
			Handler:   nodes,
		},
		{
			Name:    "gc",
			Group:   groupData,
			Summary: "reclaim disk from hap's own logs and audit history",
			Usage:   []string{"hap gc [--days N] [--dry-run]"},
			Flags: []FlagDoc{
				{Name: "--days", Arg: "N", Default: "config", Desc: "blank pane excerpts older than N days; 0 blanks them all"},
				{Name: "--dry-run", Desc: "report what would be reclaimed, change nothing"},
			},
			Details: "Blanks the captured pane excerpt on aged audit rows — the rows themselves,\n" +
				"with their action, rationale and status, are KEPT, so `hap audit` history stays\n" +
				"complete. The excerpt is the bulk of the database (~3.8 KiB of a 5.0 KiB row).\n\n" +
				"Rows the daemon may still read are never touched: pending escalations at any\n" +
				"age, rows with an unprocessed LLM retry, and recently answered asks. That is a\n" +
				"safety rule, not a nicety — auto-accept reads a pending escalation's excerpt as\n" +
				"the proof that a menu was standing.\n\n" +
				"The daemon does this once a day on its own; run it by hand to reclaim now.\n" +
				"Its daily pass does MORE than this verb: it also deletes finished bookkeeping\n" +
				"rows and reclaims `database`-provider task lists nothing can reach any more\n" +
				"(`[logging] row_retention_days`). Neither runs here — this verb is the excerpt\n" +
				"half only. To remove one list now, use `hap task <agent> drop-list`.\n" +
				"Reclaiming rebuilds the database, which briefly takes a write lock — a running\n" +
				"daemon may retry an audit write while that happens. Nothing is lost; it is just\n" +
				"not instant on a large database.",
			Examples: []string{"hap gc --dry-run", "hap gc --days 7"},
			Next: []Hint{
				{Cmd: "hap status", Why: "see the state directory footprint"},
				{Cmd: "hap config set logging.audit_excerpt_retention_days N", Why: "change the retention window"},
			},
			Handler: gc,
		},
		{
			Name:    "audit",
			Group:   groupOperate,
			Summary: "show the audit log (every decision, auto or escalated)",
			Usage:   []string{"hap audit [--limit N]"},
			Flags: []FlagDoc{
				{Name: "--limit", Arg: "N", Default: "30", Desc: "number of records, newest first"},
			},
			Details: "Columns: #id, time, status, situation type, action, confidence, LLM score,\n" +
				"rule mode, rationale, agent, by, node. This is the record to read when something\n" +
				"was answered automatically and you want to know why. On a fleet, agent= reads\n" +
				"name@node for another machine's row — a herdr pane id repeats across machines,\n" +
				"so the name alone is not an identity.\n\n" +
				"by= names who settled the row from a front end: operator, or orchestrator for\n" +
				"the orchestrator agent (or a command run with HAP_ACTOR=orchestrator). by=-\n" +
				"names nobody — hap's own rows, LLM retries, and rows written before this was\n" +
				"recorded.",
			Examples: []string{"hap audit", "hap audit --limit 100"},
			Next: []Hint{
				{Cmd: "hap signatures show <prefix>", Why: "inspect the rule behind a row"},
				{Cmd: "hap resolve <id> --action TEXT", Why: "correct a decision after the fact"},
			},
			Handler: audit,
		},
		{
			Name:    "pause",
			Group:   groupOperate,
			Summary: "global kill switch: stop all autonomous actions",
			Usage:   []string{"hap pause [--node <label|id>]"},
			Details: "hap keeps watching and escalating but answers nothing on its own, for every\n" +
				"agent. Pause before asking a human a question you do not want hap to answer.\n" +
				"Under a shared database `--node` pauses ANOTHER machine's herd; it takes effect\n" +
				"when that machine next syncs (seconds).",
			Examples: []string{"hap pause", "hap pause --node laptop"},
			Next: []Hint{
				{Cmd: "hap resume", Why: "turn automation back on"},
				{Cmd: "hap status", Why: "confirm the paused state"},
				{Cmd: "hap kill-history", Why: "see who paused and when"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				nodeID, label, err := nodeFlag(ctx, app, args)
				if err != nil {
					return err
				}
				changed, err := app.PauseNode(ctx, nodeID)
				if err != nil {
					return err
				}
				if !changed {
					fmt.Fprintf(out, "automation already paused%s (kill switch active)\n", label)
					return nil
				}
				fmt.Fprintf(out, "automation paused%s (kill switch active)\n", label)
				return nil
			},
		},
		{
			Name:     "resume",
			Group:    groupOperate,
			Summary:  "lift the global kill switch",
			Usage:    []string{"hap resume [--node <label|id>]"},
			Details:  "Undoes `hap pause`. Per-agent `hap disable` switches stay as they are.",
			Examples: []string{"hap resume", "hap resume --node laptop"},
			Next: []Hint{
				{Cmd: "hap status", Why: "confirm automation is running"},
				{Cmd: "hap escalations", Why: "handle what queued up while paused"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
				nodeID, label, err := nodeFlag(ctx, app, args)
				if err != nil {
					return err
				}
				changed, err := app.ResumeNode(ctx, nodeID)
				if err != nil {
					return err
				}
				if !changed {
					fmt.Fprintf(out, "automation already resumed%s\n", label)
					return nil
				}
				fmt.Fprintf(out, "automation resumed%s\n", label)
				return nil
			},
		},
		{
			Name:    "kill-history",
			Group:   groupOperate,
			Summary: "automation history: pause/resume and full self-prompting toggles (who, when, scope)",
			Usage:   []string{"hap kill-history"},
			Details: "Useful when automation is off and nobody remembers why — the author column\n" +
				" names the process or operator that flipped the switch. Full self-prompting\n" +
				" toggles appear here too, as fsp_on/fsp_off rows scoped full_self_prompting.\n" +
				" Only toggles made through a hap surface are recorded; a hand-edited\n" +
				" config.toml is not.",
			Examples: []string{"hap kill-history"},
			Next: []Hint{
				{Cmd: "hap status", Why: "see the current state"},
				{Cmd: "hap resume", Why: "lift the kill switch"},
			},
			Handler: func(ctx context.Context, app *frontend.App, out io.Writer, _ []string) error {
				return killHistory(ctx, app, out)
			},
		},
		{
			Name:    "stream",
			Group:   groupOperate,
			Summary: "follow a live, resumable event stream (topic: orchestrator)",
			Usage:   []string{streamUsage},
			Details: "A stream prints one line per event until it is interrupted, for an agent to\n" +
				"watch (for instance with Claude's Monitor tool). The only topic today is\n" +
				"`orchestrator` — see `hap help stream orchestrator`.",
			Examples: []string{"hap stream orchestrator", "hap stream orchestrator --resume 1024"},
			Next: []Hint{
				{Cmd: "hap help stream orchestrator", Why: "the event catalogue and the resume rules"},
			},
			Handler: func(_ context.Context, _ *frontend.App, _ io.Writer, args []string) error {
				if len(args) > 0 {
					return fmt.Errorf("unknown stream %q (usage: %s)", args[0], streamUsage)
				}
				return fmt.Errorf("name a stream (usage: %s)", streamUsage)
			},
		},
		{
			Name:    "stream orchestrator",
			Hidden:  true,
			Group:   groupOperate,
			Summary: "every change an orchestrating agent reacts to, one line per event, resumable",
			Usage:   []string{streamUsage},
			Flags: []FlagDoc{
				{Name: "--resume", Arg: "N|last", Desc: "replay every event after N (the last seq you handled), or after the last one the orchestrator acknowledged, then keep following"},
				{Name: "--once", Desc: "wait for the first event, collect what follows within 2 seconds, print it and exit (exit code 3: stopped before an event; 1: the log could not be read, or was replaced)"},
				{Name: "--quiet", Desc: "leave out the opening `# hap stream … head=H` line; `# gap` and `# reset` are still printed"},
				{Name: "--kinds", Arg: "LIST", Desc: "print only these kinds, comma-separated: a kind, a family (`task.*`) or `*`; replaces the default filter"},
				{Name: "--include-self", Desc: "also print the events the orchestrator itself authored (suppressed by default)"},
			},
			Details: "Prints one line per event as it happens, and runs until interrupted:\n\n" +
				"  <seq> <time UTC> <kind> [key=value ...] by=<author>\n\n" +
				"The payload is ids only — fetch details with the hap CLI. Kinds:\n" +
				"  config.changed keys=…            task_source.added|removed|updated source=N\n" +
				"  task.created|updated|deleted|moved list=… [source=N] index=N [mark=…]\n" +
				"  tasklist.created|deleted list=db://…      escalation id=… agent=… type=…\n" +
				"  escalation.dismissed id=…        correction id=… escalation=… agent=… [send=…]\n" +
				"  correction.withdrawn id=… agent=… reason=…\n" +
				"  pause.on|off scope=…             fsp.on|off\n" +
				"  rule.streak|reset|deleted sig=…  daemon.started version=…\n" +
				"  agent.mode agent=… mode=… [promote=…]  (once per change; promote= names\n" +
				"  the most autonomous mode for an agent the daemon SAW in its restrictive one —\n" +
				"  claude manual, agy default — never plan, never a mode a hap command set;\n" +
				"  a line without promote= asks for nothing and is left out unless --kinds\n" +
				"  names agent.mode)\n\n" +
				"An escalation is announced once auto-accept has had its look at it and left it\n" +
				"for a human — up to a minute after it was raised under full self-prompting, or\n" +
				"once its threshold has passed under timed auto-accept — so the stream never\n" +
				"names a row the daemon is about to answer itself. A row auto-accept can never\n" +
				"take (no suggestion) is announced at the next sweep.\n\n" +
				"Sequence numbers only ever increase; they are not guaranteed consecutive.\n\n" +
				"The first line is `# hap stream orchestrator head=H floor=F` (--quiet leaves it\n" +
				"out, so starting a watch does not wake its reader). Without\n" +
				"--resume the stream starts at the head and replays nothing. With --resume N it\n" +
				"replays every event after N first. Events are kept for 7 days: a cursor older\n" +
				"than that prints `# gap missed=A..B` before replaying what is left, and a cursor\n" +
				"above the head (the log was reset) prints `# reset …` and follows from the head.\n\n" +
				"--resume last continues after the last event the ORCHESTRATOR acknowledged, for\n" +
				"a session that no longer knows its seq. Starting with --resume N acknowledges\n" +
				"everything up to N, and starting without --resume everything so far; an event\n" +
				"that was only printed is not acknowledged and is printed again. Only a run as\n" +
				"the orchestrator (its own pane, or HAP_ACTOR=orchestrator) moves that position.\n" +
				"With none recorded it prints `# reset resume=last …`, follows from the head and\n" +
				"records that.\n\n" +
				"--once is for a host that wakes its session when a background command exits. It\n" +
				"blocks until the first line, waits until nothing new has come for 2 seconds (15\n" +
				"at most), and ends with:\n\n" +
				"  # next resume=<seq> events_last_hour=<n> watch=monitor|background\n\n" +
				"resume= is where the next watch starts. watch= is given to the orchestrator:\n" +
				"`background` is this same command again, `monitor` a stream left open in the\n" +
				"host's Monitor tool, which is cheaper once --once has returned 3 times within 60\n" +
				"minutes. When a Monitor runs its whole time without a line, go back to --once.\n" +
				"Events the filter leaves out do not end --once and are not counted.\n\n" +
				"Do not pipe the stream through grep or awk: they hold lines back when their\n" +
				"output is not a terminal. hap writes each line at once; use --kinds.\n\n" +
				"The log is per machine: an action taken on another node of a shared fleet\n" +
				"appears in that machine's stream, and a hand edit to config.toml or to a task\n" +
				"file outside hap is not an event.\n\n" +
				"An orchestrating agent hap did not start itself should run its own hap\n" +
				"commands with HAP_ACTOR=orchestrator, so they read by=orchestrator here and in\n" +
				"`hap audit`, and get the orchestrator's screening and pause refusal.\n\n" +
				"Events by=orchestrator are NOT printed: they are the reader's own actions\n" +
				"coming back at it, and a stream exists to say what it has not seen yet. They\n" +
				"still consume their sequence numbers, so a --resume cursor never replays them\n" +
				"and a run of them is not a gap. Pass --include-self to see them anyway when\n" +
				"debugging what an emitter writes. Another node's orchestrator is not affected:\n" +
				"the log is per machine. Nothing at all is printed for them — not even a note\n" +
				"that some were left out — so your own work never wakes you.\n\n" +
				"There is no heartbeat, deliberately: most of these streams are idle most of\n" +
				"the time, and a keepalive on every quiet one buys nothing. So a reader whose\n" +
				"watch has a timeout cannot tell an expiry from a quiet herd — arm it with the\n" +
				"longest timeout available, expect it to end, and re-arm with --resume <last\n" +
				"seq you handled>. Nothing is lost while it is down; nothing is noticed either.",
			Examples: []string{
				"hap stream orchestrator", "hap stream orchestrator --resume 1024",
				"hap stream orchestrator --quiet --once --resume last",
				"hap stream orchestrator --kinds 'escalation,task.*'",
			},
			// Every line is for a machine to read; a footer on exit is noise.
			Bare:    true,
			Handler: streamOrchestrator,
		},
	}
	commandList = append(commandList, chatCommands()...)
	commandList = append(commandList, []Command{
		{
			Name:     "state-dir",
			Group:    groupOperate,
			Summary:  "print the state directory (DB, logs, socket, match index)",
			Usage:    []string{"hap state-dir"},
			Details:  "Bare output, for scripting. Works even when the store cannot be opened.\n`hap paths` prints the same information labeled, alongside the config path.",
			Examples: []string{"hap state-dir", "ls \"$(hap state-dir)\""},
			// Bare: the whole point is that `$(hap state-dir)` is the path and
			// nothing else, so this one prints no footer.
			Bare: true,
			Handler: func(_ context.Context, app *frontend.App, out io.Writer, _ []string) error {
				fmt.Fprintln(out, app.StateDir)
				return nil
			},
		},
		{
			Name:     "paths",
			Group:    groupOperate,
			Summary:  "print the resolved config and state paths",
			Usage:    []string{"hap paths"},
			Details:  "Pure diagnostics: resolves paths without creating directories or opening the\ndatabase, so it stays usable in exactly the broken states you run it to inspect.",
			Examples: []string{"hap paths"},
			Next: []Hint{
				{Cmd: "hap config show", Why: "see the effective configuration"},
				{Cmd: "hap status", Why: "check the daemon using those paths"},
			},
			Handler: func(_ context.Context, app *frontend.App, out io.Writer, _ []string) error {
				return paths(out, app)
			},
		},

		// --------------------------------------------------------------- Learning
		{
			Name:    "signatures",
			Aliases: []string{"sigs"},
			Group:   groupLearning,
			Summary: "inspect and manage learned rules",
			Usage: []string{
				"hap signatures [list] [--type T] [--mode M] [--agent-type A] [--min-conf C]",
				"hap signatures search <query> [--screen] [--semantic] [--limit N] [--min-score S] [filters]",
				"hap signatures show <sig-or-prefix>",
				"hap signatures delete <sig-or-prefix> [--yes]",
				"hap signatures reset <sig-or-prefix> [--yes]",
				"hap signatures confirm <sig-or-prefix> [--delta N]",
				"hap signatures reembed [--force]",
			},
			Flags: []FlagDoc{
				{Name: "--type", Arg: "T", Desc: "list/search filter: situation type (idle|approval|choice|error)"},
				{Name: "--mode", Arg: "M", Desc: "list/search filter: shadow (learning only) or autonomous (acts on its own)"},
				{Name: "--agent-type", Arg: "A", Desc: "list/search filter: agent type (claude, codex, …)"},
				{Name: "--min-conf", Arg: "C", Default: "0", Desc: "list/search filter: minimum live confidence (0-1)"},
				{Name: "--semantic", Desc: "search: rank rules by meaning (embeds the query with the model) instead of keyword substring"},
				{Name: "--screen", Desc: "search: match the captured pane (raw, unmasked) instead of the rule's masked salient — every term, anywhere"},
				{Name: "--limit", Arg: "N", Default: "20", Desc: "search --semantic/--screen: max matches to return"},
				{Name: "--min-score", Arg: "S", Default: "0.3", Desc: "search --semantic: minimum cosine score in (0,1]; 0 uses the default"},
				{Name: "--yes", Desc: "delete/reset: skip the interactive confirmation (required when stdin is not a terminal)"},
				{Name: "--delta", Arg: "N", Default: "1", Desc: "confirm: signed change to the confirmation streak (e.g. -1 to walk it back); a positive one also renews an aged rule's confidence"},
				{Name: "--force", Desc: "reembed: re-run even when no model drift is detected"},
			},
			Details: "A signature is one learned situation. `list` shows: short signature, situation,\n" +
				"agent type, mode, confirmation streak / graduation N, confidence, top action.\n" +
				"`search` finds rules by keyword (substring over the rule's fields and its salient\n" +
				"text); with `--semantic` it embeds the whole query and ranks rules by cosine\n" +
				"similarity (needs the embedding model).\n" +
				"\n" +
				"`--screen` searches the CAPTURED PANE instead. A rule's salient is masked before\n" +
				"it is stored — every literal path, version, hash and number is already `<path>`,\n" +
				"`<num>` or `<hash>` — so the command you remember typing is findable only here.\n" +
				"It matches EVERY term ANYWHERE in the screen, not the whole query as one\n" +
				"substring: a screen is thousands of runes with the words scattered across a\n" +
				"prompt, a menu and a footer. Quote a phrase to require it contiguous —\n" +
				"`--screen \"npm install\" force` is a phrase AND a term, while `--screen npm\n" +
				"install force` is three independent terms. Results carry a `match=` field with\n" +
				"the text around the first hit; `show` prints the whole screen. `--screen` cannot\n" +
				"be combined with `--semantic` (captured screens carry no embeddings), and the\n" +
				"count of screens searched is reported so an empty result tells you whether there\n" +
				"was anything to search. Note captured screens are stored UNMASKED and are never\n" +
				"pruned, so a secret that appeared on a pane stays searchable — as it already is\n" +
				"in `signatures show`.\n" +
				"\n" +
				"`show` adds the original pane excerpt and\n" +
				"recent decisions — pass any unique prefix. `delete` erases the rule and its\n" +
				"decisions (audit rows are kept). `reset` keeps the history but returns the rule to\n" +
				"shadow with a cleared streak and confidence, so it must re-earn graduation — prefer\n" +
				"it over delete when a rule started answering wrongly. `confirm` nudges the streak\n" +
				"by --delta instead: reaching graduation N graduates the rule when its confidence\n" +
				"also clears the threshold, and --delta -1 walks a graduated rule back one notch\n" +
				"(demoting it below N) while KEEPING its history — the graded alternative to reset.\n" +
				"\n" +
				"Rules AGE: confidence drains while no operator re-confirms a rule (see `hap config`\n" +
				"learning.confidence_decay_grace_days / confidence_decay_days), so an autonomous rule\n" +
				"eventually escalates again with its learned answer as the suggestion. Confirming\n" +
				"that escalation, or `confirm` here with a positive --delta, restores the score and\n" +
				"restarts the clock; --delta -1 never does. A rule left at 0 for\n" +
				"learning.stale_rule_removal_days is removed with its decisions. `show` prints an\n" +
				"`aging:` line saying where the rule stands and what happens to it next; in `list`,\n" +
				"conf=0.00 is a rule aged to zero and conf=- one that was never scored.\n" +
				"`reembed` re-computes stored embeddings after an embedding model change (via\n" +
				"the running daemon when there is one).",
			Examples: []string{
				"hap signatures list --mode autonomous",
				"hap signatures search \"approve the file write\" --semantic",
				"hap signatures search --screen \"npm install\" force",
				"hap signatures show a1b2c3",
				"hap signatures reset a1b2c3 --yes",
				"hap signatures confirm a1b2c3",
				"hap signatures confirm a1b2c3 --delta -1",
			},
			Next: []Hint{
				{Cmd: "hap signatures show <prefix>", Why: "the original situation and recent decisions"},
				{Cmd: "hap signatures reset <prefix> --yes", Why: "back to shadow; it must re-earn graduation"},
				{Cmd: "hap signatures confirm <prefix> --delta -1", Why: "walk the streak back one notch, history kept"},
				{Cmd: "hap escalations", Why: "confirming there is what teaches a rule"},
			},
			SelfHints: true,
			Handler:   signatures,
		},

		// -------------------------------------------------------------- Configure
		{
			Name:    "config",
			Group:   groupConfigure,
			Summary: "everything that writes config.toml — settings, safety rules, task sources",
			Usage: []string{
				"hap config [show]",
				"hap config fields",
				"hap config path",
				"hap config set <field> <value>",
				// Rendered from the registry, never spelled out: a fourth CLI
				// would otherwise leave the help naming three while the picker
				// offers four, and nothing would fail.
				"hap config set <command field> --preset <" + strings.Join(frontend.LLMPresetNames, "|") + ">",
				"hap config set-threshold <minimum|idle|approval|choice|error> <value>",
				"hap config env [list [<scope>]]",
				"hap config env set <scope> <NAME> [--value V]",
				"hap config env unset <scope> <NAME>",
				"hap config rules …          (hap help config rules)",
				"hap config task-source …    (hap help config task-source)",
				"hap config classifier …     (hap help config classifier)",
				"hap config capture-delay …  (hap help config capture-delay)",
			},
			Flags: []FlagDoc{
				{Name: "--value", Arg: "V", Desc: "config env set: the value; omit it and the value is read from stdin, which keeps a secret out of shell history and `ps`"},
				{Name: "--preset", Arg: "NAME", Desc: "config set: install a built-in recipe into an UNSET [llm] command field or full_self_prompting.orchestrator_agent_command. Not every CLI serves every field: task_generate_command / learn_from_user_command / reranking_command take claude, codex or agy; llm.command takes claude or codex (agy cannot be handed an MCP server on the command line); the orchestrator takes claude only (herdr starts it by agent kind). Refused once the field is configured. `config set llm --preset auto|claude|codex` fills every unset [llm] field at once; auto picks an installed, logged-in claude, else codex"},
			},
			Details: "Every command that writes config.toml lives here — nothing else in hap does,\n" +
				"so `hap config …` is the whole surface and the file never has to be opened by\n" +
				"hand. Each topic has its own guide: `hap help config rules`, and likewise for\n" +
				"task-source, classifier and capture-delay.\n" +
				"(`hap task` is deliberately NOT here: it edits the checklist items inside an\n" +
				"agent's markdown file, which is not configuration.)\n\n" +
				"`fields` lists every settable field with its current value — that is the\n" +
				"authoritative list of names for `set` (dotted, e.g. llm.timeout_seconds).\n" +
				"`set` writes config.toml and reloads the running daemon; no restart needed.\n" +
				"The four [llm] command fields ship as \"(disabled)\" and their argv is far too\n" +
				"long to retype, so `set <field> --preset claude` (or codex, or agy on the\n" +
				"three that support it) installs the built-in recipe for that CLI. It only\n" +
				"ever bootstraps a field nobody has configured: once one is set, tuning it is\n" +
				"a config.toml edit, and the same picker is on the TUI's Config tab (press e\n" +
				"on a \"(disabled)\" row); the picker offers only the CLIs that field has.\n" +
				"`set-threshold` is the shorthand for confidence_thresholds.*: how confident a\n" +
				"rule must be before hap answers that situation type on its own.\n" +
				"`path` prints the config file location, bare, for scripting.\n\n" +
				"`env` edits the inline environment handed to the LLM CLI, per scope: shared,\n" +
				"command, task_generate_command, learn_from_user_command. These hold API keys,\n" +
				"so no read path ever prints a VALUE — `env list` shows names only — and\n" +
				"`env set` reads the value from stdin unless you pass --value. For values you\n" +
				"would rather keep out of config.toml entirely, set an env file instead\n" +
				"(`hap config set llm.env_file <path>`).\n\n" +
				"The array sections of config.toml have their own topics, since one key=value\n" +
				"cannot address a list element: `rules` (never-auto patterns), `task-source`,\n" +
				"`classifier`, `capture-delay`.\n" +
				"Those four were top-level verbs (`hap config rules …`) before everything that writes\n" +
				"config.toml was gathered here. The old spellings still work and print a note\n" +
				"naming the new one.",
			Examples: []string{
				"hap config fields",
				"hap config set learning.graduation_n 3",
				"hap config set-threshold approval 0.80",
				"echo -n \"$ANTHROPIC_API_KEY\" | hap config env set command ANTHROPIC_API_KEY",
				"hap config rules list",
				"hap config task-source add --agent vivid-falcon",
			},
			Next: []Hint{
				{Cmd: "hap config fields", Why: "list every field and its current value"},
				{Cmd: "hap config show", Why: "see the effective configuration"},
				{Cmd: "hap status", Why: "confirm the daemon picked up the change"},
			},
			// `config path` prints a bare path for scripting, so the footers are
			// decided per subcommand inside the handler.
			SelfHints: true,
			Handler:   configCmd,
		},
		{
			Name:      "config rules",
			MovedFrom: []string{"rules"},
			Hidden:    true,
			Group:     groupConfigure,
			Summary:   "never-auto safety patterns (situations hap must never answer alone)",
			Usage: []string{
				"hap config rules [list]",
				"hap config rules add [--action] [--agent-type T[,T]] <regex>",
				"hap config rules remove <index>",
				"hap config rules remove-scoped <index>",
				"hap config rules remove-action <index>",
				"hap config rules disable-seed <id>",
				"hap config rules enable-seed <id>",
			},
			Flags: []FlagDoc{
				{Name: "--agent-type", Arg: "T", Desc: "add: limit the rule to these agent types (comma-separated, e.g. claude,codex) instead of every agent"},
				{Name: "--action", Desc: "add: match the ANSWER hap is about to send instead of the situation on screen"},
			},
			Details: "`list` prints the shipped seed rules first, each with a stable `seed <id>` (a\n" +
				"short hash of the pattern, strict or heuristic), then your operator patterns with\n" +
				"the index `remove` takes. A situation matching any rule is always escalated to a\n" +
				"human, whatever the learned confidence says — this is a safety control, not a\n" +
				"preference. Patterns are Go regular expressions matched against the situation's\n" +
				"content.\n\n" +
				"When a builtin seed rule is too aggressive for a repo (e.g. a heuristic firing on a\n" +
				"legitimate word like \"unrecoverable\"), take its `seed <id>` from `rules list` and\n" +
				"run `disable-seed <id>` to silence just that one rule while keeping the rest of the\n" +
				"safety net; `enable-seed <id>` restores it. The id is derived from the pattern, so\n" +
				"it names the same rule across upgrades (or is rejected if that pattern no longer\n" +
				"ships). Note a seed rule is a single regex: one heuristic can cover several\n" +
				"phrasings, so disabling it silences every phrase in that rule's pattern, not only\n" +
				"the word you saw. To drop every seed rule at once instead, set\n" +
				"safety.disable_never_auto_seed_patterns=true.\n\n" +
				"`add --agent-type` writes a SCOPED rule instead: the same safety meaning, but\n" +
				"limited to the named agent types, so a phrase that is only dangerous in one\n" +
				"agent's TUI does not force every other agent to ask. Scoped rules are listed\n" +
				"under \"operator scoped\" and have their own index space, which is why they are\n" +
				"dropped with `remove-scoped` rather than `remove`. A scoped rule that names an\n" +
				"agent type nothing reports is added with a note: it narrows a safety control, so\n" +
				"a typo there fails toward hap answering rather than asking.\n\n" +
				"`add --action` writes a rule of a different KIND: it is matched against the answer\n" +
				"hap is about to SEND, not against the screen it is answering. Use it for a menu\n" +
				"option that must never be chosen. Every rule above matches situation text, which\n" +
				"cannot express that: on a menu whose dangerous row is printed every time — agy's\n" +
				"\"(Persist to settings.json)\" is on every approval — a situation rule matches all\n" +
				"of them and the agent stops making progress. Action rules are listed under\n" +
				"\"operator action\" with their own index space, so they are dropped with\n" +
				"`remove-action`. --agent-type scopes them the same way, and is optional here.\n\n" +
				"hap also ships action rules for the scope-WIDENING options (\"and always allow\",\n" +
				"\"Persist to settings.json\"), which pre-authorise a whole command prefix so later\n" +
				"commands never raise a prompt at all. They are OFF unless you set\n" +
				"safety.enable_never_auto_action_seeds=true: refusing an option only escalates, it\n" +
				"does not pick a narrower one, so turning them on before hap prefers the narrowest\n" +
				"option would turn most approvals into escalations.\n" +
				"The pattern may start with a dash (`--force`, `-rf /`) and is taken literally.\n" +
				"`--agent-type` and `--action` are the only arguments read as flags, in either\n" +
				"position; to add either of those two words as the literal pattern, put it after\n" +
				"`--` (`hap config rules add --action -- --action`).",
			Examples: []string{
				"hap config rules list",
				"hap config rules add '(?i)force[- ]push'",
				"hap config rules add --action '(?i)always allow'",
				"hap config rules add --agent-type codex '(?i)apply patch'",
				"hap config rules remove 0",
				"hap config rules remove-scoped 0",
				"hap config rules disable-seed <id from rules list>",
			},
			Next: []Hint{
				{Cmd: "hap config rules list", Why: "every rule, with the index `remove` and the id `disable-seed` take"},
				{Cmd: "hap config rules add <regex>", Why: "force a situation to always ask a human"},
				{Cmd: "hap config rules disable-seed <id>", Why: "silence a builtin rule that keeps over-escalating"},
			},
			// list and add/remove want opposite follow-ups, so the handler picks.
			SelfHints: true,
			Handler:   rules,
		},
		{
			Name:      "config classifier",
			MovedFrom: []string{"classifier"},
			Hidden:    true,
			Group:     groupConfigure,
			Summary:   "operator rules deciding which situation a pane is showing",
			Usage: []string{
				"hap config classifier [list]",
				"hap config classifier add --situation S [--agent-type T] [--regex RE]... [--keyword KW]...",
				"hap config classifier remove <index>",
			},
			Flags: []FlagDoc{
				{Name: "--situation", Arg: "S", Desc: "what a match means: approval, choice, error or idle"},
				{Name: "--agent-type", Arg: "T", Default: "*", Desc: "agent type the rule applies to (\"*\" for any)"},
				{Name: "--regex", Arg: "RE", Desc: "Go regular expression matched against the pane; repeat the flag for several"},
				{Name: "--keyword", Arg: "KW", Desc: "literal phrase matched against the pane; repeat the flag for several"},
			},
			Details: "hap ships classifier rules for the agent TUIs it knows. Add your own when a\n" +
				"screen is being read as the wrong situation — or as none at all, which shows up\n" +
				"as `unclassifiable` escalations in `hap escalations`.\n" +
				"Operator rules are consulted BEFORE the shipped ones, in the order they were\n" +
				"added, so position is precedence and `remove` takes the index from `list`.\n" +
				"A rule needs at least one regex or keyword; approval and choice rules only fire\n" +
				"while herdr reports the agent blocked.\n" +
				"Repeat --regex/--keyword rather than comma-separating: a regex may contain a\n" +
				"comma.",
			Examples: []string{
				"hap config classifier list",
				"hap config classifier add --situation approval --agent-type claude --regex 'Do you want to proceed\\?'",
				"hap config classifier remove 0",
			},
			Next: []Hint{
				{Cmd: "hap config classifier list", Why: "every operator rule, with the index `remove` takes"},
				{Cmd: "hap capture <agent>", Why: "re-classify a live pane to see the rule work"},
			},
			SelfHints: true,
			Handler:   classifier,
		},
		{
			Name:      "config capture-delay",
			MovedFrom: []string{"capture-delay"},
			Hidden:    true,
			Group:     groupConfigure,
			Summary:   "how long to wait after a herdr event before reading the pane",
			Usage: []string{
				"hap config capture-delay [list]",
				"hap config capture-delay set <agent-type> <start-ms> <event-ms>",
				"hap config capture-delay remove <agent-type>",
			},
			Details: "An agent's TUI is still painting when herdr reports the event, so hap waits\n" +
				"before reading the pane — longer for an agent's FIRST event (start-ms, default\n" +
				"10000) than for later ones (event-ms, default 2000). Raise it when captures show\n" +
				"shell scrollback or a half-drawn screen; lower it to answer faster.\n" +
				"Rules are keyed by agent type, and \"*\" covers every type. Setting a type that\n" +
				"already has a rule overwrites it, because the daemon reads the FIRST matching\n" +
				"rule and a second one would never be reached. A 0 means \"use the built-in\n" +
				"default for that one\"; `list` prints the delays actually in force, defaults\n" +
				"resolved.",
			Examples: []string{
				"hap config capture-delay list",
				"hap config capture-delay set claude 12000 2500",
				"hap config capture-delay remove claude",
			},
			Next: []Hint{
				{Cmd: "hap config capture-delay list", Why: "the delays in force, defaults resolved"},
				{Cmd: "hap capture <agent>", Why: "capture a pane now and see what hap reads"},
			},
			SelfHints: true,
			Handler:   captureDelay,
		},
		{
			Name:      "config task-source",
			MovedFrom: []string{"task-source"},
			Hidden:    true,
			Group:     groupConfigure,
			Summary:   "declare which checklist file feeds which agent (the config, not the items)",
			Usage: []string{
				"hap config task-source [add] [--agent A] [--workspace W] [--template T] [--provider P] [--gist-id ID] [--auto-send-when-idle] [--enable-llm-review-before-auto-send] [--max-tasks N] [<checklist.md>]",
				"hap config task-source list",
				"hap config task-source provider",
				"hap config task-source set <index|agent> <path|agent|workspace|template|auto-send-when-idle|enable-llm-review-before-auto-send|max-tasks|provider|gist-id> <value>",
				"hap config task-source remove <index|agent>",
			},
			Flags: []FlagDoc{
				{Name: "--agent", Arg: "A", Desc: "agent short name, id, or type this source applies to"},
				{Name: "--workspace", Arg: "W", Desc: "workspace name this source applies to (\"*\" wildcards, e.g. \"codex-*\")"},
				{Name: "--template", Arg: "T", Desc: "next-task prompt template; placeholders {next_task_content} {task_list_path} {task_list_path_quoted} {task_source_index} {agent_name} {cwd}"},
				{Name: "--auto-send-when-idle", Desc: "also hand out tasks on the periodic idle poll, not only on a herdr attention event"},
				{Name: "--enable-llm-review-before-auto-send", Desc: "let the configured [llm].command revise the task list and pick the task, immediately before the daemon auto-sends one"},
				{Name: "--max-tasks", Arg: "N", Default: "config default", Desc: "cap on how many items this list may hold before task generation stops refilling it"},
				{Name: "--provider", Arg: "P", Default: "the [task_source_provider] default (database for a new install)", Desc: "where THIS source's list is stored: database | local_fs | github_gist; omit to inherit the default and keep inheriting it"},
				{Name: "--gist-id", Arg: "ID", Default: "the [task_source_provider.github_gist] default", Desc: "store this source's list in a specific gist instead of the default one (github_gist only)"},
			},
			Details: "Flags must come BEFORE the <checklist.md> path — Go's flag parsing stops at the\n" +
				"first positional argument, so a flag written after the path is silently ignored\n" +
				"(hap detects that case and refuses).\n" +
				"Where the list is STORED is set globally by [task_source_provider] (see\n" +
				"`hap config set task_source_provider.provider`); --provider overrides it for\n" +
				"this one source, so some agents can be local while others are in a gist. A\n" +
				"source that names no provider keeps INHERITING the default, so changing the\n" +
				"default moves it — hap never writes the inherited value into the source.\n" +
				"The <checklist.md> argument means different things per provider:\n" +
				"  database     a list NAME inside hap's database (the default). Give one and\n" +
				"               every agent this source matches shares that list; leave it out\n" +
				"               and each gets its own \"<agent-name>.md\". A filesystem path is\n" +
				"               REFUSED here — pass --provider local_fs for a file on disk.\n" +
				"  local_fs     a filesystem path. REQUIRED.\n" +
				"  github_gist  a file name INSIDE the gist. Give one and every agent this\n" +
				"               source matches shares that list; leave it out and each matched\n" +
				"               agent gets its own \"<agent-name>.md\", created on first hand-out.\n" +
				"`hap task <agent> …` works the same either way. `--path` on `hap task` always\n" +
				"reads a LOCAL file, so address a remote list by the agent's name.\n" +
				"`set` and `remove` take either the INDEX `list` prints (`0`, or the copy-pasteable\n" +
				"`#0`) or the AGENT NAME the source feeds — a name does not move when an earlier\n" +
				"source is removed and every later index shifts. A name matching no source, or\n" +
				"more than one, is refused with the indexes that disambiguate it; a\n" +
				"workspace-scoped source has no agent to be addressed by, so it takes an index.\n" +
				"`set` edits an existing source in place, and every field is editable:\n" +
				"  path | agent | workspace                     re-point it\n" +
				"  template                                     the outbound prompt (\"\" = default)\n" +
				"  auto-send-when-idle | enable-llm-review-before-auto-send | max-tasks\n" +
				"  provider | gist-id                           where the list is stored\n" +
				"(provider and gist-id each take \"inherit\" to go back to following the default.)\n" +
				"The three that re-point the source print what they changed FROM and warn: the\n" +
				"next hand-out then comes from a different list, or goes to a different agent.\n" +
				"Nothing is copied or removed either way. An empty agent or workspace matches\n" +
				"ANY of them — the widest re-point there is, so it is called out when you do it.\n" +
				"A relative path is resolved against YOUR shell's directory (the daemon runs\n" +
				"from the state dir); an empty path is refused under a local provider and means\n" +
				"\"one list per agent\" under a remote one. Changing the PROVIDER likewise does\n" +
				"not migrate the list: hap reads the new store from then on and leaves the old\n" +
				"copy where it is.\n" +
				"enable-llm-review-before-auto-send composes with auto-send-when-idle: the\n" +
				"hand-out decides THAT a task goes, the review decides which task and in what\n" +
				"shape. Immediately before the daemon sends, the LLM may mark, drop, rewrite,\n" +
				"reorder or split checklist items and then name the one to deliver.\n" +
				"The review never escalates: one that fails, or scores below\n" +
				"auto_act_confidence_threshold, sends the original task unchanged and leaves\n" +
				"the list byte-identical. Only sends the daemon initiates are reviewed — a task\n" +
				"you send by hand (`hap task <agent> send`) never is.\n" +
				"It defaults to OFF; `task-source list` always prints it. The former\n" +
				"`enable_llm_review` spelling still loads from config.toml (with a warning) and\n" +
				"is rewritten on the next save, but the CLI refuses it.\n" +
				"Use `hap task` to manage the ITEMS inside the file.",
			Examples: []string{
				"hap config task-source add --agent vivid-falcon --max-tasks 20",
				"hap config task-source add --agent vivid-falcon --provider local_fs ./docs/tasks.md",
				"hap config task-source list",
				"hap config task-source set 0 auto-send-when-idle true",
				"hap config task-source set 0 enable-llm-review-before-auto-send true",
				"hap config task-source set brave-otter agent swift-heron",
				"hap config task-source set brave-otter path ./docs/other-tasks.md",
				"hap config task-source set 0 template 'Do this next: {next_task_content}'",
			},
			// Next is still carried even though SelfHints suppresses the RUNTIME
			// footer: PrintHelp renders it for the `--help` page, which would
			// otherwise fall back to the generic "hap help" pointer.
			Next: []Hint{
				{Cmd: "hap config task-source list", Why: "every source, with the index or agent name `set` and `remove` take"},
				{Cmd: "hap task <agent> list", Why: "the items that source will hand out"},
			},
			// Every branch builds its own runtime footer: the listing publishes
			// a REAL reference (the only place one appears), and the empty
			// state points at `add` rather than at the listing it just came
			// from.
			SelfHints: true,
			Handler:   taskSource,
		},

		// ------------------------------------------------------------------ Tasks
		{
			Name:    "task",
			Group:   groupTasks,
			Summary: "manage the checklist items in an agent's task list (CRUD + send)",
			Usage: []string{
				"hap task [<agent> | <source-index> | --path <file>] list [--status all|pending|done]",
				"hap task [<agent> | <source-index> | --path <file>] get <n>",
				"hap task [<agent> | <source-index> | --path <file>] add <text>",
				"hap task [<agent> | <source-index> | --path <file>] start <n>",
				"hap task [<agent> | <source-index> | --path <file>] done <n>",
				"hap task [<agent> | <source-index> | --path <file>] undone <n>",
				"hap task [<agent> | <source-index> | --path <file>] update <n> <text>",
				"hap task [<agent> | <source-index> | --path <file>] remove <n>",
				"hap task [<agent> | <source-index> | --path <file>] move <n> <position|up|down>",
				"hap task <agent> send <n> [--yes]",
				"hap task [<agent> | <source-index> | --path <file>] drop-list [--yes]",
				"hap task --node <node> <agent> list|get|add|start|done|undone|update|remove|move|drop-list …",
			},
			Flags: []FlagDoc{
				{Name: "--path", Arg: "FILE", Desc: "operate on any checklist file directly, instead of resolving an agent's configured source"},
				{Name: "--node", Arg: "NODE", Desc: "operate on another machine's list kept in the shared hap database (a `database`-provider source); NODE is its label or node id, followed by the agent or list name"},
				{Name: "--status", Arg: "S", Default: "all", Desc: "list filter: all, pending, or done"},
				{Name: "--yes, -y", Desc: "send and drop-list: skip the y/N confirmation (required when stdin is not a terminal)"},
			},
			Details: "<n> is a task REFERENCE, not always a position: when the list numbers its own\n" +
				"tasks, use that id (e.g. `done 3.4`); '#3' always means the 3rd item in the file\n" +
				"(quote it — a bare #3 is a shell comment). Every mutating op reprints the list.\n" +
				"<source-index> is a task source's position from `hap config task-source list`\n" +
				"(e.g. `hap task 0 list`) — the selector that works under EVERY storage provider,\n" +
				"for a source an agent name cannot address (scoped by workspace or agent type,\n" +
				"or one agent matching several sources). An index is positional: removing a\n" +
				"source renumbers the ones after it, so prefer the agent name when it resolves.\n" +
				"A derived per-agent source (remote, no file name) is not index-addressable —\n" +
				"the index names the source, and each matched agent has its own list.\n" +
				"Aliases: ls, show, create, wip, check, uncheck/reopen, edit, rm/delete, mv/reorder.\n" +
				"Marks: [ ] pending, [-] in progress, [x] done.\n" +
				"`list` marks a task carrying nested sub-items with `(+N detail lines)`; `get`\n" +
				"prints them — they are folded into the prompt the agent receives.\n" +
				"`move` reorders one task: the SOURCE is a reference like any other op, but the\n" +
				"DESTINATION is always a position (or up/down for one step), since a task keeps\n" +
				"its own id when it moves. The whole subtree travels — the task's nested DETAIL\n" +
				"lines, its nested sub-TASKS, and their detail — so the destination names the\n" +
				"SIBLING to reorder past. A task can only be reordered among its siblings;\n" +
				"moving one under a different parent is re-parenting, not reordering, and is\n" +
				"refused.\n" +
				"`send` hands a pending item to a live, cleanly idle agent NOW and marks it [-];\n" +
				"idleness is re-checked at delivery, and a failed send returns the item to [ ].\n" +
				"The delivery itself is filed for THIS node's daemon, so `send` needs one running\n" +
				"and reaches only agents on this machine — `--node` does not extend it, because\n" +
				"`hap task` reads the list through this node's [[task_sources]]. Use the TUI's\n" +
				"Tasks tab, which renders fleet lists from the shared database, to send remotely.\n" +
				"Normally you do not need `send`: the daemon hands out the next task by itself.\n" +
				"`drop-list` deletes the WHOLE list, not a task — only one kept in the hap\n" +
				"database (a `database`-provider source); a file or a gist is yours to remove. It\n" +
				"is spelled out in full because `remove` is already the item-level delete. It\n" +
				"does not stop the list coming back: a source that still names it recreates it\n" +
				"empty on demand, so drop the source too (`hap config task-source remove`) when\n" +
				"that is what you meant. With `--node` it reaches another machine's list, which\n" +
				"needs a shared store — under the default engine each machine has its own\n" +
				"database file and another node's list is simply not there.",
			Examples: []string{
				"hap task vivid-falcon list",
				"hap task vivid-falcon list --status pending",
				"hap task vivid-falcon start 3.4",
				"hap task vivid-falcon done 3.4",
				"hap task 0 list",
				"hap task --path ./docs/tasks.md add \"write the migration test\"",
				"hap task vivid-falcon move 5 1",
				"hap task vivid-falcon move 3.4 up",
				"hap task vivid-falcon drop-list",
				"hap task --node build-box vivid-falcon drop-list --yes",
			},
			Next: []Hint{
				{Cmd: "hap task <agent> list", Why: "the items, with their numbers"},
				{Cmd: "hap config task-source list", Why: "which list an agent's tasks come from, and each source's index"},
				{Cmd: "hap agents", Why: "the agent names these commands take"},
			},
			SelfHints: true,
			Handler:   task,
		},

		// ------------------------------------------------------------------- Data
		{
			Name:    "migrate",
			Group:   groupData,
			Summary: "copy hap's data between the local sqlite database and a shared one (turso or libsql)",
			Usage: []string{"hap migrate --to sqlite", "hap migrate --to turso", "hap migrate --to libsql",
				"hap migrate --to sqlite --from libsql", "hap migrate --to sqlite --all-nodes"},
			Flags: []FlagDoc{
				{Name: "--to", Arg: "ENGINE", Desc: "required: `sqlite` copies the shared database into this machine's local file; `turso` or `libsql` copies the local file into that shared database"},
				{Name: "--from", Arg: "ENGINE", Desc: "with `--to sqlite`: which shared database to copy out of, `turso` or `libsql`. Defaults to the configured engine, else whichever one has a URL set"},
				{Name: "--all-nodes", Desc: "with `--to sqlite`: copy EVERY node's rows, not just this machine's. For consolidating a herd that is being retired — they arrive stamped as THIS machine's, so a herdr pane id that repeats on every machine collapses into one agent, and two machines' agent names collide (the second is dropped)"},
				{Name: "--force", Desc: "with `--to sqlite`: copy into a local file that already has history, duplicating it. Into a shared database, which never duplicates, it also puts back what was deleted there since the last copy — on every node, and no local backup undoes that"},
			},
			Details: "Switching `database.engine` does not move anything — it points hap at a different\n" +
				"database, and the old one's history stays where it is. This is how the data\n" +
				"follows, in either direction, so trying the shared database is reversible.\n\n" +
				"Stop the daemon first. Under a shared engine it holds the only handle to the database,\n" +
				"and under either engine a running daemon would be writing into a database being\n" +
				"copied; the command refuses rather than racing it, and names the pid to kill.\n\n" +
				"What comes over: learned signatures with their embeddings and snapshots, decisions,\n" +
				"the audit log, corrections, kill history, agent names and rate state, task handouts\n" +
				"and reservations. Ids are re-allocated by the destination and every cross reference\n" +
				"is remapped, so `hap audit` history and the learning floor survive the move.\n" +
				"Into a shared database a row's id comes from when it was written, so old history\n" +
				"stays older than what other machines did since, and a repeated copy adds only what is new.\n\n" +
				"What does not: in-flight rows — pending LLM requests and decisions, queued agent\n" +
				"actions, and the roster, which is republished within a minute. An answer decided\n" +
				"against a screen from before the switch is not one to deliver afterwards.\n\n" +
				"Scope: a shared database holds every node's rows and a local file belongs to one\n" +
				"machine, so `--to sqlite` takes THIS node's rows by default. Learned knowledge is\n" +
				"fleet-wide by design and always comes over whole, whatever the scope.\n\n" +
				"Copied rows are stamped as THIS machine's, which is what makes them visible to\n" +
				"this machine's commands afterwards. Under --all-nodes that also means the fleet\n" +
				"is flattened into one node: a herdr pane id repeats on every machine, so two\n" +
				"machines' agent `1` become one agent, and where their agent NAMES collide only\n" +
				"the first survives. Use it to consolidate a herd you are retiring, not to keep\n" +
				"several live machines' histories side by side.\n\n" +
				"The destination is copied aside first (`<database>.pre-migrate-<stamp>.bak`), and a\n" +
				"copy into a local file that already has history is refused unless you pass --force,\n" +
				"since it would duplicate it. Into a shared database, rows already there are\n" +
				"recognized by content and never duplicated.\n" +
				"With `--to turso` that backup is only this machine's local replica: the copy is\n" +
				"pushed to Turso Cloud and pulled by every node, so it cannot be\n" +
				"rolled back from it. With `--to libsql` there is no\n" +
				"backup: the rows go into this machine's replica and are uploaded in small batches\n" +
				"other nodes can write between. If that is cut short, run it again or start the daemon.\n" +
				"Both shared engines import the local database on their own the first time they start,\n" +
				"so this is for a machine that already has a history there. `--to sqlite` copies what\n" +
				"the libsql SERVER has — let a node that was offline sync first.\n\n" +
				"database.sync_paused is honoured for both engines. Under turso the pull before a\n" +
				"copy out and the push after a copy in are skipped (the schema check still pulls\n" +
				"once). Under libsql the server has to be read before anything is copied,\n" +
				"so the command REFUSES while paused, before contacting it.\n\n" +
				"Nothing switches engines: run `hap config set database.engine <engine>` and\n" +
				"`hap daemon --ensure` when the copy reports what you expected.",
			Examples: []string{"hap migrate --to sqlite", "hap config set database.engine sqlite", "hap daemon --ensure"},
			Next: []Hint{
				{Cmd: "hap config set database.engine sqlite", Why: "start using the database the data was copied into"},
				{Cmd: "hap daemon --ensure", Why: "bring the daemon up on the new engine"},
				{Cmd: "hap status", Why: "confirm it came up healthy"},
			},
		},
		{
			Name:    "clear-data",
			Group:   groupData,
			Summary: "erase learned history and audit data (config is kept)",
			Usage:   []string{"hap clear-data --yes"},
			Flags: []FlagDoc{
				{Name: "--yes", Desc: "required: this is permanent"},
			},
			Details: "Every learned signature, decision, and audit row goes. Config (config.toml),\n" +
				"task sources, and safety rules are untouched. To drop a single rule instead,\n" +
				"use `hap signatures delete <prefix>` — or `reset` to keep its history.",
			Examples: []string{"hap clear-data --yes"},
			Next: []Hint{
				{Cmd: "hap signatures list", Why: "confirm nothing is left"},
				{Cmd: "hap status", Why: "check the daemon is still healthy"},
			},
			Handler: clearData,
		},
	}...)

	commandIndex = make(map[string]*Command, len(commandList)*2)
	for i := range commandList {
		c := &commandList[i]
		commandIndex[c.Name] = c
		for _, a := range c.Aliases {
			commandIndex[a] = c
		}
		// A moved spelling resolves like any other key; Run tells it apart from
		// the canonical one to print the migration note.
		for _, a := range c.MovedFrom {
			commandIndex[a] = c
		}
	}
}

// MovedFromSpelling reports whether verb reached c through a former top-level
// spelling rather than its canonical name.
func MovedFromSpelling(c *Command, verb string) bool {
	if c == nil {
		return false
	}
	return slices.Contains(c.MovedFrom, verb)
}

// workflows are the multi-step recipes `hap help` prints after the command
// list: the sequences an operator (or an AI agent driving hap) actually needs,
// which no single command's help can show.
var workflows = []struct {
	Title string
	Steps []string
}{
	{
		Title: "Answer what is waiting",
		Steps: []string{
			"hap escalations                       # what needs a decision, with #ids",
			"hap confirm <id> --send               # the suggestion is right — accept and deliver it",
			"hap resolve <id> --action TEXT --send # it is wrong — send the right answer instead",
			"hap dismiss <id>                      # no answer needed",
		},
	},
	{
		Title: "Work an agent's task list",
		Steps: []string{
			"hap agents                            # find the agent's short name",
			"hap task <agent> list                 # the items, with their numbers",
			"hap task <agent> start <n>            # mark one in progress when you begin",
			"hap task <agent> done <n>             # mark it complete",
			"hap task <agent> add \"<text>\"         # queue more work",
		},
	},
	{
		Title: "Set up a task list for an agent",
		Steps: []string{
			"hap rename <pane-id> <name>           # give the agent a stable short name",
			"hap config task-source add --agent <name>   # add --provider local_fs ./docs/tasks.md for a file",
			"hap config task-source list           # confirm it, note the index",
			"hap task <name> list                  # the agent sees these items",
		},
	},
	{
		Title: "Review and correct what hap learned",
		Steps: []string{
			"hap signatures list --mode autonomous # rules acting without asking",
			"hap signatures show <prefix>          # the situation and its recent decisions",
			"hap signatures reset <prefix> --yes   # back to shadow; must re-earn graduation",
			"hap signatures confirm <prefix>       # +1 the streak and renew an aged rule (--delta -1 walks it back)",
			"hap signatures delete <prefix> --yes  # erase the rule entirely",
		},
	},
	{
		Title: "Something is stuck",
		Steps: []string{
			"hap status                            # daemon health, paused?, drift",
			"hap daemon --ensure                   # start/replace a stale or dead daemon",
			"hap capture <agent>                   # re-classify one agent's pane now",
			"hap audit --limit 20                  # what hap decided, and why",
		},
	},
	{
		Title: "Stop hap acting for a while",
		Steps: []string{
			"hap pause                             # global: stop answering, keep escalating",
			"hap disable <agent>                   # one agent only",
			"hap resume / hap enable <agent>       # turn it back on",
		},
	},
}

// Overview renders `hap help`: the grouped command list, the workflows, and the
// pointers an AI agent needs to go deeper.
func Overview(out io.Writer) {
	fmt.Fprintln(out, "hap (Herd Auto Prompter) — keep your Herdr agents unblocked, hands-free")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Usage: hap <command> [arguments]   —   full guide: hap help <command> (or <command> --help)")

	cmds := Commands()
	width := 0
	for _, c := range cmds {
		// Hidden entries are not printed, so their (longer, two-word) names
		// must not pad the column either.
		if c.Hidden {
			continue
		}
		if n := len(c.Name); n > width {
			width = n
		}
	}
	for _, g := range groupOrder {
		printed := false
		for i := range cmds {
			c := &cmds[i]
			if c.Group != g || c.Hidden {
				continue
			}
			if !printed {
				fmt.Fprintf(out, "\n%s:\n", g)
				printed = true
			}
			name := c.Name
			if len(c.Aliases) > 0 {
				name += " (" + strings.Join(c.Aliases, ", ") + ")"
			}
			fmt.Fprintf(out, "  %-*s  %s\n", width+10, name, c.Summary)
			// A parent's hidden topics are listed under it: they are the only
			// way to reach them, and leaving them out of `hap help` entirely
			// would make everything that writes config.toml undiscoverable.
			for j := range cmds {
				sub := &cmds[j]
				if !sub.Hidden || !strings.HasPrefix(sub.Name, c.Name+" ") {
					continue
				}
				fmt.Fprintf(out, "  %-*s  %s\n", width+10,
					"  "+strings.TrimPrefix(sub.Name, c.Name+" "), sub.Summary)
			}
		}
	}

	fmt.Fprintln(out, "\nCommon workflows:")
	for _, w := range workflows {
		fmt.Fprintf(out, "\n  %s\n", w.Title)
		for _, s := range w.Steps {
			fmt.Fprintf(out, "    %s\n", s)
		}
	}

	fmt.Fprintln(out, "\nNotes:")
	fmt.Fprintln(out, "  - Most commands end with a \"Next steps\" footer listing what to run next.")
	fmt.Fprintln(out, "    Suppress it with --no-hints, HAP_NO_HINTS=1, or permanently with")
	fmt.Fprintln(out, "    `hap config set cli.ai_agent_friendly_output false` (default true).")
	fmt.Fprintln(out, "  - Listings are tab-separated; ids shown as #N are passed without the #.")
	fmt.Fprintln(out, "  - `hap status` exits non-zero when the daemon is unhealthy.")
	fmt.Fprintln(out, "  - An orchestrating agent runs hap as HAP_ACTOR=orchestrator, so its decisions")
	fmt.Fprintln(out, "    are recorded as the orchestrator's, not the operator's.")

	PrintNextSteps(out, []Hint{
		{Cmd: "hap help <command>", Why: "full guide for one command, with every flag"},
		{Cmd: "hap status", Why: "is automation running, and is anything waiting?"},
		{Cmd: "hap escalations", Why: "the queue of decisions hap wants a human for"},
	})
}

// PrintHelp renders the detail page for one command.
func PrintHelp(out io.Writer, c *Command) {
	name := c.Name
	if len(c.Aliases) > 0 {
		name += " (alias: " + strings.Join(c.Aliases, ", ") + ")"
	}
	fmt.Fprintf(out, "hap %s — %s\n", name, c.Summary)

	if len(c.Usage) > 0 {
		fmt.Fprintln(out, "\nUsage:")
		for _, u := range c.Usage {
			fmt.Fprintf(out, "  %s\n", u)
		}
	}
	if len(c.Flags) > 0 {
		fmt.Fprintln(out, "\nFlags:")
		width := 0
		labels := make([]string, len(c.Flags))
		for i, f := range c.Flags {
			labels[i] = f.Name
			if f.Arg != "" {
				labels[i] += " " + f.Arg
			}
			if n := len(labels[i]); n > width {
				width = n
			}
		}
		for i, f := range c.Flags {
			desc := f.Desc
			if f.Default != "" {
				desc += fmt.Sprintf(" (default %s)", f.Default)
			}
			fmt.Fprintf(out, "  %-*s  %s\n", width, labels[i], desc)
		}
	}
	if c.Details != "" {
		fmt.Fprintln(out, "\nDetails:")
		for _, line := range strings.Split(strings.TrimRight(c.Details, "\n"), "\n") {
			fmt.Fprintf(out, "  %s\n", line)
		}
	}
	if len(c.Examples) > 0 {
		fmt.Fprintln(out, "\nExamples:")
		for _, e := range c.Examples {
			fmt.Fprintf(out, "  %s\n", e)
		}
	}
	next := c.Next
	if len(next) == 0 {
		next = []Hint{{Cmd: "hap help", Why: "every command, plus common workflows"}}
	}
	PrintNextSteps(out, next)
}

// valueFlagSet lists every flag that takes a SEPARATE value argument, derived
// from the registry so it cannot fall behind: a `--help` or `--no-hints` in one
// of those slots is that flag's value, not a request of ours (see wantsHelp).
// Both spellings Go's flag package accepts (`--x` and `-x`) are included.
func valueFlagSet() map[string]bool {
	valueFlagsOnce.Do(func() {
		valueFlags = map[string]bool{}
		for _, c := range Commands() {
			for _, f := range c.Flags {
				if f.Arg == "" {
					continue
				}
				for _, name := range FlagSpellings(f.Name) {
					valueFlags[name] = true
				}
			}
		}
	})
	return valueFlags
}

var (
	valueFlagsOnce sync.Once
	valueFlags     map[string]bool
)

// FlagSpellings expands a FlagDoc name into every spelling the parser accepts:
// documented aliases are comma-separated ("--yes, -y"), and Go's flag package
// accepts each of them with one dash or two.
func FlagSpellings(doc string) []string {
	var out []string
	for _, name := range strings.Split(doc, ",") {
		name = strings.TrimSpace(name)
		bare := strings.TrimLeft(name, "-")
		if bare == "" {
			continue
		}
		out = append(out, "--"+bare, "-"+bare)
	}
	return out
}

// WantsCommandHelp reports whether these arguments ask for a known command's
// guide. main uses it to answer `hap <command> --help` before opening the
// store — so help works even for the commands main dispatches itself (daemon,
// tui, mcp) and in states where the database cannot be opened.
func WantsCommandHelp(verb string, args []string) bool {
	if _, ok := Lookup(verb); !ok {
		return false
	}
	return wantsHelp(args)
}

// UnknownCommandError explains a mistyped verb, suggesting the closest known
// command when there is an obvious one.
func UnknownCommandError(verb string) error {
	if s := suggest(verb); s != "" {
		return fmt.Errorf("unknown command %q — did you mean %q? (run: hap help)", verb, s)
	}
	return fmt.Errorf("unknown command %q — run: hap help", verb)
}

// suggest finds a command whose name shares a prefix with, or contains, the
// mistyped verb. Deliberately simple: it only has to catch typos like "escalation"
// or "sig", never to guess.
func suggest(verb string) string {
	if verb == "" {
		return ""
	}
	var hits []string
	for _, c := range Commands() {
		// MovedFrom is matched too: a typo'd former spelling ("task-sources")
		// no longer resembles the canonical two-word name, so without it the
		// operator gets a bare unknown-command error for a verb that existed
		// last release. The SUGGESTION is always c.Name, so they are pointed at
		// the spelling to use now, not the one they half-remembered.
		names := append([]string{c.Name}, c.Aliases...)
		names = append(names, c.MovedFrom...)
		for _, n := range names {
			if strings.HasPrefix(n, verb) || strings.HasPrefix(verb, n) || strings.Contains(n, verb) {
				hits = append(hits, c.Name)
			}
		}
	}
	if len(hits) == 0 {
		return ""
	}
	sort.Strings(hits)
	return hits[0]
}

// nodeFlag parses an optional `--node <label|id>` for the verbs that take NO
// positional arguments (pause, resume), returning the node id ("" = this one)
// and a " on <label>" suffix for the confirmation line.
func nodeFlag(ctx context.Context, app *frontend.App, args []string) (nodeID, label string, err error) {
	rest, nodeID, label, err := splitNodeFlag(ctx, app, args)
	if err != nil {
		return "", "", err
	}
	if len(rest) > 0 {
		return "", "", fmt.Errorf("unexpected argument %q (usage: --node <label|id>)", rest[0])
	}
	return nodeID, label, nil
}

// splitNodeFlag is nodeFlag for the verbs that also take positional arguments
// (rename, enable, disable, capture): it lifts `--node` out and hands the rest
// back untouched, so each verb keeps its own arity check.
//
// The flag is what makes those verbs safe across machines at all. Without it a
// bare target is ambiguous by construction — an agent id is a herdr pane id and
// every machine has a pane "1" — which is why refuseRemoteTarget still refuses
// a bare target found only on another node rather than guessing.
func splitNodeFlag(ctx context.Context, app *frontend.App, args []string) (rest []string, nodeID, label string, err error) {
	ref := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--node":
			if i+1 >= len(args) {
				return nil, "", "", fmt.Errorf("--node requires a node (label or id)")
			}
			ref = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--node="):
			// An EMPTY value is the same operator mistake the bare `--node`
			// makes, and it must get the same answer. Falling through with
			// ref == "" reads as "the flag was absent", which is a silent
			// no-op for the verbs that then run locally — and, for a verb
			// whose unflagged form is WIDER than its flagged one (the fleet
			// prune), silently the broader action.
			ref = strings.TrimPrefix(args[i], "--node=")
			if ref == "" {
				return nil, "", "", fmt.Errorf("--node requires a node (label or id)")
			}
		default:
			rest = append(rest, args[i])
		}
	}
	if ref == "" {
		return rest, "", "", nil
	}
	nodeID, err = app.ResolveNode(ctx, ref)
	if err != nil {
		return nil, "", "", err
	}
	if nodeID == app.Store.NodeID() {
		return rest, "", "", nil
	}
	return rest, nodeID, " on node " + ref, nil
}
