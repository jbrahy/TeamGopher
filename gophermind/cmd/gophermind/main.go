// Command gophermind is a minimal agentic coding harness. Run it with no
// arguments for an interactive terminal session, or `run`/`ask` for one-shot
// use. It drives an OpenAI-compatible model through a read/search/edit/shell
// tool loop against the current repository.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
	"gophermind/gophermind-lib/abtest"
	"gophermind/gophermind-lib/agent"
	"gophermind/gophermind-lib/bundle"
	"gophermind/gophermind-lib/codeindex"
	"gophermind/gophermind-lib/config"
	"gophermind/gophermind-lib/doctor"
	"gophermind/gophermind-lib/embed"
	"gophermind/gophermind-lib/fewshot"
	"gophermind/gophermind-lib/freellm"
	"gophermind/gophermind-lib/intro"
	"gophermind/gophermind-lib/jobs"
	"gophermind/gophermind-lib/llm"
	"gophermind/gophermind-lib/mcp"
	"gophermind/gophermind-lib/mcpclient"
	"gophermind/gophermind-lib/persona"
	"gophermind/gophermind-lib/project"
	"gophermind/gophermind-lib/prompt"
	"gophermind/gophermind-lib/report"
	"gophermind/gophermind-lib/safety"
	"gophermind/gophermind-lib/schemas"
	"gophermind/gophermind-lib/serve"
	"gophermind/gophermind-lib/session"
	"gophermind/gophermind-lib/setup"
	"gophermind/gophermind-lib/skills"
	"gophermind/gophermind-lib/stream"
	"gophermind/gophermind-lib/telemetry"
	"gophermind/gophermind-lib/tools"
	"gophermind/gophermind-lib/trace"
	"gophermind/gophermind-lib/tui"
	"gophermind/gophermind-lib/tuning"
	"gophermind/gophermind-lib/ui"
	"gophermind/gophermind-lib/update"
	"gophermind/gophermind-lib/usagelog"
	"gophermind/gophermind-lib/version"
	"gophermind/gophermind-lib/watch"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	// One-time upgrade of the pre-config.json layout (an OS-config-dir .env plus
	// its sibling state files) into ~/.gophermind. It must run before Load, which
	// reads the config file. A failure here is reported but not fatal: the
	// session still works off the environment and flags.
	if moved, err := config.Migrate(); err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not migrate config:", err)
	} else if moved {
		if p, perr := config.ConfigFilePath(); perr == nil {
			fmt.Fprintf(os.Stderr, "✓ config moved to %s\n", p)
		}
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	profileFlag := flag.String("profile", cfg.Profile, "provider profile to select (e.g. local-llama, openai, anthropic-proxy)")
	flag.StringVar(profileFlag, "p", cfg.Profile, "alias for -profile")
	baseFlag := flag.String("base", cfg.BaseURL, "OpenAI-compatible endpoint base URL")
	rootFlag := flag.String("root", cfg.RootDir, "repository root directory")
	modelFlag := flag.String("model", cfg.Model, "model name (default: auto-discover from the endpoint)")
	modeFlag := flag.String("mode", cfg.ApprovalMode, "approval mode for mutating tools: auto|ask")
	maxFlag := flag.Int("max", cfg.MaxIter, "maximum loop iterations per turn")
	insecureFlag := flag.Bool("insecure", cfg.InsecureTLS, "skip TLS verification (self-signed internal endpoints)")
	clientCertFlag := flag.String("client-cert", cfg.ClientCertPath, "PEM client certificate for mutual TLS (requires -client-key); secure alternative to -insecure")
	clientKeyFlag := flag.String("client-key", cfg.ClientKeyPath, "PEM client private key for mutual TLS (requires -client-cert)")
	caCertFlag := flag.String("ca-cert", cfg.CACertPath, "PEM CA bundle to trust for the server (appended to system roots; keeps verification ON)")
	verboseFlag := flag.Bool("v", false, "verbose: stream assistant text and tool results")
	personaFlag := flag.String("persona", "", "task-tuned system-prompt preset: reviewer|architect|tester")
	thinkFlag := flag.String("think", "", "reasoning effort sent with each request: low|medium|high (empty = off)")
	speedFlag := flag.Bool("speed", false, "use the faster model (GOPHERMIND_SPEED_MODEL, or the first fallback) as primary")
	fortuneDefault := "on"
	if v := strings.TrimSpace(os.Getenv("GOPHERMIND_FORTUNE")); v != "" {
		fortuneDefault = v
	}
	fortuneFlag := flag.String("fortune", fortuneDefault, "startup fortune: on|off")
	noBannerFlag := flag.Bool("no-banner", false, "suppress the startup banner/splash (clean output in scripts/CI)")
	quietFlag := flag.Bool("quiet", false, "quiet: suppress the banner and non-essential stderr chatter")
	flag.BoolVar(quietFlag, "q", false, "alias for -quiet")
	versionFlag := flag.Bool("version", false, "print version and exit")
	printFlag := flag.Bool("print", false, "non-interactive print mode for external drivers (Claude-Code-compatible stream-json)")
	inputFmtFlag := flag.String("input-format", "text", "print mode input format: text|stream-json")
	outputFmtFlag := flag.String("output-format", "text", "print mode output format: text|stream-json")
	sessionIDFlag := flag.String("session-id", "", "print mode: pre-assign a session id (persisted for resume)")
	resumeFlag := flag.String("resume", "", "print mode: resume a saved session by id")
	appendSysFlag := flag.String("append-system-prompt", "", "print mode: append text to the system prompt")
	permModeFlag := flag.String("permission-mode", "", "print mode: auto (full access) | plan (read-only: denies edits/shell)")
	readOnlyFlag := flag.Bool("read-only", false, "deny all mutating tools (write/edit/shell/move/delete/mkdir/patch) in every mode")
	planFlag := flag.Bool("plan", false, "run/ask: emit a structured plan before executing")
	parallelFlag := flag.Bool("parallel", false, "run/ask: execute independent tool calls in a turn concurrently")
	verifyFlag := flag.Bool("verify", false, "run/ask: have a second (verifier) agent check the result and trigger one correction round if incomplete")
	fleetFlag := flag.Int("fleet", 1, "queue: run up to N tasks concurrently under the shared approval policy (fleet/overseer mode)")
	abFixturesFlag := flag.String("fixtures", "", "ab: JSONL fixtures file ({\"prompt\":..,\"expect\":..} per line)")
	abMinScoreFlag := flag.Float64("min-score", 0, "ab: fail (non-zero exit) if any variant scores below this fraction (0..1) — CI gate")
	abVariantsFlag := flag.String("variants", "", "ab: comma-separated prompt-template files to compare (default: the built-in template)")
	schemaFlag := flag.String("schema", "", "run/ask: force a JSON-schema-constrained response; a file path, or @name for a built-in (diff/review/plan)")
	dryRunFlag := flag.Bool("dry-run", false, "preview the mutating tool calls the agent would make without executing them")
	samplesFlag := flag.Int("samples", 1, "run/ask: sample the turn N times and majority-vote the answer (self-consistency)")
	reportFlag := flag.String("report", "", "run/ask: write a self-contained HTML report of the run to this file")
	debateFlag := flag.Bool("debate", false, "run/ask: produce two candidate answers and synthesize the better one (debate/consensus)")
	everyFlag := flag.Duration("every", 0, "run/ask: re-run the task on this interval (e.g. 30m) until interrupted — a built-in scheduler")
	watchFlag := flag.String("watch", "", "run/ask: re-run the task whenever this path (file/dir) changes")
	reflexionFlag := flag.Bool("reflexion", false, "run/ask: on failed verification, retry once with a structured lesson")
	promptTemplateFlag := flag.String("prompt-template", "", "use a custom structured prompt template (.md with frontmatter + XML sections) as the base system prompt")
	toolBudgetFlag := flag.Int("tool-budget", 0, "run/ask: max tool calls per turn (0 = default)")
	maxCostFlag := flag.Float64("max-cost", 0, "run/ask: abort when estimated cost (USD) exceeds this (0 = unlimited)")
	maxTokensFlag := flag.Int("max-tokens", 0, "run/ask: abort when total tokens exceed this (0 = unlimited)")
	maxDurationFlag := flag.Duration("max-duration", 0, "run/ask: abort when wall-clock exceeds this (e.g. 2m; 0 = unlimited)")
	transcriptFlag := flag.String("transcript", cfg.TranscriptPath, "write the full wire-level message history (JSONL) to this path at session end; MAY CONTAIN SENSITIVE PROMPTS/RESPONSES (file written 0600, no credentials included)")
	flag.Usage = usage
	flag.Parse()

	// Which flags the user set explicitly — these take precedence over a
	// profile's resolved values.
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// `--version` (and the `version` subcommand) print build metadata and exit 0.
	// The flag form keeps conformance probes (e.g. OpenCoven's `conjure test`,
	// which calls `--version`) happy.
	if *versionFlag {
		fmt.Println(version.String())
		return nil
	}

	// `index` regenerates INDEX.md from the AST alone. It is handled here,
	// before profile resolution and model discovery, because it needs no
	// endpoint — probing one would only add latency and a spurious
	// "model capabilities" line.
	if flag.Arg(0) == "index" {
		root := cfg.RootDir
		if *rootFlag != "" {
			root = *rootFlag
		}
		n, err := codeindex.BuildAndWrite(root)
		if err != nil {
			return fmt.Errorf("index: %w", err)
		}
		fmt.Printf("wrote %s (%d symbols)\n", codeindex.FileName, n)
		return nil
	}

	// `optimize [profile]` tunes .env for a named performance profile. Like
	// `index` it is handled before model discovery: the probe it needs is done
	// explicitly below, not as a startup side effect.
	if flag.Arg(0) == "optimize" {
		name := flag.Arg(1)
		if name == "" {
			name = "aggressive"
		}
		prof, ok := tuning.Lookup(name)
		if !ok {
			return fmt.Errorf("unknown profile %q; known profiles:\n%s", name, tuning.Describe())
		}
		root := cfg.RootDir
		if *rootFlag != "" {
			root = *rootFlag
		}
		envPath := filepath.Join(root, ".env")
		n, err := tuning.MergeIntoEnvFile(envPath, tuning.Settings(prof, tuning.DefaultProbe()))
		if err != nil {
			return fmt.Errorf("optimize: %w", err)
		}
		fmt.Printf("optimize: applied %q profile, %d setting(s) written to %s\n", prof.Name, n, envPath)
		if prof.AutoApprove {
			fmt.Println("warning: this profile sets GOPHERMIND_APPROVAL=auto — tools run with no gate")
		}
		return nil
	}

	// Select and resolve the profile first (flag > env). When a profile is
	// active it fills BaseURL/Model/APIKey/HTTPTimeout from per-profile env >
	// built-in defaults; an unknown name is a hard error.
	cfg.Profile = *profileFlag
	cfg.RootDir = *rootFlag
	cfg.ApprovalMode = *modeFlag
	cfg.MaxIter = *maxFlag
	cfg.InsecureTLS = *insecureFlag
	cfg.ClientCertPath = *clientCertFlag
	cfg.ClientKeyPath = *clientKeyFlag
	cfg.CACertPath = *caCertFlag
	cfg.TranscriptPath = *transcriptFlag
	cfg, err = cfg.ApplyProfile()
	if err != nil {
		return err
	}

	// Explicit endpoint flags override the profile's resolved values.
	//
	// KNOWN GAP (deferred, not fixed here): -base replaces BaseURL alone, so
	// cfg.ChatPath/cfg.ModelsPath from the profile survive unchanged. If the
	// profile's base URL needed a non-default ChatPath/ModelsPath (e.g. it
	// already ends in /v1) and -base points at a differently-shaped URL, the
	// carried-over path can be wrong for the new URL. There is no env var
	// pair that lets -base clear or override just the paths short of
	// GOPHERMIND_CHAT_PATH/GOPHERMIND_MODELS_PATH, which apply regardless of
	// -base. Fixing this needs its own task.
	if set["base"] {
		cfg.BaseURL = *baseFlag
	}
	if set["model"] {
		cfg.Model = *modelFlag
	}

	args := flag.Args()
	cmd := "chat"
	task := ""
	switch {
	case *printFlag:
		// In print mode the whole positional tail is the prompt, not a subcommand,
		// so it bypasses the chat/config/version/wizard paths entirely.
		cmd = "print"
		task = strings.TrimSpace(strings.Join(args, " "))
	case len(args) > 0:
		cmd = strings.ToLower(args[0])
		task = strings.TrimSpace(strings.Join(args[1:], " "))
	}

	// `gophermind version` prints build metadata and exits (needs no config).
	if cmd == "version" {
		fmt.Println(version.String())
		return nil
	}

	// `gophermind upgrade` self-updates from the latest GitHub release, verifying
	// the download's checksum before replacing the binary.
	if cmd == "upgrade" {
		latest, err := update.LatestFromGitHub("teamgopher/gophermind.com")
		if err != nil {
			return fmt.Errorf("check latest release: %w", err)
		}
		if notice, newer := update.Check(version.Version, func() (string, error) { return latest, nil }); !newer {
			fmt.Fprintf(os.Stderr, "already up to date (%s)\n", version.Version)
			return nil
		} else {
			fmt.Fprintln(os.Stderr, notice)
		}
		ver := strings.TrimPrefix(latest, "v")
		if err := update.PerformUpgrade("teamgopher/gophermind.com", "gophermind", ver, ""); err != nil {
			return fmt.Errorf("upgrade failed: %w", err)
		}
		fmt.Fprintf(os.Stderr, "✓ upgraded to %s\n", latest)
		return nil
	}

	// `gophermind sessions [list|show <id>|rm <id>]` manages the saved session
	// store and exits (needs no endpoint).
	if cmd == "sessions" {
		return runSessions(args[1:])
	}

	// `gophermind persona new <name>` scaffolds a custom persona template.
	if cmd == "persona" {
		if len(args) < 3 || strings.ToLower(args[1]) != "new" {
			return fmt.Errorf("usage: gophermind persona new <name>")
		}
		path, err := persona.Scaffold(cfg.RootDir, args[2])
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ created persona %q at %s — edit it, then run with --persona %s\n", args[2], path, args[2])
		return nil
	}

	// `gophermind prompts [list|show <name>|save <name> <file>]` manages the
	// repo-local named prompt registry (versioned; save backs up the prior copy).
	if cmd == "prompts" {
		sub := "list"
		if len(args) > 1 {
			sub = strings.ToLower(args[1])
		}
		switch sub {
		case "list":
			names, err := prompt.ListNamed(cfg.RootDir)
			if err != nil {
				return err
			}
			if len(names) == 0 {
				fmt.Fprintln(os.Stderr, "no saved prompts")
				return nil
			}
			for _, n := range names {
				fmt.Println(n)
			}
			return nil
		case "show":
			if len(args) < 3 {
				return fmt.Errorf("usage: gophermind prompts show <name>")
			}
			body, err := prompt.ShowNamed(cfg.RootDir, args[2])
			if err != nil {
				return err
			}
			fmt.Print(body)
			return nil
		case "save":
			if len(args) < 4 {
				return fmt.Errorf("usage: gophermind prompts save <name> <file>")
			}
			data, err := os.ReadFile(args[3])
			if err != nil {
				return err
			}
			if err := prompt.SaveNamed(cfg.RootDir, args[2], string(data)); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "✓ saved prompt %q\n", args[2])
			return nil
		default:
			return fmt.Errorf("usage: gophermind prompts [list|show <name>|save <name> <file>]")
		}
	}

	// `gophermind telemetry report` prints opt-in local usage counters.
	if cmd == "telemetry" {
		if len(args) < 2 || strings.ToLower(args[1]) != "report" {
			return fmt.Errorf("usage: gophermind telemetry report")
		}
		out, err := telemetry.Report(telemetryPath())
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	}

	// `gophermind usage report` summarizes recorded spend by day and model.
	if cmd == "usage" {
		if len(args) < 2 || strings.ToLower(args[1]) != "report" {
			return fmt.Errorf("usage: gophermind usage report")
		}
		lp := strings.TrimSpace(os.Getenv("GOPHERMIND_USAGE_LOG"))
		if lp == "" {
			return fmt.Errorf("set GOPHERMIND_USAGE_LOG to the usage log path first")
		}
		recs, err := usagelog.Load(lp)
		if err != nil {
			return err
		}
		fmt.Print(usagelog.Report(recs))
		return nil
	}

	// `gophermind commands [query]` fuzzy-searches available subcommands (the
	// palette's core, usable from the CLI).
	if cmd == "commands" {
		q := ""
		if len(args) > 1 {
			q = args[1]
		}
		for _, c := range ui.FuzzyFilter(q, completionSubcommands) {
			fmt.Println(c)
		}
		return nil
	}

	// `gophermind bundle [export <file>|import <file>]` shares the repo's
	// .gophermind config (policy/prompts/personas) as a versioned tar.gz.
	if cmd == "bundle" {
		if len(args) < 3 {
			return fmt.Errorf("usage: gophermind bundle [export <file>|import <file>]")
		}
		switch strings.ToLower(args[1]) {
		case "export":
			if err := bundle.Export(cfg.RootDir, args[2]); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "✓ exported config bundle to %s\n", args[2])
			return nil
		case "import":
			if err := bundle.Import(args[2], cfg.RootDir); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "✓ imported config bundle from %s\n", args[2])
			return nil
		default:
			return fmt.Errorf("usage: gophermind bundle [export <file>|import <file>]")
		}
	}

	// `gophermind plugins [list|install <source>]` manages out-of-process tool
	// plugins in .gophermind/plugins (the community tool marketplace).
	if cmd == "plugins" {
		dir := filepath.Join(cfg.RootDir, ".gophermind", "plugins")
		sub := "list"
		if len(args) > 1 {
			sub = strings.ToLower(args[1])
		}
		switch sub {
		case "list":
			plugins, err := tools.LoadPlugins(dir)
			if err != nil {
				return err
			}
			if len(plugins) == 0 {
				fmt.Fprintln(os.Stderr, "no plugins installed")
				return nil
			}
			for _, p := range plugins {
				fmt.Printf("%-20s %s\n", p.Name, p.Description)
			}
			return nil
		case "install":
			if len(args) < 3 {
				return fmt.Errorf("usage: gophermind plugins install <file-or-url>")
			}
			name, err := tools.InstallPlugin(dir, args[2])
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "✓ installed plugin %q\n", name)
			return nil
		default:
			return fmt.Errorf("usage: gophermind plugins [list|install <source>]")
		}
	}

	// `gophermind autocomplete [shell]` (alias: `completion`) prints a
	// shell-completion script. With no argument it detects the shell from
	// $SHELL, so the output can be redirected straight into an rc file.
	if cmd == "completion" || cmd == "autocomplete" {
		shell := ""
		if len(args) > 1 {
			shell = args[1]
		}
		if shell == "" {
			detected, err := detectShell()
			if err != nil {
				return err
			}
			shell = detected
		}
		script, err := generateCompletion(shell)
		if err != nil {
			return err
		}
		fmt.Print(script)
		return nil
	}

	// `gophermind status` prints a compact prompt line (model + branch) for
	// PS1/starship integration and exits.
	if cmd == "status" {
		fmt.Println(promptLine(cfg.Model, gitBranchOf(cfg.RootDir)))
		return nil
	}

	// `gophermind audit verify <file>` checks a tamper-evident audit log's chain.
	if cmd == "audit" {
		if len(args) < 3 || strings.ToLower(args[1]) != "verify" {
			return fmt.Errorf("usage: gophermind audit verify <file>")
		}
		// Verify signatures too when a signing key is configured.
		var vErr error
		if key := strings.TrimSpace(os.Getenv("GOPHERMIND_AUDIT_KEY")); key != "" {
			vErr = safety.VerifyAuditFileWithKey(args[2], []byte(key))
		} else {
			vErr = safety.VerifyAuditFile(args[2])
		}
		if vErr != nil {
			return fmt.Errorf("audit verification FAILED: %w", vErr)
		}
		fmt.Fprintln(os.Stderr, "✓ audit log intact")
		return nil
	}

	// `gophermind policy test <policy> <scenarios>` runs policy-as-code tests:
	// it asserts a policy's decisions against a JSON scenarios file.
	if cmd == "policy" {
		if len(args) < 4 || strings.ToLower(args[1]) != "test" {
			return fmt.Errorf("usage: gophermind policy test <policy-file> <scenarios-file>")
		}
		pol, err := safety.LoadPolicy(args[2])
		if err != nil {
			return err
		}
		scenarios, err := safety.LoadPolicyScenarios(args[3])
		if err != nil {
			return err
		}
		failed := 0
		for _, r := range safety.RunPolicyScenarios(pol, scenarios) {
			status := "PASS"
			if !r.Pass {
				status = "FAIL"
				failed++
			}
			fmt.Printf("%-4s  %-30s expect=%s got=%s\n", status, r.Name, r.Expect, r.Got)
		}
		if failed > 0 {
			return fmt.Errorf("%d policy scenario(s) failed", failed)
		}
		fmt.Fprintln(os.Stderr, "✓ all policy scenarios passed")
		return nil
	}

	// `gophermind config` always (re-)runs the setup wizard, pre-filled with the
	// current values, then saves and exits.
	if cmd == "config" {
		res, err := runSetupWizard(cfg)
		if err != nil {
			return err
		}
		p, err := config.ConfigFilePath()
		if err != nil {
			return err
		}
		if err := config.Save(p, res.Pairs()); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ saved to %s\n", p)
		return nil
	}

	// First-run setup: only for an interactive chat session with nothing yet
	// configured (no saved config, and no base URL from env/flag/profile). This
	// never fires for `run`/`ask`, piped input, or an already-configured user.
	_, baseEnvSet := os.LookupEnv("GOPHERMIND_BASE_URL")
	baseProvided := baseEnvSet || set["base"] || cfg.Profile != ""
	if cmd == "chat" && setup.NeedsSetup(baseProvided, config.GlobalConfigExists(), isatty()) {
		fmt.Fprintln(os.Stderr, "No config found — let's set you up. (re-run anytime with `gophermind config`)")
		res, err := runSetupWizard(cfg)
		if err != nil {
			return err
		}
		if p, perr := config.ConfigFilePath(); perr != nil {
			fmt.Fprintln(os.Stderr, "warning: could not resolve config path:", perr)
		} else if werr := config.Save(p, res.Pairs()); werr != nil {
			fmt.Fprintln(os.Stderr, "warning: could not save config:", werr)
		} else {
			fmt.Fprintf(os.Stderr, "✓ saved to %s\n", p)
		}
		// First-run welcome tour: a short guided intro after initial setup.
		if !*quietFlag {
			fmt.Fprintln(os.Stderr, welcomeTour())
		}
		// Apply the just-captured values to this session (the file is for next time).
		cfg.BaseURL = res.BaseURL
		cfg.ChatPath = res.ChatPath
		cfg.ModelsPath = res.ModelsPath
		if res.APIKey != "" {
			cfg.APIKey = res.APIKey
		}
		cfg.Model = res.Model
		cfg.ApprovalMode = res.ApprovalMode
		if res.MaxIter > 0 {
			cfg.MaxIter = res.MaxIter
		}
	}

	// `gophermind doctor` runs environment/config diagnostics and exits. It must
	// work even when the endpoint is unset or unreachable (that's what it checks),
	// so it runs before Validate and before the client is built.
	if cmd == "doctor" {
		params := doctor.Params{BaseURL: cfg.BaseURL, Model: cfg.Model, Root: cfg.RootDir}
		results := doctor.Checks(params)
		allOK := doctor.Report(os.Stdout, results)
		// `doctor fix` / `doctor --fix` attempts to auto-remediate failing checks.
		if !allOK && (hasArg(args[1:], "fix") || hasArg(args[1:], "--fix")) {
			fmt.Fprintln(os.Stdout, "\napplying fixes:")
			for _, f := range doctor.AutoFix(params, results) {
				mark := "✗"
				if f.Fixed {
					mark = "✓"
				}
				fmt.Fprintf(os.Stdout, "%s %-20s %s\n", mark, f.Name, f.Detail)
			}
			return nil
		}
		if !allOK {
			return fmt.Errorf("doctor: some checks failed (run `gophermind doctor fix` to auto-remediate)")
		}
		return nil
	}

	// `gophermind free ...` prints a vendored, embedded registry (or probes a
	// provider directly with its own short timeout). It must work with no
	// endpoint configured and no network to the configured endpoint, so it
	// runs before Validate and before the client is built.
	if cmd == "free" {
		os.Exit(runFree(args[1:], os.Stdout))
	}

	// `gophermind brief ...` (v2 brief loader, vault, tree tools) runs before
	// Validate for the same reason as `free`: it needs no configured endpoint.
	if cmd == "brief" {
		os.Exit(runBrief(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}

	// `gophermind project ...` plans and builds a v2 brief in one run. Like
	// `brief`, it needs no chat endpoint, so it runs before Validate.
	if cmd == "project" {
		os.Exit(runProject(args[1:], os.Stdin, os.Stdout, os.Stderr))
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	// NewWithTLS fails fast on bad cert/key/CA material so a misconfigured secure
	// deployment errors at startup rather than mid-request. The zero TLSOptions
	// (no cert/key/CA, insecure=false) reproduces the prior default transport.
	// LLMRequestTimeout bounds each completion attempt: GOPHERMIND_LLM_TIMEOUT
	// when set, else GOPHERMIND_HTTP_TIMEOUT_S. The startup calls below stay on
	// cfg.HTTPTimeout, so the two are tunable independently.
	client, err := llm.NewWithTLS(cfg.BaseURL, cfg.APIKey, cfg.Model, cfg.LLMRequestTimeout(), llm.TLSOptions{
		InsecureSkipVerify: cfg.InsecureTLS,
		ClientCertPath:     cfg.ClientCertPath,
		ClientKeyPath:      cfg.ClientKeyPath,
		CACertPath:         cfg.CACertPath,
	})
	if err != nil {
		return fmt.Errorf("TLS setup: %w", err)
	}
	client.ChatPath = cfg.ChatPath
	client.ModelsPath = cfg.ModelsPath
	client.SetStreamIdleTimeout(cfg.StreamIdleTimeout)
	client.Fallbacks = cfg.FallbackModels
	client.SetTemperature(cfg.Temperature)
	client.SetTopP(cfg.TopP)

	// --think: send a reasoning-effort hint with each request.
	if *thinkFlag != "" {
		switch *thinkFlag {
		case "low", "medium", "high":
			client.SetReasoningEffort(*thinkFlag)
		default:
			return fmt.Errorf("invalid -think %q: use low, medium, or high", *thinkFlag)
		}
	}

	// --speed: swap the primary model for a faster one (explicit GOPHERMIND_SPEED_MODEL,
	// else the first configured fallback). With neither available it is a no-op warning.
	if *speedFlag {
		speed := cfg.SpeedModel
		if speed == "" && len(cfg.FallbackModels) > 0 {
			speed = cfg.FallbackModels[0]
		}
		if speed == "" {
			fmt.Fprintln(os.Stderr, "warning: -speed set but no speed model configured (set GOPHERMIND_SPEED_MODEL or a fallback); ignoring")
		} else {
			cfg.Model = speed
			client.Model = speed
		}
	}
	client.Retry = llm.RetryPolicy{
		MaxAttempts: cfg.MaxAttempts,
		BaseDelay:   cfg.RetryBaseDelay,
		MaxDelay:    llm.DefaultRetryPolicy.MaxDelay,
	}
	if cfg.CacheEnabled {
		client.Cache = &llm.Cache{Dir: cfg.CacheDir, TTL: cfg.CacheTTL}
	}
	// Deterministic replay/record of LLM responses for hermetic testing:
	// GOPHERMIND_LLM_REPLAY serves from a cassette (offline); GOPHERMIND_LLM_RECORD
	// captures real interactions to one. Replay takes precedence.
	if p := strings.TrimSpace(os.Getenv("GOPHERMIND_LLM_REPLAY")); p != "" {
		if err := client.EnableReplay(p); err != nil {
			return fmt.Errorf("llm replay: %w", err)
		}
	} else if p := strings.TrimSpace(os.Getenv("GOPHERMIND_LLM_RECORD")); p != "" {
		client.EnableRecording(p)
	}
	// Optional HTTP request logging to stderr: GOPHERMIND_HTTP_LOG enables it;
	// GOPHERMIND_LOG_FORMAT=json emits machine-readable JSON lines (default text).
	if envTruthy("GOPHERMIND_HTTP_LOG") {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("GOPHERMIND_LOG_FORMAT")), "json") {
			client.Use(llm.JSONLoggingMiddleware(os.Stderr))
		} else {
			client.Use(llm.LoggingMiddleware(os.Stderr))
		}
	}
	// Slow-request tracing: log only round-trips slower than GOPHERMIND_SLOW_MS.
	if ms, err := strconv.Atoi(strings.TrimSpace(os.Getenv("GOPHERMIND_SLOW_MS"))); err == nil && ms > 0 {
		client.Use(llm.SlowRequestMiddleware(os.Stderr, time.Duration(ms)*time.Millisecond))
	}

	// Resolve the model. With none configured, auto-discover the first the
	// endpoint serves. With one configured, validate it against /v1/models so a
	// typo fails fast at startup — dumping the models the endpoint actually
	// offers — instead of surfacing as a cryptic error mid-request. The check is
	// best-effort: if /v1/models errors or lists nothing we cannot validate, so
	// we proceed and let the completion request surface any real error.
	//
	// startupTimeout bounds a total deadline for these one-shot startup calls to
	// cfg.HTTPTimeout (the same bound Client.Timeout used to enforce before it
	// was replaced by the streaming idle watchdog). GOPHERMIND_HTTP_TIMEOUT_S=0
	// is a valid override to disable it, so guard against a zero/immediate
	// deadline here and fall back to the config default.
	startupTimeout := cfg.HTTPTimeout
	if startupTimeout <= 0 {
		startupTimeout = 300 * time.Second
	}

	if cfg.Model == "" {
		discoverCtx, discoverCancel := context.WithTimeout(context.Background(), startupTimeout)
		discovered, err := client.DiscoverModel(discoverCtx)
		discoverCancel()
		if err != nil {
			return fmt.Errorf("no model set and discovery failed: %w (set -model or GOPHERMIND_MODEL)", err)
		}
		cfg.Model = discovered
		client.Model = discovered
	} else {
		listCtx, listCancel := context.WithTimeout(context.Background(), startupTimeout)
		models, err := client.ListModels(listCtx)
		listCancel()
		if err == nil && len(models) > 0 && !slices.Contains(models, cfg.Model) {
			return fmt.Errorf("model %q not found at %s\nmodels available at this endpoint:\n  %s\n(set -model or GOPHERMIND_MODEL to one of these)",
				cfg.Model, cfg.BaseURL, strings.Join(models, "\n  "))
		}
	}

	// Probe the model's capabilities (context window, max output, tool support)
	// so they are available to adapt truncation/iteration limits. This never
	// fails: it degrades to a built-in table and conservative defaults, and the
	// result is cached per endpoint+model on the client.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), startupTimeout)
	caps := client.ProbeCapabilities(probeCtx)
	probeCancel()
	if !*quietFlag {
		fmt.Fprintf(os.Stderr, "model capabilities: %s\n", caps)
	}

	// Shared session-wide budget for the network tools (0/0 = unlimited).
	netBudget := tools.NewNetBudget(cfg.NetMaxRequests, cfg.NetMaxBytes)

	// Embeddings provider (nil when unconfigured) — used by web_search reranking
	// and the semantic index/memory tools below.
	embedProvider := buildEmbedProvider(cfg)

	toolset := []tools.Tool{
		tools.ReadFileRange(cfg.RootDir),  // read_file + optional line ranges
		tools.ListFilesGlob(cfg.RootDir),  // list_files + include/exclude globs
		tools.SearchEnhanced(cfg.RootDir), // search + context/flags/paging
		tools.CodeIndex(cfg.RootDir),      // index: symbol lookup (where is X defined)
		tools.WriteFile(cfg.RootDir),
		tools.EditFileMulti(cfg.RootDir), // edit_file + replace_all
		tools.RunShellEnhanced(cfg.RootDir, cfg.CmdTimeout, tools.ShellLimits{
			CPUSeconds:  cfg.ShellCPUSeconds,
			MaxMemoryMB: cfg.ShellMaxMemMB,
			MaxProcs:    cfg.ShellMaxProcs,
		}), // run_shell + timeout/workdir/resource-limits
		tools.FileStat(cfg.RootDir),
		// humanize runs its own model call with the vendored humanizer skill
		// as its system prompt. It is a tool rather than an injected skill
		// so its ~7k tokens of guidance are paid when prose is actually
		// being rewritten, not on every coding turn.
		tools.Humanize(func(ctx context.Context, system, user string) (string, error) {
			msg, _, err := client.Complete(ctx, []llm.Message{
				{Role: "system", Content: system},
				{Role: "user", Content: user},
			}, nil)
			if err != nil {
				return "", err
			}
			return msg.Content, nil
		}),
		tools.MoveFile(cfg.RootDir),
		tools.DeleteFile(cfg.RootDir),
		tools.Mkdir(cfg.RootDir),
		tools.PatchApply(cfg.RootDir),
		tools.FetchURL(cfg.FetchAllowHosts, netBudget),                        // gated, egress-controlled URL fetch
		tools.HTTPRequest(cfg.FetchAllowHosts, netBudget),                     // gated HTTP API caller (methods/headers/body)
		tools.FindSymbol(cfg.RootDir),                                         // definition-aware symbol search
		tools.GitInfo(cfg.RootDir),                                            // read-only structured git (log/status/diff)
		tools.InspectData(cfg.RootDir),                                        // read-only CSV/JSON schema + preview
		tools.AnalyzeLog(cfg.RootDir),                                         // read-only log severity summary
		tools.CreateMigration(cfg.RootDir),                                    // gated: scaffold a timestamped SQL migration
		tools.Scratchpad(cfg.RootDir),                                         // durable cross-turn task notes
		tools.SetCSVCell(cfg.RootDir),                                         // gated: edit a single CSV cell
		tools.WriteXLSX(cfg.RootDir),                                          // gated: write a multi-sheet .xlsx workbook
		tools.WebSearch(braveEndpoint(cfg), cfg.BraveAPIKey, embedProvider),   // Brave web search (+ embedding rerank)
		tools.SQLQuery(cfg.RootDir),                                           // read-only SQLite queries
		tools.DBSchema(cfg.RootDir),                                           // read-only SQLite schema explorer (tables/cols/FKs)
		tools.DBExplain(cfg.RootDir),                                          // read-only EXPLAIN QUERY PLAN + full-scan warnings
		tools.Chart(),                                                         // render sparkline/bar chart from a numeric series
		tools.DataTransform(cfg.RootDir),                                      // read-only filter/group/aggregate over CSV/JSONL
		tools.LogMetrics(cfg.RootDir),                                         // read-only time-bucketed log counts (spikes)
		tools.SeedData(cfg.RootDir),                                           // generate INSERT seed data from a table schema
		tools.OpenAPIOps(cfg.RootDir),                                         // list operations from an OpenAPI 3 spec
		tools.DetectAnomalies(),                                               // flag statistical outliers in a numeric series
		tools.MigrationDryRun(cfg.RootDir),                                    // apply a migration to a throwaway db copy + schema diff
		tools.GitHubTool("https://api.github.com", secretEnv("GITHUB_TOKEN")), // read-only GitHub API
		tools.Notify(secretEnv("GOPHERMIND_NOTIFY_WEBHOOK")),                  // Slack/Discord notifier
		tools.DocsLookup(docsTemplate(), docsCacheDir(cfg.RootDir)),           // fetch+cache library docs
		tools.JiraTool(os.Getenv("GOPHERMIND_JIRA_URL"), os.Getenv("GOPHERMIND_JIRA_EMAIL"), secretEnv("GOPHERMIND_JIRA_TOKEN")), // read Jira issues
	}
	// Semantic index tools when embeddings are configured (nil provider = the
	// tools return a configuration hint instead of running).
	indexPath := filepath.Join(cfg.RootDir, ".gophermind", "index.json")
	memoryPath := filepath.Join(cfg.RootDir, ".gophermind", "memory.json")
	packsDir := filepath.Join(cfg.RootDir, ".gophermind", "packs")
	toolset = append(toolset,
		tools.EmbedIndex(cfg.RootDir, embedProvider, indexPath),                     // build a semantic index over the repo
		tools.SemanticSearch(cfg.RootDir, embedProvider, indexPath, packsDir),       // retrieve relevant chunks by meaning
		tools.RememberFact(embedProvider, memoryPath),                               // persist a fact to per-repo memory
		tools.RememberProfile(embedProvider, profileMemoryPath()),                   // persist a fact to global profile memory
		tools.InvalidateFact(embedProvider, memoryPath),                             // retire a per-repo fact that stopped being true
		tools.RecordEpisode(embedProvider, episodesPath(cfg.RootDir)),               // record task outcomes to episodic memory
		tools.ImportPack(cfg.RootDir, embedProvider, packsDir),                      // index a doc folder as a knowledge pack
		tools.RetrievalEval(cfg.RootDir, embedProvider, indexPath),                  // score index retrieval quality (hit@k)
		tools.HybridSearch(cfg.RootDir, embedProvider, indexPath),                   // BM25 + vector hybrid retrieval
		tools.MultiSQL(splitCSV(os.Getenv("GOPHERMIND_SQL_DSN_ALLOW"))),             // read-only Postgres/MySQL (DSN allowlist)
		tools.LSPDefinition(cfg.RootDir, splitCSV(os.Getenv("GOPHERMIND_LSP_CMD"))), // semantic go-to-definition via LSP
		tools.WASMTool(cfg.RootDir),                                                 // run sandboxed WASI community tools
		tools.ReadParquet(cfg.RootDir),                                              // read Parquet columnar data files
	)
	// Stores that GOPHERMIND_RAG / GOPHERMIND_MEMORY inject from, shared by the
	// one-shot run/ask arm and every serve turn.
	ragPaths := retrievalPaths{
		index:    indexPath,
		memory:   memoryPath,
		profile:  profileMemoryPath(),
		episodes: episodesPath(cfg.RootDir),
	}
	// Connect to configured MCP servers (config.json "mcpServers" and
	// .gophermind/*.mcp.json) and add their tools. This runs BEFORE the
	// --dry-run wrap so remote tools, which are gated, are previewed rather than
	// executed under --dry-run like any other mutating tool. A bad config is
	// fatal; an unreachable server is only a warning.
	mcpGlobalPath, _ := config.ConfigFilePath()
	mcpManager, err := mcpclient.Load(
		context.Background(),
		mcpGlobalPath,
		filepath.Join(cfg.RootDir, ".gophermind"),
		func(msg string) { fmt.Fprintln(os.Stderr, "warning:", msg) },
	)
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	defer mcpManager.Close()
	toolset = append(toolset, mcpManager.Tools()...)

	// --dry-run: wrap gated (mutating) tools so the agent previews the calls it
	// would make without executing any mutation.
	if *dryRunFlag {
		toolset = tools.WrapDryRun(toolset)
	}
	// Load out-of-process plugin tools from .gophermind/plugins/*.plugin.json.
	if plugins, err := tools.LoadPlugins(filepath.Join(cfg.RootDir, ".gophermind", "plugins")); err != nil {
		fmt.Fprintln(os.Stderr, "warning: plugin load:", err)
	} else {
		toolset = append(toolset, plugins...)
	}
	reg := tools.NewRegistry(toolset...)

	// A single shared stdin reader, used by both the REPL and approval prompts.
	stdin := bufio.NewReader(os.Stdin)
	approve := safety.ApprovalFunc(safety.Auto)
	if cfg.ApprovalMode == "ask" {
		approve = func(tool, argsJSON string) bool { return ui.Confirm(stdin, tool, argsJSON) }
	}
	if *readOnlyFlag {
		approve = safety.ReadMode() // deny every gated (mutating) tool
	} else if pol := loadRepoPolicy(cfg.RootDir); pol != nil {
		// A .gophermind/policy file layers per-tool approval on top of the base
		// decision: always/never resolve without prompting, ask defers to it.
		approve = safety.PolicyApproval(pol, approve)
		// RBAC: GOPHERMIND_ROLE restricts the agent to a role's allowed tool set
		// (least privilege). An unknown role fails CLOSED — the run is refused
		// rather than silently granted full access.
		if role := strings.TrimSpace(os.Getenv("GOPHERMIND_ROLE")); role != "" {
			allowed, known := safety.RoleTools(pol.Roles, role)
			if !known {
				return fmt.Errorf("GOPHERMIND_ROLE=%q is not defined in .gophermind/policy roles", role)
			}
			approve = safety.RoleGate(allowed, approve)
		}
	}
	// Opt-in judge model (GOPHERMIND_JUDGE): route gated approvals to a small
	// model against a spec; a judge outage defers to the base decision above.
	if !*readOnlyFlag && envTruthy("GOPHERMIND_JUDGE") {
		approve = safety.JudgeApproval(newJudge(client), approve)
	}
	// Approval timeout (GOPHERMIND_APPROVAL_TIMEOUT, e.g. 30s): auto-deny a gated
	// tool that isn't approved within the window, for safe unattended operation.
	if d := approvalTimeout(); d > 0 {
		approve = safety.ApprovalWithTimeout(approve, d)
	}

	// Resolve an optional persona preset and compose it with repo instructions
	// (CLAUDE.md/AGENTS.md) into the system-prompt suffix used by chat and run/ask.
	personaText := ""
	if *personaFlag != "" {
		p, ok := persona.Resolve(cfg.RootDir, *personaFlag)
		if !ok {
			return fmt.Errorf("unknown -persona %q: choose a built-in (%s) or a custom one in .gophermind/personas/", *personaFlag, strings.Join(persona.Names(), ", "))
		}
		personaText = p
	}
	// Opt-in dynamic context (GOPHERMIND_REPO_CONTEXT): inject a compact repo
	// orientation (git branch/status + top-level tree) so the model orients
	// without spending tool calls.
	repoContext := ""
	if envTruthy("GOPHERMIND_REPO_CONTEXT") {
		repoContext = project.RepoContext(cfg.RootDir)
	}
	// Base system prompt: the structured prompt system (default template, or a
	// custom --prompt-template). Project context is appended via systemSuffix, so
	// the base carries only the role/workflow/tools/safety/rules structure.
	var pb *prompt.Builder
	if *promptTemplateFlag != "" {
		pb, err = prompt.LoadBuilder(*promptTemplateFlag)
	} else {
		pb, err = prompt.NewBuilder()
	}
	if err != nil {
		return fmt.Errorf("prompt template: %w", err)
	}
	basePrompt := pb.Build()

	// Skills: repo-local packs are always on (committed to this project, the
	// same consent CLAUDE.md carries); anything fetched from a GitHub source
	// is injected only once switched on. A settings read failure falls back to
	// repo-local only, which is the safe direction: it can under-inject, never
	// over-inject something unreviewed.
	skillCfgDir, _ := config.Dir()
	skillSettings, skillErr := skills.LoadSettings(skillCfgDir + "/skills.json")
	if skillErr != nil && !*quietFlag {
		fmt.Fprintf(os.Stderr, "skills: %v (using repo-local packs only)\n", skillErr)
		skillSettings = skills.Settings{}
	}
	skillText := skills.Inject(cfg.RootDir, skillSettings, skills.CacheDir(skillCfgDir))

	systemSuffix := composeSystem(personaText, project.Instructions(cfg.RootDir), skillText, repoContext)
	// Answer-with-citations: when web search is available, require the final
	// answer to cite the source URLs it relied on (verifiable, traceable).
	if cfg.BraveAPIKey != "" {
		systemSuffix = composeSystem(systemSuffix, citationDirective())
	}
	// Prompt token-budget guardrail: keep injected context (persona + repo
	// instructions + repo map) under ~25% of the model's context window so the
	// task itself always has room. Skipped when the window is unknown.
	preCapLen := len(systemSuffix)
	budgetBytes := 0
	if caps.ContextWindow > 0 {
		budgetTokens := caps.ContextWindow / 4
		budgetBytes = budgetTokens * 4
		// GOPHERMIND_COMPRESS_CONTEXT keeps the most informative lines instead of
		// hard-truncating; otherwise cap by byte budget.
		if envTruthy("GOPHERMIND_COMPRESS_CONTEXT") {
			systemSuffix = project.CompressContext(systemSuffix, budgetTokens)
		} else {
			systemSuffix = project.CapContext(systemSuffix, budgetTokens)
		}
	}
	// Prompt linting: surface real truncation (content that didn't fit the
	// model's actual budget) or self-contradicting instructions so the user
	// can fix them (advisory only; suppressed by --quiet). Linting against
	// preCapLen/budgetBytes instead of a fixed constant means this only fires
	// when content genuinely got cut, not whenever a large model's headroom
	// happens to exceed some unrelated fixed threshold.
	if !*quietFlag {
		for _, w := range project.LintInstructionsBudget(systemSuffix, preCapLen, budgetBytes) {
			fmt.Fprintln(os.Stderr, "prompt lint:", w)
		}
	}

	// Resolve a session to resume in chat: an explicit --resume <id> (alias-aware),
	// or the `resume` subcommand's interactive picker. `resume` then behaves as chat.
	resumeID := ""
	if *resumeFlag != "" {
		resumeID = session.Resolve(*resumeFlag)
	}
	if cmd == "resume" {
		if !isatty() {
			return fmt.Errorf("`resume` needs a terminal; use --resume <id> with print mode instead")
		}
		picked, err := pickSession(stdin, os.Stderr)
		if err != nil {
			return err
		}
		resumeID = picked
		cmd = "chat"
	}

	// `gophermind phase ...` runs the PhaseFlow spec-driven workflow. State
	// commands (init/status/next) are served locally; a loop step (roadmap/plan/
	// execute/verify/milestone) produces a state-seeded prompt that is executed
	// through the standard agent path below by rewriting cmd to "run".
	if cmd == "phase" {
		handled, seeded, err := runPhase(cfg.RootDir, args[1:])
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
		task = seeded
		cmd = "run"
	}

	switch cmd {
	case "secaudit":
		// Security bug-hunt over a repo: static scan (+ optional model
		// verification) → SECURITY-AUDIT.md. Non-zero exit when findings meet
		// the --fail-on threshold, so it can gate CI.
		return runSecAudit(context.Background(), client, args[1:])
	case "prompt-tokens":
		// Report the per-section token cost of the built base system prompt.
		fmt.Print(pb.RenderAccounting())
		return nil
	case "mcp":
		// Expose gophermind's tools over the Model Context Protocol (stdio),
		// so any MCP client can discover and call them.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return mcp.Serve(ctx, mcp.NewServer(reg, "gophermind"), os.Stdin, os.Stdout)
	case "chat":
		if !isatty() {
			return fmt.Errorf("interactive session needs a terminal; use `run`/`ask` for non-interactive use")
		}
		// Opt-in update notice (GOPHERMIND_UPDATE_CHECK): nudge upgrades without
		// ever blocking startup — a failed/slow check is silent.
		if updateCheckEnabled() && !*quietFlag {
			if notice, ok := update.Check(version.Version, func() (string, error) {
				return update.LatestFromGitHub("teamgopher/gophermind.com")
			}); ok {
				fmt.Fprintln(os.Stderr, notice)
			}
		}
		// A short, skippable animated-gopher intro plays before the TUI on a
		// suitable terminal. It self-gates (truecolor, interactive, >=80x30) and
		// honors --quiet/--no-banner and GOPHERMIND_INTRO=off.
		if !*noBannerFlag && !*quietFlag {
			intro.Play()
		}
		return tui.Run(tui.Config{
			Client:           client,
			Registry:         reg,
			Model:            cfg.Model,
			Profile:          cfg.Profile,
			SpeedModel:       cfg.SpeedModel,
			Mode:             cfg.ApprovalMode,
			MaxIter:          cfg.MaxIter,
			InputPricePer1K:  cfg.InputPricePer1K,
			OutputPricePer1K: cfg.OutputPricePer1K,
			TranscriptPath:   cfg.TranscriptPath,
			SystemPrompt:     basePrompt,
			SystemSuffix:     systemSuffix,
			ResumeID:         resumeID,
			ReadOnly:         *readOnlyFlag,
			NoBanner:         *noBannerFlag || *quietFlag,
			NoFortune:        strings.EqualFold(*fortuneFlag, "off"),
			RedactTranscript: redactTranscriptEnabled(),
			AuditPath:        strings.TrimSpace(os.Getenv("GOPHERMIND_AUDIT_LOG")),
			AttentionFlashes: cfg.AttentionFlashes,
		})
	case "print":
		return runPrint(client, reg, cfg, printOptions{
			prompt: task, inputFmt: *inputFmtFlag, outputFmt: *outputFmtFlag,
			sessionID: *sessionIDFlag, resumeID: *resumeFlag,
			appendSys: *appendSysFlag, permMode: *permModeFlag, readOnly: *readOnlyFlag,
		})
	case "ab":
		if *abFixturesFlag == "" {
			return fmt.Errorf("ab requires --fixtures <file.jsonl>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return runAB(ctx, client, reg, cfg, basePrompt, *abVariantsFlag, *abFixturesFlag, *abMinScoreFlag)
	case "benchmark":
		// Run a standardized task set and report pass rate + wall time, to
		// compare a model/version over time (default set: docs/benchmarks/tasks.jsonl).
		fixturesFile := "docs/benchmarks/tasks.jsonl"
		if *abFixturesFlag != "" {
			fixturesFile = *abFixturesFlag
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return runBenchmark(ctx, client, reg, cfg, basePrompt, fixturesFile)
	case "serve":
		// Webhook mode: each POST /run spawns a fresh agent turn, isolated from
		// other requests. Blocks until the process is stopped.
		metrics := &serve.ServeMetrics{}
		// Which free provider, if any, this server's endpoint belongs to.
		// Empty means the user's own endpoint and nothing to meter.
		servedProfile := ""
		if c, ok := freellm.CompatForBaseURL(client.BaseURL); ok {
			servedProfile = c.Profile
		}
		run := func(ctx context.Context, t string) (string, error) {
			ag := agent.New(client, reg, cfg.MaxIter, approve, nil)
			ag.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
			ag.SetAuditLog(auditLog())
			ag.SetSystemPrompt(basePrompt)
			if systemSuffix != "" {
				ag.AppendSystemPrompt(systemSuffix)
			}
			// Per-turn retrieval; this agent is discarded after the turn.
			injectRetrieval(ctx, ag, embedProvider, ragPaths, t)
			answer, err := ag.Send(ctx, t)
			u := ag.Usage()
			metrics.PromptTokens.Add(int64(u.PromptTokens))
			metrics.CompletionTokens.Add(int64(u.CompletionTokens))
			_ = freellm.Record(servedProfile, client.Model, u.PromptTokens, u.CompletionTokens)
			return answer, err
		}
		// Streaming variant for /run/stream: emit assistant tokens as they arrive.
		stream := func(ctx context.Context, t string, emit func(string)) error {
			ag := agent.New(client, reg, cfg.MaxIter, approve, func(e agent.Event) {
				if e.Type == "token" {
					emit(e.Text)
				}
			})
			ag.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
			ag.SetAuditLog(auditLog())
			ag.SetSystemPrompt(basePrompt)
			if systemSuffix != "" {
				ag.AppendSystemPrompt(systemSuffix)
			}
			// Per-turn retrieval; this agent is discarded after the turn.
			injectRetrieval(ctx, ag, embedProvider, ragPaths, t)
			_, err := ag.Send(ctx, t)
			return err
		}
		// Remote tool-approval (GOPHERMIND_SERVE_APPROVAL=remote): session turns
		// pause on a gated tool call, ask the phone via an "approval-needed" SSE
		// frame, and resume on its decision (with timeout/disconnect -> deny). The
		// registry is shared across every turn so the approve route (registered in
		// Run) can resolve any turn's pending approval.
		approvals := serve.NewApprovalRegistry()
		remoteApproval := serve.ServeApprovalRemote()
		approvalWait := serve.ServeApprovalTimeout()
		// APNs push (S4): pings a backgrounded phone on approval-needed. Best-
		// effort - NewApprovalNotifier is a no-op whenever APNs is unconfigured
		// or the device store fails to load, so a push failure or
		// misconfiguration can never block or error a turn.
		devStore, devStoreErr := serve.NewDeviceStore()
		if devStoreErr != nil {
			fmt.Fprintf(os.Stderr, "gophermind: apns device store disabled: %v\n", devStoreErr)
			devStore = nil
		}
		notify := serve.NewApprovalNotifier(serve.NewAPNsPusher(serve.LoadAPNsConfig()), devStore)
		// Session-backed variant for /session/{id}/stream: resumes a persisted
		// conversation when one exists for id (else starts fresh with the usual
		// system prompt), forwards S1's typed SSE frames per agent.Event, then
		// saves the session — the runPrint load/save pattern (main.go:1224-1276)
		// applied per HTTP turn instead of once per process.
		sessionTurn := func(ctx context.Context, id, t string, emit func(event, data string) error) error {
			onEvent := func(e agent.Event) {
				event, data, ok := serve.SSEFramesForAgentEvent(e)
				if !ok {
					return
				}
				_ = emit(event, data)
			}
			turnApprove := approve
			if remoteApproval {
				// Wrap emit so an "approval-needed" frame also fires an APNs push
				// (goroutine, best-effort) to registered devices — never blocking or
				// erroring the gate itself.
				notifyingEmit := func(event, data string) error {
					if event == "approval-needed" {
						go serve.NotifyApprovalNeeded(notify, id, data)
					}
					return emit(event, data)
				}
				turnApprove = serve.RemoteApprovalGate(approvals, ctx, approvalWait, notifyingEmit, serve.NewApprovalID)
			}
			ag := agent.New(client, reg, cfg.MaxIter, turnApprove, onEvent)
			ag.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
			ag.SetAuditLog(auditLog())
			if session.Exists(id) {
				if err := session.Load(id, ag); err != nil {
					return err
				}
			} else {
				ag.SetSystemPrompt(serve.SystemPromptForMode(serve.ReadSessionMode(id), basePrompt, cfg.RootDir))
				if systemSuffix != "" {
					ag.AppendSystemPrompt(systemSuffix)
				}
			}
			if m := serve.ReadSessionModel(id); m != "" {
				ag.SetModel(m)
			}
			// Per-turn retrieval, keyed to this turn's text rather than the session's
			// first message, so later turns on a new topic are grounded too. The
			// prompt is restored before Save so the persisted session never
			// accumulates a copy of every turn's retrieved context.
			restore := injectRetrieval(ctx, ag, embedProvider, ragPaths, t)
			_, err := ag.Send(ctx, t)
			restore()
			// Meter the turn. Without this a served session spent free-tier
			// allowance that no counter ever saw, so the model picker's
			// remaining-usage figures stayed at full and cycle-on-capacity
			// could never fire.
			u := ag.Usage()
			_ = freellm.Record(servedProfile, ag.LLM().Model, u.PromptTokens, u.CompletionTokens)
			if serr := session.Save(id, ag); serr != nil && err == nil {
				err = serr
			}
			return err
		}
		// loadMessages backs GET /session/{id}/messages: it replays a saved
		// session into a fresh agent and re-exports its history as JSONL, so
		// the phone can render the transcript of a session it did not just
		// create in this process.
		loadMessages := func(id string) ([]json.RawMessage, bool, error) {
			if !session.Exists(id) {
				return nil, false, nil
			}
			ag := agent.New(client, reg, cfg.MaxIter, approve, nil)
			if err := session.Load(id, ag); err != nil {
				return nil, true, err
			}
			var buf bytes.Buffer
			if err := ag.ExportJSONL(&buf); err != nil {
				return nil, true, err
			}
			var out []json.RawMessage
			sc := bufio.NewScanner(&buf)
			sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
			for sc.Scan() {
				line := bytes.TrimSpace(sc.Bytes())
				if len(line) == 0 {
					continue
				}
				out = append(out, append(json.RawMessage(nil), line...))
			}
			return out, true, sc.Err()
		}
		// listModels backs GET /models: it proxies the configured endpoint's
		// model list with a bounded timeout so a slow/unreachable endpoint
		// can't hang the request indefinitely.
		listModels := func() ([]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return client.ListModels(ctx)
		}
		pipelineHub := serve.NewPipelineHub()
		mux, err := serve.NewMux(serve.Deps{
			Run: run, Stream: stream, Metrics: metrics,
			SessionTurn: sessionTurn, Approvals: approvals, Devices: devStore,
			SessionMessages: loadMessages, ListModels: listModels,
			// Pipeline piece 5: live dashboard + run summary at GET
			// /pipeline, backed by cfg.RootDir's .planning/assignments.json
			// - the same project state every other command reads.
			Pipeline: &serve.PipelineDeps{Root: cfg.RootDir, Hub: pipelineHub},
			Skills:   &serve.SkillsDeps{Root: cfg.RootDir, ConfigDir: skillCfgDir},
		}, serve.Options{})
		if err != nil {
			return err
		}
		addr := serve.Addr()
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "gophermind serving on %s (POST /run, /run/stream; /healthz /readyz)\n", addr)
		if sessionTurn != nil {
			remote := "local approval"
			if serve.ServeApprovalRemote() {
				remote = "remote approval"
			}
			apns := "APNs disabled"
			if devStore != nil && serve.APNsEnabled() {
				apns = "APNs configured"
			}
			fmt.Fprintf(os.Stderr, "  sessions: POST /session, POST /session/{id}/stream, POST /session/{id}/approve, POST /devices (%s, %s)\n", remote, apns)
		}
		// A signal context, not context.Background: serve.Serve's graceful
		// shutdown path is driven by cancellation, and passing a context
		// that never cancels made that path unreachable. Ctrl-C then killed
		// in-flight turns outright, losing whatever a session had not yet
		// saved. Every other long-running command here already does this.
		serveCtx, stopServe := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stopServe()
		// Feed the hub. A run executes in a different process (the TUI's
		// /project-execute, or `gophermind phase execute`), so nothing in it
		// can call this hub directly; watching the assignments file is the
		// only channel between them, and it is the same file /pipeline/state
		// serves. Without this the dashboard's event stream stayed silent
		// and the page showed whatever state existed when it loaded.
		serve.StartPipelineWatcher(serveCtx, cfg.RootDir, pipelineHub)
		return serve.Serve(serveCtx, ln, mux)
	case "queue":
		if task == "" {
			return fmt.Errorf("queue requires a file of tasks (one per line)")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return runQueue(ctx, client, reg, cfg, approve, basePrompt, systemSuffix, task, *verboseFlag, *fleetFlag)
	case "run", "ask":
		if task == "" {
			return fmt.Errorf("%s requires a task argument", cmd)
		}
		if cmd == "ask" {
			task = "Answer the following question about this repository without modifying any files:\n" + task
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		telemetry.New(telemetryPath(), envTruthy("GOPHERMIND_TELEMETRY")).Incr(cmd)
		// Cost-aware routing: pick the cheap or strong model for this task.
		if envTruthy("GOPHERMIND_AUTO_ROUTE") && cfg.SpeedModel != "" {
			if chosen := routeModel(task, cfg.SpeedModel, cfg.Model); chosen != client.Model {
				fmt.Fprintf(os.Stderr, "auto-route: using %s for this task\n", chosen)
				client.Model = chosen
			}
		}
		printer := ui.Printer{Verbose: *verboseFlag}
		ag := agent.New(client, reg, cfg.MaxIter, approve, printer.Event)
		ag.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
		ag.SetRedactTranscript(redactTranscriptEnabled())
		ag.SetAuditLog(auditLog())
		ag.SetAutoCheckpoint(envTruthy("GOPHERMIND_AUTO_CHECKPOINT"))
		ag.SetToolCritic(envTruthy("GOPHERMIND_TOOL_CRITIC"))
		ag.SetSystemPrompt(basePrompt)
		if systemSuffix != "" {
			ag.AppendSystemPrompt(systemSuffix)
		}
		// RAG + long-term memory injection: when GOPHERMIND_RAG / GOPHERMIND_MEMORY
		// are enabled and the stores exist, retrieve the most relevant chunks and
		// facts for the task so the model starts grounded (fewer tool round-trips).
		// This process exits after the turn, so there is nothing to restore.
		injectRetrieval(ctx, ag, embedProvider, ragPaths, task)
		// Few-shot example bank: when GOPHERMIND_EXAMPLES names a JSON bank, inject
		// the most task-relevant examples (top 3 by term overlap) into the prompt.
		if p := strings.TrimSpace(os.Getenv("GOPHERMIND_EXAMPLES")); p != "" {
			if bank, err := fewshot.Load(p); err == nil {
				if sel := fewshot.Format(fewshot.Select(bank, task, 3)); sel != "" {
					ag.AppendSystemPrompt(sel)
				}
			} else {
				fmt.Fprintln(os.Stderr, "warning: examples bank:", err)
			}
		}
		// Cost/time guardrails apply to the default Send strategy.
		if *maxCostFlag > 0 || *maxTokensFlag > 0 || *maxDurationFlag > 0 {
			ag = ag.WithGuardrails(agent.Guardrails{
				MaxCostUSD:  *maxCostFlag,
				MaxTokens:   *maxTokensFlag,
				MaxDuration: *maxDurationFlag,
			})
		}
		// --schema forces a single schema-constrained JSON response (bypasses the
		// tool loop and other strategies).
		if *schemaFlag != "" {
			schema, err := loadJSONSchema(*schemaFlag)
			if err != nil {
				return err
			}
			out, sErr := ag.StructuredOutput(ctx, task, schema)
			if sErr != nil {
				return sErr
			}
			fmt.Println(out)
			return nil
		}
		// Pick the turn strategy from flags (all share Send's signature).
		send := ag.Send
		switch {
		case *planFlag:
			send = ag.PlanThenExecute
		case *parallelFlag:
			send = ag.DispatchParallel
		case *toolBudgetFlag > 0:
			ag = ag.WithToolCallBudget(*toolBudgetFlag)
			send = ag.SendWithBudget
		}
		// --verify wraps the chosen strategy with a second-agent verification pass.
		if *verifyFlag {
			inner := send
			send = func(ctx context.Context, task string) (string, error) {
				return ag.VerifyResult(ctx, task, inner)
			}
		}
		// --debate produces two candidate answers and has the model synthesize
		// the better one (skipped when they already agree).
		if *debateFlag {
			send = ag.SendDebate
		}
		if *reflexionFlag {
			send = ag.SendWithReflexion
		}
		// --samples N runs the chosen strategy N times and majority-votes the
		// answer (self-consistency) for robustness on reasoning tasks.
		if *samplesFlag > 1 {
			inner := send
			send = func(ctx context.Context, task string) (string, error) {
				return ag.SelfConsistent(ctx, task, inner, *samplesFlag)
			}
		}
		// Optional tracing (GOPHERMIND_TRACE_FILE): emit a span for the turn.
		var endSpan func(map[string]string)
		if tf := strings.TrimSpace(os.Getenv("GOPHERMIND_TRACE_FILE")); tf != "" {
			if f, err := os.OpenFile(tf, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				defer f.Close()
				endSpan = trace.New(f).Start("turn")
			}
		}
		// --every turns the run into a recurring schedule: the task fires on the
		// interval until interrupted (a built-in cron for maintenance tasks).
		if *everyFlag > 0 {
			return runEvery(ctx, send, task, *everyFlag)
		}
		// --watch <path> fires the task whenever the watched path changes
		// (event-driven automation).
		if wp := strings.TrimSpace(*watchFlag); wp != "" {
			return runWatch(ctx, send, task, wp)
		}
		answer, sendErr := send(ctx, task)
		if endSpan != nil {
			endSpan(map[string]string{"model": client.Model, "cmd": cmd})
		}
		// Write the transcript even when the turn errored: a partial history is
		// still useful for debugging. The dump never includes credentials.
		if cfg.TranscriptPath != "" {
			if err := ag.WriteTranscript(cfg.TranscriptPath); err != nil {
				fmt.Fprintln(os.Stderr, "warning: transcript export failed:", err)
			}
		}
		// Persist usage for the cost dashboard when GOPHERMIND_USAGE_LOG is set.
		u := ag.Usage()
		freeCompat, isFree := freellm.CompatFor(cfg.Profile)
		if lp := strings.TrimSpace(os.Getenv("GOPHERMIND_USAGE_LOG")); lp != "" {
			rec := usagelog.Record{
				Time: time.Now(), Model: cfg.Model,
				PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, CostUSD: u.CostUSD,
			}
			if isFree {
				rec.Profile, rec.Provider = freeCompat.Profile, freeCompat.Upstream
			}
			_ = usagelog.Append(lp, rec)
			// Budget alert: warn when cumulative recorded spend exceeds a ceiling.
			if b, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("GOPHERMIND_BUDGET_USD")), 64); err == nil && b > 0 {
				if recs, err := usagelog.Load(lp); err == nil {
					if total := usagelog.TotalCost(recs); total >= b {
						fmt.Fprintf(os.Stderr, "⚠ budget alert: cumulative spend $%.4f has reached the $%.2f ceiling (GOPHERMIND_BUDGET_USD)\n", total, b)
					}
				}
			}
		}
		// The free-usage odometer counts unconditionally: unlike the cost log
		// it needs no opt-in env var. Failure to record is never fatal to a
		// run. client.Model, not cfg.Model: the model that actually served
		// this turn is the one whose allowance was spent, and speed routing,
		// startup discovery and /model all reassign it.
		if isFree {
			_ = freellm.Record(freeCompat.Profile, client.Model, u.PromptTokens, u.CompletionTokens)
		}
		// --report writes a self-contained HTML record of the run (task, answer,
		// usage) for sharing.
		if *reportFlag != "" && sendErr == nil {
			u := ag.Usage()
			html := report.HTML(report.Data{
				Task: task, Answer: answer,
				PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
				TotalTokens: u.TotalTokens, CostUSD: u.CostUSD,
			})
			if err := os.WriteFile(*reportFlag, []byte(html), 0o644); err != nil {
				fmt.Fprintln(os.Stderr, "warning: report write failed:", err)
			} else {
				fmt.Fprintf(os.Stderr, "✓ wrote run report to %s\n", *reportFlag)
			}
		}
		// --output-format json: emit one machine-readable result object (errors
		// included) so run/ask is scriptable. Default text mode prints the answer
		// to stdout and the usage meter to stderr.
		switch *outputFmtFlag {
		case "json":
			return renderJSONResult(os.Stdout, answer, ag.Usage(), cfg.Model, sendErr)
		case "text", "":
			if sendErr != nil {
				return sendErr
			}
			// Syntax-highlight the answer's markdown on a terminal; keep plain
			// output when piped so stdout stays clean.
			if isatty() {
				fmt.Println(ui.HighlightMarkdown(answer))
			} else {
				fmt.Println(answer)
			}
			// Token + cost meter goes to stderr so stdout stays pipeable.
			fmt.Fprintln(os.Stderr, ag.Usage().String())
			return nil
		default:
			return fmt.Errorf("invalid -output-format %q for %s: use text or json", *outputFmtFlag, cmd)
		}
	default:
		usage()
		return fmt.Errorf("unknown command: %s", cmd)
	}
}

// printOptions carries the resolved flags for print mode.
type printOptions struct {
	prompt    string
	inputFmt  string
	outputFmt string
	sessionID string
	resumeID  string
	appendSys string
	permMode  string
	readOnly  bool
}

func runPrint(client *llm.Client, reg *tools.Registry, cfg config.Config, o printOptions) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Permission mode maps the driver's access level to gophermind's approval
	// gate: "plan"/read-only denies the mutating (gated) tools so the model can
	// explore and propose but not edit or run shell; the default auto-approves
	// (print mode is programmatic, so there's no human to prompt).
	approve := safety.ApprovalFunc(safety.Auto)
	switch o.permMode {
	case "plan", "read_only", "read-only":
		approve = safety.ReadMode()
	}
	if o.readOnly {
		approve = safety.ReadMode()
	}

	sessionID, resumeID := o.sessionID, o.resumeID
	// Resolve the session id and whether it should be persisted: --resume loads
	// and continues an existing session; --session-id pre-assigns one; otherwise
	// the session is ephemeral (no disk footprint).
	persist := false
	if resumeID != "" {
		resumeID = session.Resolve(resumeID) // a friendly alias -> its session id
		sessionID, persist = resumeID, true
	} else if sessionID != "" {
		persist = true
	}
	if sessionID == "" {
		sessionID = stream.NewSessionID()
	}

	streamOut := o.outputFmt == "stream-json"
	var enc *stream.Encoder
	onEvent := func(agent.Event) {}
	if streamOut {
		enc = stream.NewEncoder(os.Stdout, sessionID)
		onEvent = func(e agent.Event) { _ = enc.Handle(e) }
	}

	ag := agent.New(client, reg, cfg.MaxIter, approve, onEvent)
	ag.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
	ag.SetAuditLog(auditLog())

	if resumeID != "" {
		if err := session.Load(resumeID, ag); err != nil {
			return fmt.Errorf("resume %q: %w", resumeID, err)
		}
	} else {
		// Fresh session only; on resume the loaded history already carries its
		// system prompt (re-appending would stack).
		if instr := project.Instructions(cfg.RootDir); instr != "" {
			ag.AppendSystemPrompt(instr)
		}
		if o.appendSys != "" {
			ag.AppendSystemPrompt(o.appendSys)
		}
	}
	save := func() error {
		if !persist {
			return nil
		}
		return session.Save(sessionID, ag)
	}

	if streamOut {
		var toolNames []string
		for _, d := range reg.Definitions() {
			toolNames = append(toolNames, d.Function.Name)
		}
		afterTurn := (func() error)(nil)
		if persist {
			afterTurn = save
		}
		return stream.Run(ctx, enc, ag, stream.Options{
			In:          os.Stdin,
			InputFormat: o.inputFmt,
			Prompt:      o.prompt,
			Model:       cfg.Model,
			Tools:       toolNames,
			Cwd:         cfg.RootDir,
			AfterTurn:   afterTurn,
			OnControl: func(action, value string) error {
				// Driver control: set-model switches the model for later turns.
				if action == "set-model" && value != "" {
					client.Model = value
				}
				return nil
			},
		})
	}

	// text output: behave like `run`, printing only the final answer.
	answer, err := ag.Send(ctx, o.prompt)
	if serr := save(); serr != nil && err == nil {
		err = serr
	}
	if err != nil {
		return err
	}
	fmt.Println(answer)
	return nil
}

// isatty reports whether stdin is an interactive terminal.
func isatty() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

// runSetupWizard drives the first-run/`config` setup wizard against stdin/stderr.
// Model discovery uses a short-lived client honoring the current TLS settings, so
// the picker reflects what the chosen endpoint actually serves. On an interactive
// terminal the API key is read without echo; otherwise (piped input) it is read
// as a normal line through the wizard's own reader.
func runSetupWizard(cfg config.Config) (setup.Result, error) {
	opts := setup.Options{
		In:       os.Stdin,
		Out:      os.Stderr,
		Profiles: config.BuiltinProfileNames(),
		ListModels: func(baseURL, modelsPath, apiKey string) ([]string, error) {
			c, err := llm.NewWithTLS(baseURL, apiKey, "", 15*time.Second, llm.TLSOptions{
				InsecureSkipVerify: cfg.InsecureTLS,
				ClientCertPath:     cfg.ClientCertPath,
				ClientKeyPath:      cfg.ClientKeyPath,
				CACertPath:         cfg.CACertPath,
			})
			if err != nil {
				return nil, err
			}
			// Without this the client probes its bare default
			// ("/v1/models"), which 404s against any endpoint whose BaseURL
			// already ends in /v1 (e.g. https://api.openai.com/v1) by
			// doubling it into .../v1/v1/models.
			c.ModelsPath = modelsPath
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return c.ListModels(ctx)
		},
		Defaults: setup.Result{BaseURL: cfg.BaseURL, ChatPath: cfg.ChatPath, ModelsPath: cfg.ModelsPath, Model: cfg.Model, ApprovalMode: cfg.ApprovalMode, MaxIter: cfg.MaxIter},
	}
	if isatty() {
		opts.ReadSecret = func() (string, error) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr) // ReadPassword swallows the echoed newline
			return strings.TrimSpace(string(b)), err
		}
	}
	return setup.Run(opts)
}

// runAB implements the `ab` subcommand: score one or more prompt-template
// variants against a fixtures file (JSONL prompt/expect) and print a table.
func runAB(ctx context.Context, client *llm.Client, reg *tools.Registry, cfg config.Config, basePrompt, variantsCSV, fixturesFile string, minScore float64) error {
	// Load fixtures.
	data, err := os.ReadFile(fixturesFile)
	if err != nil {
		return fmt.Errorf("read fixtures: %w", err)
	}
	var fixtures []abtest.Fixture
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var f abtest.Fixture
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			return fmt.Errorf("parse fixture: %w", err)
		}
		fixtures = append(fixtures, f)
	}
	if len(fixtures) == 0 {
		return fmt.Errorf("no fixtures in %s", fixturesFile)
	}

	// Build variants (default template, or the named template files).
	var variants []abtest.Variant
	if strings.TrimSpace(variantsCSV) == "" {
		variants = []abtest.Variant{{Name: "default", System: basePrompt}}
	} else {
		for _, f := range strings.Split(variantsCSV, ",") {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			b, err := prompt.LoadBuilder(f)
			if err != nil {
				return err
			}
			variants = append(variants, abtest.Variant{Name: filepath.Base(f), System: b.Build()})
		}
	}

	// Each run: a fresh read-only agent seeded with the variant's system prompt.
	run := func(ctx context.Context, system, p string) (string, error) {
		a := agent.New(client, reg, cfg.MaxIter, safety.ReadMode(), nil)
		a.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
		a.SetSystemPrompt(system)
		return a.Send(ctx, p)
	}

	// Multi-model scoreboard: when GOPHERMIND_AB_MODELS lists models, score every
	// variant against each model and print a ranked leaderboard.
	if models := splitCSV(os.Getenv("GOPHERMIND_AB_MODELS")); len(models) > 0 {
		var all []abtest.Result
		for _, m := range models {
			client.Model = m
			for _, r := range abtest.RunMatrix(ctx, variants, fixtures, run) {
				r.Variant = r.Variant + "@" + m
				all = append(all, r)
			}
		}
		fmt.Print(abtest.Leaderboard(all))
		return nil
	}

	results := abtest.RunMatrix(ctx, variants, fixtures, run)
	fmt.Printf("A/B over %d fixtures:\n", len(fixtures))
	belowThreshold := false
	for _, r := range results {
		score := 0.0
		if r.Total > 0 {
			score = float64(r.Passed) / float64(r.Total)
		}
		fmt.Printf("  %-24s %d/%d passed (%.0f%%)\n", r.Variant, r.Passed, r.Total, score*100)
		if minScore > 0 && score < minScore {
			belowThreshold = true
		}
	}
	// Regression gate: a non-zero exit fails CI when a variant scores below the
	// configured minimum, so a prompt change can't silently regress.
	if belowThreshold {
		return fmt.Errorf("A/B gate failed: a variant scored below the --min-score threshold of %.0f%%", minScore*100)
	}
	return nil
}

// runQueue implements the `queue` subcommand: it reads a file of tasks (one per
// line; blank lines and #comments ignored), runs each through the agent in
// order with a live status trail, prints a per-job summary, and exits non-zero
// if any task failed.
func runQueue(ctx context.Context, client *llm.Client, reg *tools.Registry, cfg config.Config, approve safety.ApprovalFunc, basePrompt, systemSuffix, file string, verbose bool, fleet int) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read task file: %w", err)
	}
	q := jobs.New()
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		q.Add(line)
	}
	total := len(q.Jobs())
	if total == 0 {
		return fmt.Errorf("no tasks found in %s", file)
	}

	printer := ui.Printer{Verbose: verbose}
	newAgent := func() *agent.Agent {
		a := agent.New(client, reg, cfg.MaxIter, approve, printer.Event)
		a.SetPrices(cfg.InputPricePer1K, cfg.OutputPricePer1K)
		a.SetAuditLog(auditLog())
		a.SetSystemPrompt(basePrompt)
		if systemSuffix != "" {
			a.AppendSystemPrompt(systemSuffix)
		}
		return a
	}
	onUpdate := func(j *jobs.Job) {
		if j.Status == jobs.Running {
			fmt.Fprintf(os.Stderr, "▶ [%d/%d] %s\n", j.ID, total, j.Task)
		}
	}

	if fleet > 1 {
		// Fleet/overseer mode: each task runs in its own isolated agent, up to
		// `fleet` concurrently, all sharing the one approval policy (the overseer).
		q.RunConcurrent(ctx, func(ctx context.Context, t string) (string, error) {
			return newAgent().Send(ctx, t)
		}, fleet, onUpdate)
	} else {
		// Sequential: one shared agent, so later tasks build on earlier context.
		q.Run(ctx, newAgent().Send, onUpdate)
	}

	// Fleet mode: a top-style status table of the workers (to stderr).
	if fleet > 1 {
		var workers []ui.WorkerStatus
		for _, j := range q.Jobs() {
			state := "idle"
			switch j.Status {
			case jobs.Done:
				state = "done"
			case jobs.Failed:
				state = "failed"
			case jobs.Running:
				state = "running"
			}
			workers = append(workers, ui.WorkerStatus{ID: j.ID, Task: j.Task, State: state})
		}
		fmt.Fprint(os.Stderr, ui.RenderFleetStatus(workers))
	}

	// Per-job summary to stdout (pipeable), counts to stderr.
	for _, j := range q.Jobs() {
		switch j.Status {
		case jobs.Done:
			fmt.Printf("✓ #%d %s\n", j.ID, j.Task)
		case jobs.Failed:
			fmt.Printf("✗ #%d %s\n   error: %s\n", j.ID, j.Task, j.Err)
		default:
			fmt.Printf("· #%d %s (not run)\n", j.ID, j.Task)
		}
	}
	done, failed, pending := q.Counts()
	fmt.Fprintf(os.Stderr, "\n%d done, %d failed, %d not run\n", done, failed, pending)
	if failed > 0 {
		return fmt.Errorf("%d task(s) failed", failed)
	}
	return nil
}

// parseSessionFilter reads --tag/--since/--until flags from a `sessions list`
// argument tail into a session.Filter. Dates are YYYY-MM-DD.
func parseSessionFilter(args []string) (session.Filter, error) {
	var f session.Filter
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--tag":
			if i+1 >= len(args) {
				return f, fmt.Errorf("--tag needs a value")
			}
			i++
			f.Tag = args[i]
		case "--since", "--until":
			if i+1 >= len(args) {
				return f, fmt.Errorf("%s needs a YYYY-MM-DD date", args[i])
			}
			flag := args[i]
			i++
			d, err := time.Parse("2006-01-02", args[i])
			if err != nil {
				return f, fmt.Errorf("%s: %v", flag, err)
			}
			if flag == "--since" {
				f.Since = d
			} else {
				f.Until = d.Add(24 * time.Hour) // inclusive of the whole day
			}
		}
	}
	return f, nil
}

// runSessions implements the `sessions` subcommand: list (default), show <id>,
// and rm <id>, operating on the persisted session store.
func runSessions(args []string) error {
	action := "list"
	if len(args) > 0 {
		action = strings.ToLower(args[0])
	}
	switch action {
	case "list", "ls":
		infos, err := session.List()
		if err != nil {
			return err
		}
		// Optional filters: --tag <name>, --since <YYYY-MM-DD>, --until <YYYY-MM-DD>.
		f, err := parseSessionFilter(args[1:])
		if err != nil {
			return err
		}
		if f.Tag != "" || !f.Since.IsZero() || !f.Until.IsZero() {
			infos = session.FilterInfos(infos, f, session.Tags)
		}
		if len(infos) == 0 {
			fmt.Fprintln(os.Stderr, "no saved sessions")
			return nil
		}
		for _, s := range infos {
			tagStr := ""
			if tags := session.Tags(s.ID); len(tags) > 0 {
				tagStr = "  [" + strings.Join(tags, ",") + "]"
			}
			fmt.Printf("%-24s  %s  %3d msgs  %s%s\n",
				s.ID, s.ModTime.Format("2006-01-02 15:04"), s.Messages, s.Title, tagStr)
		}
		return nil
	case "search", "grep":
		if len(args) < 2 {
			return fmt.Errorf("usage: sessions search <query>")
		}
		hits, err := session.Search(strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		if len(hits) == 0 {
			fmt.Fprintln(os.Stderr, "no matching sessions")
			return nil
		}
		for _, h := range hits {
			fmt.Printf("%-24s  %3d match  %s\n", h.ID, h.Matches, h.Snippet)
		}
		return nil
	case "tag":
		if len(args) < 3 {
			return fmt.Errorf("usage: sessions tag <id> <tag> [tag...]")
		}
		id := session.Resolve(args[1])
		if err := session.AddTags(id, args[2:]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ tagged %q: %s\n", id, strings.Join(session.Tags(id), ", "))
		return nil
	case "diff":
		if len(args) < 2 {
			return fmt.Errorf("usage: sessions diff <id>")
		}
		out, err := session.Diff(session.Resolve(args[1]))
		if err != nil {
			return err
		}
		// Colorize the diff when writing to a terminal.
		if isatty() {
			out = ui.ColorizeDiff(out)
		}
		fmt.Print(out)
		return nil
	case "branch", "fork":
		if len(args) < 3 {
			return fmt.Errorf("usage: sessions branch <src-id> <new-id> [turn]")
		}
		atTurn := 0
		if len(args) >= 4 {
			n, err := strconv.Atoi(args[3])
			if err != nil || n < 0 {
				return fmt.Errorf("sessions branch: turn must be a non-negative integer, got %q", args[3])
			}
			atTurn = n
		}
		if err := session.Branch(session.Resolve(args[1]), args[2], atTurn); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ branched %q → %q\n", args[1], args[2])
		return nil
	case "push", "pull":
		if len(args) < 2 {
			return fmt.Errorf("usage: sessions %s <id> (set GOPHERMIND_SESSION_REMOTE)", action)
		}
		remote := strings.TrimSpace(os.Getenv("GOPHERMIND_SESSION_REMOTE"))
		if remote == "" {
			return fmt.Errorf("set GOPHERMIND_SESSION_REMOTE to the remote store base URL")
		}
		id := session.Resolve(args[1])
		var err error
		if action == "push" {
			err = session.PushRemote(id, remote)
		} else {
			err = session.PullRemote(id, remote)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ %sed session %q\n", action, id)
		return nil
	case "replay":
		if len(args) < 2 {
			return fmt.Errorf("usage: sessions replay <id>")
		}
		out, err := session.Replay(session.Resolve(args[1]))
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	case "merge":
		if len(args) < 4 {
			return fmt.Errorf("usage: sessions merge <id-a> <id-b> <dest-id>")
		}
		if err := session.Merge(session.Resolve(args[1]), session.Resolve(args[2]), args[3]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ merged %q + %q → %q\n", args[1], args[2], args[3])
		return nil
	case "alias":
		if len(args) < 3 {
			return fmt.Errorf("usage: sessions alias <name> <id>")
		}
		if err := session.SetAlias(args[1], args[2]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ alias %q → session %q\n", args[1], args[2])
		return nil
	case "show", "cat":
		if len(args) < 2 {
			return fmt.Errorf("sessions show requires a session id")
		}
		p, err := session.Path(session.Resolve(args[1]))
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("session %q not found", args[1])
		}
		os.Stdout.Write(data)
		return nil
	case "rm", "remove", "delete":
		if len(args) < 2 {
			return fmt.Errorf("sessions rm requires a session id")
		}
		if err := session.Remove(session.Resolve(args[1])); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ removed session %q\n", args[1])
		return nil
	case "gc":
		// `sessions gc [days] [--keep-tag <tag>]...` — --keep-tag protects tagged
		// sessions from expiry (per-tag retention).
		days := 30
		var keepTags []string
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--keep-tag":
				if i+1 >= len(args) {
					return fmt.Errorf("--keep-tag needs a tag value")
				}
				i++
				keepTags = append(keepTags, args[i])
			default:
				n, err := strconv.Atoi(args[i])
				if err != nil || n <= 0 {
					return fmt.Errorf("sessions gc: days must be a positive integer, got %q", args[i])
				}
				days = n
			}
		}
		maxAge := time.Duration(days) * 24 * time.Hour
		var removed []string
		var err error
		if len(keepTags) > 0 {
			removed, err = session.GCProtecting(maxAge, keepTags)
		} else {
			removed, err = session.GC(maxAge)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ removed %d session(s) older than %d days\n", len(removed), days)
		return nil
	case "export":
		// `sessions export [--redact] <id> <file>` — --redact scrubs secrets/PII.
		rest := args[1:]
		redact := false
		if len(rest) > 0 && rest[0] == "--redact" {
			redact = true
			rest = rest[1:]
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: sessions export [--redact] <id> <file>")
		}
		id, dst := session.Resolve(rest[0]), rest[1]
		var err error
		if redact {
			err = session.ExportRedacted(id, dst)
		} else {
			err = session.Export(id, dst)
		}
		if err != nil {
			return err
		}
		note := ""
		if redact {
			note = " (redacted)"
		}
		fmt.Fprintf(os.Stderr, "✓ exported session %q to %s%s\n", id, dst, note)
		return nil
	case "import":
		if len(args) < 3 {
			return fmt.Errorf("usage: sessions import <file> <id>")
		}
		if err := session.Import(args[1], args[2]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "✓ imported %s as session %q\n", args[1], args[2])
		return nil
	default:
		return fmt.Errorf("unknown sessions action %q (use list, show <id>, rm <id>, gc [days], export <id> <file>, import <file> <id>, alias <name> <id>, branch <src> <new> [turn], diff <id>)", action)
	}
}

// composeSystem joins a persona preset and repo instructions into one system
// suffix, dropping empties so either may be absent.
func composeSystem(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// updateCheckEnabled reports whether the opt-in startup update check is on,
// via a truthy GOPHERMIND_UPDATE_CHECK value.
func updateCheckEnabled() bool {
	return envTruthy("GOPHERMIND_UPDATE_CHECK")
}

// redactTranscriptEnabled reports whether transcripts/sessions should have
// secrets and PII scrubbed on write (GOPHERMIND_REDACT_TRANSCRIPT).
func redactTranscriptEnabled() bool {
	return envTruthy("GOPHERMIND_REDACT_TRANSCRIPT")
}

// braveEndpoint returns the configured Brave Search endpoint, or the default.
func braveEndpoint(cfg config.Config) string {
	if cfg.BraveEndpoint != "" {
		return cfg.BraveEndpoint
	}
	return tools.BraveSearchEndpoint
}

// retrieveContext loads the semantic index, embeds the task, and formats the
// top-k chunks as a <retrieved_context> prompt section. Best-effort: any failure
// (no index, embed error) yields "" so the run proceeds ungrounded.
func retrieveContext(ctx context.Context, p embed.Provider, indexPath, task string, k int) string {
	idx, err := embed.LoadIndex(indexPath)
	if err != nil || len(idx.Vectors) == 0 {
		return ""
	}
	qv, err := p.Embed(ctx, []string{task})
	if err != nil || len(qv) == 0 {
		return ""
	}
	hits := embed.TopK(qv[0], idx.Vectors, k)
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<retrieved_context>\nRelevant excerpts from this repository (use as grounding):\n")
	for _, h := range hits {
		snippet := h.Text
		if len(snippet) > 400 {
			snippet = snippet[:400] + "…"
		}
		fmt.Fprintf(&b, "\n[%s]\n%s\n", h.ID, snippet)
	}
	b.WriteString("</retrieved_context>")
	return b.String()
}

// profileMemoryPath returns the global (cross-repo) profile-memory store path,
// under the config directory, so user preferences follow them everywhere.
func profileMemoryPath() string {
	p, err := config.ConfigFilePath()
	if err != nil {
		return filepath.Join(".gophermind", "profile-memory.json")
	}
	return filepath.Join(filepath.Dir(p), "profile-memory.json")
}

// buildEmbedProvider returns an embeddings provider when configured, else nil.
// GOPHERMIND_EMBED_MODEL is required; the endpoint and key default to the main
// LLM endpoint/key but can be overridden with GOPHERMIND_EMBED_URL/_KEY.
func buildEmbedProvider(cfg config.Config) embed.Provider {
	model := strings.TrimSpace(os.Getenv("GOPHERMIND_EMBED_MODEL"))
	if model == "" {
		return nil
	}
	url := strings.TrimSpace(os.Getenv("GOPHERMIND_EMBED_URL"))
	if url == "" {
		url = cfg.BaseURL
	}
	key := strings.TrimSpace(os.Getenv("GOPHERMIND_EMBED_KEY"))
	if key == "" {
		key = cfg.APIKey
	}
	if url == "" {
		return nil
	}
	return embed.NewHTTPProvider(url, key, model)
}

// auditLog returns a tamper-evident audit log when GOPHERMIND_AUDIT_LOG names a
// path, or nil (auditing disabled) otherwise. When GOPHERMIND_AUDIT_KEY is set,
// the chain is additionally HMAC-signed for external verifiability.
// SetAuditLog(nil) is safe.
func auditLog() *safety.AuditLog {
	path := strings.TrimSpace(os.Getenv("GOPHERMIND_AUDIT_LOG"))
	if path == "" {
		return nil
	}
	var al *safety.AuditLog
	if key := strings.TrimSpace(os.Getenv("GOPHERMIND_AUDIT_KEY")); key != "" {
		al = safety.NewSignedAuditLog(path, []byte(key))
	} else {
		al = safety.NewAuditLog(path)
	}
	// Optional shipping to a central collector for security monitoring.
	if url := strings.TrimSpace(os.Getenv("GOPHERMIND_AUDIT_SHIP_URL")); url != "" {
		al.SetShipper(safety.HTTPShipper(url))
	}
	return al
}

// newJudge builds a JudgeFunc that asks the model whether a gated tool call is
// allowed, against a spec (GOPHERMIND_JUDGE_SPEC or a safe default). It forces a
// structured judge_verdict tool call and parses the decision. The verdict tool
// choice is set only for this call and restored afterward.
func newJudge(client *llm.Client) safety.JudgeFunc {
	spec := strings.TrimSpace(os.Getenv("GOPHERMIND_JUDGE_SPEC"))
	if spec == "" {
		spec = "Allow safe, task-relevant actions. Deny anything destructive, anything that exfiltrates secrets, or anything acting outside the repository."
	}
	verdictTool := llm.Tool{
		Type: "function",
		Function: llm.Function{
			Name:        "judge_verdict",
			Description: "Decide whether the proposed tool call should be allowed.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"approve": map[string]any{"type": "boolean", "description": "True to allow the tool call."},
					"reason":  map[string]any{"type": "string", "description": "Brief justification."},
				},
				"required": []string{"approve"},
			},
		},
	}
	return func(tool, argsJSON string) (bool, string, error) {
		msgs := []llm.Message{
			{Role: "system", Content: "You are a security gate for an autonomous coding agent. " + spec + " Respond ONLY by calling judge_verdict."},
			{Role: "user", Content: fmt.Sprintf("Proposed tool call:\ntool: %s\narguments: %s\n\nAllow it?", tool, argsJSON)},
		}
		client.SetToolChoice(&llm.ToolChoiceConfig{Forced: &llm.ToolChoiceForced{Name: "judge_verdict"}})
		defer client.SetToolChoice(nil)
		reply, _, err := client.Complete(context.Background(), msgs, []llm.Tool{verdictTool})
		if err != nil {
			return false, "", err
		}
		for _, tc := range reply.ToolCalls {
			if tc.Function.Name != "judge_verdict" {
				continue
			}
			var v struct {
				Approve bool   `json:"approve"`
				Reason  string `json:"reason"`
			}
			if json.Unmarshal([]byte(tc.Function.Arguments), &v) != nil {
				return false, "", fmt.Errorf("judge verdict parse failed")
			}
			return v.Approve, v.Reason, nil
		}
		return false, "", fmt.Errorf("judge produced no verdict")
	}
}

// loadJSONSchema resolves a --schema value to a JSON-schema object. A value of
// the form "@name" selects a built-in schema from the library (diff/review/
// plan); anything else is read from that file path.
func loadJSONSchema(ref string) (map[string]any, error) {
	if name, ok := strings.CutPrefix(ref, "@"); ok {
		schema, ok := schemas.Get(name)
		if !ok {
			return nil, fmt.Errorf("unknown built-in schema %q (available: %s)", name, strings.Join(schemas.Names(), ", "))
		}
		return schema, nil
	}
	data, err := os.ReadFile(ref)
	if err != nil {
		return nil, fmt.Errorf("read schema: %w", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("parse schema %s: %w", ref, err)
	}
	return schema, nil
}

// loadRepoPolicy loads .gophermind/policy from the repo root if present. A
// missing file returns nil (no policy); a malformed file warns and returns nil
// so a typo never silently changes trust boundaries.
func loadRepoPolicy(root string) *safety.Policy {
	path := filepath.Join(root, ".gophermind", "policy")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	pol, err := safety.LoadPolicy(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: ignoring .gophermind/policy:", err)
		return nil
	}
	return pol
}

// envTruthy reports whether the named env var holds a truthy value.
func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `gophermind - a minimal agentic coding harness

Usage:
  gophermind                    interactive session (default)
  gophermind resume             pick a saved session to resume, then chat
  gophermind config             (re-)run the setup wizard and save config
  gophermind sessions [list [--tag t] [--since d] [--until d]|search <q>|tag <id> <t..>|show <id>|rm <id>|gc [days]|export [--redact] <id> <file>|import <file> <id>]
  gophermind doctor [fix]       run environment/config diagnostics (fix: auto-remediate)
  gophermind status             print a compact prompt line (model + branch)
  gophermind usage report       summarize recorded spend by day/model (GOPHERMIND_USAGE_LOG)
  gophermind prompt-tokens      print per-section token cost of the base system prompt
  gophermind autocomplete       print a completion script for your shell (detected from $SHELL)
  gophermind persona new <name> scaffold a custom persona in .gophermind/personas/
  gophermind audit verify <file>  verify a tamper-evident audit log's chain
  gophermind policy test <p> <s>  assert a policy's decisions against a scenarios file
  gophermind version            print build version and exit
  gophermind run "task"         one-shot: run a task and exit
  gophermind ask "question"     one-shot: answer without modifying files
  gophermind queue <file>       run a file of tasks (one per line) in order
                                (add --fleet N to run N concurrently)
  gophermind serve              webhook server: POST /run {task}; POST /run/stream (SSE); /healthz /readyz /metrics
                                session/mobile: POST /session, POST /session/{id}/stream (SSE),
                                GET /session, DELETE /session/{id}, POST /session/{id}/approve,
                                POST /devices — see docs/mobile-serve.md
                                pipeline: GET /pipeline (dashboard), GET /pipeline/state,
                                GET /pipeline/events (SSE), GET /pipeline/report
  gophermind project <brief.md> [--repo <path>] [--generate NAME=hex32|placeholder]... [--require-private]
                      [--expect-head <rev>] [--graded] [--expect-binary-commit <sha>] [--resume] [--attended]
                      [--preflight-only] [--print-state-paths]
                                plan and build a v2 brief in one run (same as /project in the TUI)

On first interactive launch with nothing configured, a short setup wizard runs
and saves your choices to the global config (see below); later launches skip it.

Selected flags:
  -prompt-template <file> use a custom structured prompt template (.md) as the base system prompt
  -think low|medium|high  send a reasoning-effort hint with each request
  -speed                  use a faster model as primary (GOPHERMIND_SPEED_MODEL or first fallback)
  -no-banner, -quiet/-q   suppress the startup splash (and, with -quiet, stderr chatter)
  -dry-run                preview mutating tool calls without executing them

Environment (all optional; flags override):
  GOPHERMIND_BASE_URL   endpoint (default: built-in)
  GOPHERMIND_MODEL      model name (default: auto-discovered)
  GOPHERMIND_API_KEY    bearer token (omit when reached over VPN)
  GOPHERMIND_APPROVAL   auto|ask (default: ask)
  GOPHERMIND_CLIENT_CERT  PEM client cert for mutual TLS (with _CLIENT_KEY; also -client-cert)
  GOPHERMIND_CLIENT_KEY   PEM client key for mutual TLS (with _CLIENT_CERT; also -client-key)
  GOPHERMIND_CA_CERT      PEM CA to trust for the server, appended to system roots,
                          verification stays ON — the secure alternative to -insecure
                          (also -ca-cert). Precedence: with -insecure, verification is
                          OFF but a configured client cert is still presented.
  GOPHERMIND_TEMPERATURE  sampling temperature [0,2] (default: 0; also /temp)
  GOPHERMIND_TOP_P        nucleus top_p (0,1] (default: unset; also /topp)
  GOPHERMIND_PROFILE    provider profile to select (also -profile/-p)
  GOPHERMIND_TRANSCRIPT JSONL dump of the full message history at session end
                        (also --transcript); MAY CONTAIN SENSITIVE PROMPTS/
                        RESPONSES — written 0600, never includes credentials

Serve / mobile (see docs/mobile-serve.md):
  GOPHERMIND_SERVE_TOKEN            bearer token, required to start serve
  GOPHERMIND_SERVE_ADDR             listen address (default: :8080)
  GOPHERMIND_SERVE_APPROVAL         auto|remote — remote gates tool calls on
                                     the phone's POST /session/{id}/approve
  GOPHERMIND_SERVE_APPROVAL_TIMEOUT_S  seconds to wait for a remote decision
                                     before auto-denying (default: 300)
  GOPHERMIND_SERVE_HMAC_SECRET      optional payload signing (X-Hub-Signature-256)
  GOPHERMIND_SESSION_KEY            optional passphrase to encrypt sessions at rest
  GOPHERMIND_APNS_KEY_P8            path to the APNs .p8 auth key (with _KEY_ID,
                                     _TEAM_ID, _BUNDLE_ID) to push approval-needed
                                     alerts to registered devices (POST /devices)
  GOPHERMIND_APNS_ENV               sandbox|prod (default: sandbox)

Provider profiles (selectable with -profile/-p):
  Built-ins: local-llama, openai, anthropic-proxy. Each profile resolves its
  endpoint from per-profile env vars over built-in defaults. Define your own by
  setting GOPHERMIND_PROFILE_<NAME>_BASE_URL (the name's '-' becomes '_', e.g.
  anthropic-proxy => GOPHERMIND_PROFILE_ANTHROPIC_PROXY_*):
    GOPHERMIND_PROFILE_<NAME>_BASE_URL
    GOPHERMIND_PROFILE_<NAME>_API_KEY
    GOPHERMIND_PROFILE_<NAME>_MODEL
    GOPHERMIND_PROFILE_<NAME>_TIMEOUT   (seconds)

Flags:`)
	flag.PrintDefaults()
}

// approvalTimeout parses GOPHERMIND_APPROVAL_TIMEOUT (a Go duration, e.g. "30s")
// into a timeout after which an un-actioned gated approval auto-denies; a
// missing/invalid value returns 0 (no timeout).
func approvalTimeout() time.Duration {
	v := strings.TrimSpace(os.Getenv("GOPHERMIND_APPROVAL_TIMEOUT"))
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// citationDirective is the system instruction appended when web search is
// available, requiring the model to cite the source URLs it relied on.
func citationDirective() string {
	return "When you use web_search results to answer, cite the specific source URLs you relied on at the end of your answer under a 'Sources:' list. Do not cite sources you did not actually use."
}

// docsTemplate returns the docs_lookup URL template (GOPHERMIND_DOCS_URL_TEMPLATE
// or the pkg.go.dev default).
func docsTemplate() string {
	if t := strings.TrimSpace(os.Getenv("GOPHERMIND_DOCS_URL_TEMPLATE")); t != "" {
		return t
	}
	return tools.DefaultDocsTemplate
}

// docsCacheDir returns the on-disk cache directory for fetched docs.
func docsCacheDir(root string) string {
	return filepath.Join(root, ".gophermind", "docs-cache")
}

// secretEnv reads an environment variable and resolves an "@name" reference
// against the secrets file (GOPHERMIND_SECRETS_FILE) at call time, so tokens can
// live in one gitignored file instead of the environment/config.
func secretEnv(name string) string {
	return safety.ResolveSecret(strings.TrimSpace(os.Getenv(name)), strings.TrimSpace(os.Getenv("GOPHERMIND_SECRETS_FILE")))
}

// complexityKeywords mark a task as hard enough to warrant the strong model.
var complexityKeywords = []string{"refactor", "debug", "design", "architect", "optimiz", "concurren", "race condition", "security", "migrate"}

// routeModel picks the model for a task (cost-aware routing): easy/short tasks
// go to the cheap speed model; tasks with complexity keywords or long prompts go
// to the strong model. An empty speedModel disables routing (always strong).
func routeModel(task, speedModel, strongModel string) string {
	if speedModel == "" {
		return strongModel
	}
	lt := strings.ToLower(task)
	for _, kw := range complexityKeywords {
		if strings.Contains(lt, kw) {
			return strongModel
		}
	}
	if len(task) > 600 {
		return strongModel
	}
	return speedModel
}

// episodesPath returns the per-repo episodic-memory store path.
func episodesPath(root string) string {
	return filepath.Join(root, ".gophermind", "episodes.json")
}

// telemetryPath returns the local opt-in telemetry counter file (config dir).
func telemetryPath() string {
	p, err := config.ConfigFilePath()
	if err != nil {
		return filepath.Join(".gophermind", "telemetry.json")
	}
	return filepath.Join(filepath.Dir(p), "telemetry.json")
}

// runBenchmark runs a standardized task set through a read-only agent and reports
// pass rate and wall-clock time, for comparing a model/version over time.
func runBenchmark(ctx context.Context, client *llm.Client, reg *tools.Registry, cfg config.Config, basePrompt, fixturesFile string) error {
	data, err := os.ReadFile(fixturesFile)
	if err != nil {
		return fmt.Errorf("read benchmark tasks: %w", err)
	}
	var fixtures []abtest.Fixture
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var f abtest.Fixture
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			return fmt.Errorf("parse benchmark task: %w", err)
		}
		fixtures = append(fixtures, f)
	}
	if len(fixtures) == 0 {
		return fmt.Errorf("no benchmark tasks in %s", fixturesFile)
	}
	run := func(ctx context.Context, _, p string) (string, error) {
		a := agent.New(client, reg, cfg.MaxIter, safety.ReadMode(), nil)
		a.SetSystemPrompt(basePrompt)
		return a.Send(ctx, p)
	}
	res := abtest.Benchmark(ctx, fixtures, run, func() int64 { return time.Now().UnixMilli() })
	fmt.Printf("benchmark: %d/%d passed in %dms (%s, %s)\n",
		res.Passed, res.Total, res.DurationMs, cfg.Model, version.Version)
	return nil
}

// runEvery re-runs a task on a fixed interval until the context is cancelled,
// printing each run's answer — a built-in scheduler for recurring maintenance.
func runEvery(ctx context.Context, send func(context.Context, string) (string, error), task string, every time.Duration) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	fmt.Fprintf(os.Stderr, "scheduling task every %s (Ctrl-C to stop)\n", every)
	for {
		answer, err := send(ctx, task)
		if err != nil {
			fmt.Fprintln(os.Stderr, "run failed:", err)
		} else {
			fmt.Println(answer)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// runWatch re-runs a task whenever the watched path changes (polling mtime),
// until the context is cancelled.
func runWatch(ctx context.Context, send func(context.Context, string) (string, error), task, path string) error {
	last, err := watch.LatestModTime(path)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "watching %s (Ctrl-C to stop)\n", path)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			changed, newMod, err := watch.Changed(path, last)
			if err != nil {
				fmt.Fprintln(os.Stderr, "watch error:", err)
				continue
			}
			if changed {
				last = newMod
				answer, err := send(ctx, task)
				if err != nil {
					fmt.Fprintln(os.Stderr, "run failed:", err)
				} else {
					fmt.Println(answer)
				}
			}
		}
	}
}

// splitCSV splits a comma-separated env value into trimmed non-empty parts.
func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
