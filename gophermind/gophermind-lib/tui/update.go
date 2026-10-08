package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/teamgopher/bubblecomplete"
	"gophermind/gophermind-lib/agent"
	"gophermind/gophermind-lib/freellm"
	"gophermind/gophermind-lib/orchestrate"
	"gophermind/gophermind-lib/phaseflow"
)

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		// The input lives inside boxStyle, which is Width(msg.Width-2) with
		// Padding(0, 1) — a content area of msg.Width-4. textarea renders rows
		// exactly as wide as the value passed to SetWidth (it carves the prompt
		// column out of that internally, which is why Width() reads back 2 less),
		// so anything larger overflows the box and lipgloss wraps the remainder
		// onto a spurious extra row.
		m.input.SetWidth(msg.Width - 4)
		if m.qphase == qAsking {
			w := msg.Width - 4
			if w < 1 {
				w = 0
			}
			m.round.setWidth(w)
		}
		justReady := !m.ready
		if !m.ready {
			// Height is provisional here; applyInputHeight (below) recomputes
			// it from the input's row count now that m.ready is true.
			m.viewport = viewport.New(msg.Width, 1)
			m.ready = true
			m.appendLine(m.banner)
		} else {
			m.viewport.Width = msg.Width
		}
		applyInputHeight(&m)
		if r, err := glamour.NewTermRenderer(glamour.WithStandardStyle(m.glamourStyle), glamour.WithWordWrap(msg.Width-2)); err == nil {
			m.render = r
		}
		m.sync()
		if justReady {
			// The banner is taller than the viewport; anchor the first paint
			// to the top so the gopher's face is what greets the user.
			m.viewport.GotoTop()
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case flashMsg:
		// Advance one flash phase. At 0 the screen settles inverse and stays
		// there until a keypress, so no further tick is scheduled.
		if !m.attention || m.flashLeft == 0 {
			return m, nil
		}
		m.flashLeft--
		if m.flashLeft == 0 {
			return m, nil
		}
		return m, flashTick()

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case tokenMsg:
		m.stream += string(msg)
		m.sync()
		return m, waitFor(m.sub)

	case usageMsg:
		m.usage = agent.UsageSnapshot(msg)
		return m, waitFor(m.sub)

	case assistantMsg:
		// Intermediate narration accompanying a tool call. It already streamed
		// live into m.stream; commit it as a styled line and clear the buffer so
		// the final answer render doesn't repeat it.
		m.appendLine(renderNarration(string(msg)))
		m.stream = ""
		m.sync()
		return m, waitFor(m.sub)

	case toolCallMsg:
		m.appendLine(renderToolCall(msg.name, msg.args))
		m.sync()
		return m, waitFor(m.sub)

	case toolResultMsg:
		m.appendLine(renderToolResult(msg.text))
		m.sync()
		return m, waitFor(m.sub)

	case approvalMsg:
		m.st = stateApproval
		m.pending = msg
		return m, tea.Batch(m.beginAttention(), waitFor(m.sub))

	case configDoneMsg:
		// The /config wizard finished (via tea.Exec); persist and apply it.
		m.handleConfigDone(msg)
		return m, waitFor(m.sub)

	case doneMsg:
		if s := strings.TrimSpace(m.stream); s != "" {
			out := s
			if m.render != nil {
				if rendered, err := m.render.Render(s); err == nil {
					out = strings.TrimRight(rendered, "\n")
				}
			}
			m.appendLine(out)
		}
		m.stream = ""
		m.st = stateIdle
		m.cancel = nil
		m.sync()
		return m, tea.Batch(m.beginAttention(), waitFor(m.sub))

	case execEventMsg:
		m.appendLine(renderExecEvent(orchestrate.TaskEvent(msg)))
		m.sync()
		return m, waitFor(m.sub)

	case execProgressMsg:
		m.appendLine(renderExecOutcome(phaseflow.TaskOutcome(msg)))
		m.execOutcomes = append(m.execOutcomes, phaseflow.TaskOutcome(msg))
		m.sync()
		return m, waitFor(m.sub)

	case questionsProgressMsg, projectProgressMsg:
		m.appendLine(fmt.Sprint(msg))
		m.sync()
		return m, waitFor(m.sub)

	case questionsDoneMsg:
		m.appendLine(renderQuestionsResult(msg.res))
		m.endRound()
		m.st = stateIdle
		m.cancel = nil
		// A round that left nothing but approval hands over to the same
		// approval prompt /plan-v1 uses, rather than printing "next: approve"
		// and making the owner find the command that does it.
		nm := m.offerApproval(msg.actions)
		return nm, tea.Batch(nm.beginAttention(), waitFor(m.sub))

	case projectPassesDoneMsg:
		return m.afterProjectPasses(msg)

	case projectV2LineMsg:
		m.appendLine(string(msg))
		m.sync()
		return m, waitFor(m.sub)

	case projectV2DoneMsg:
		m.appendLine(projectV2DoneLine(msg))
		m.projV2 = false
		m.st = stateIdle
		m.cancel = nil
		m.sync()
		return m, tea.Batch(m.beginAttention(), waitFor(m.sub))

	case execDoneMsg:
		m.appendLine(renderExecSummary(msg.summary))
		m.execOutcomes = nil
		m.st = stateIdle
		m.cancel = nil
		m.sync()
		return m, tea.Batch(m.beginAttention(), waitFor(m.sub))

	case errMsg:
		// A cancelled turn (Ctrl-C / Esc mid-stream) is a user action, not a
		// fault: show a brief "cancelled" line and drop the partial stream rather
		// than surfacing a raw "context canceled" error.
		if errors.Is(msg.err, context.Canceled) {
			if len(m.execOutcomes) > 0 {
				// Cancelled mid /plan-v1-execute: whatever tasks already
				// finished are real work done, not noise to discard along
				// with the run.
				m.appendLine(renderError("⨯ cancelled — " + renderExecCancelSummary(m.execOutcomes)))
				m.execOutcomes = nil
			} else {
				m.appendLine(renderError("⨯ cancelled"))
			}
		} else {
			m.appendLine(renderError("error: " + msg.err.Error()))
		}
		m.stream = ""
		m.st = stateIdle
		m.cancel = nil
		// A cancelled or failed pass ends the round, and the /plan-v1 flow
		// with it, so the session is not left in a phase whose keys nothing
		// handles. Both resume from the tree, so nothing written is lost.
		if m.qphase == qRunning {
			m.endRound()
		}
		if m.proj == projRunning {
			m.proj = projNone
			m.appendLine("project: the planning run stopped; /plan-v1 " + m.projName + " resumes it from the tree")
		}
		m.sync()
		return m, tea.Batch(m.beginAttention(), waitFor(m.sub))
	}
	return m, nil
}

// altEnterEnv restores Alt+Enter as a newline key for users whose terminal
// really does send it only for Alt+Enter.
const altEnterEnv = "GOPHERMIND_ALT_ENTER_NEWLINE"

// altEnterNewlineEnabled reports whether Alt+Enter should insert a newline. It
// is read per keypress so the setting can be flipped without a rebuild, and so
// tests can drive it with t.Setenv.
func altEnterNewlineEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(altEnterEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Any key means the user is back at the keyboard, which is the whole point
	// of the signal — dismiss it before doing anything else with the key.
	m.clearAttention()

	switch msg.Type {
	case tea.KeyCtrlC:
		// Mid-stream Ctrl-C cancels the in-flight turn (snappy abort) and returns
		// to the prompt; the cancelled stream surfaces as a "cancelled" line via
		// the errMsg path. Ctrl-C while idle (no active request) quits as usual.
		if m.st == stateWorking && m.cancel != nil {
			m.cancel()
			return m, nil
		}
		return m, tea.Quit

	case tea.KeyCtrlD:
		return m, tea.Quit

	case tea.KeyPgUp, tea.KeyPgDown:
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd

	case tea.KeyEsc:
		// The question round takes Esc while it is showing: the first one
		// leaves the note box, the second cancels the round. The cancel and
		// interrupt behavior below is unchanged everywhere else, including
		// while the round's pass is running.
		if m.qphase == qAsking {
			return m.handleRoundKey(msg)
		}
		// An active suggestion (ghost or menu) eats the first Esc — dismiss it
		// instead of the cancel/interrupt behavior below. A second Esc (or Esc
		// with nothing active) falls through to that behavior as before.
		if m.st == stateIdle && m.complete.Active() {
			cm, res := m.complete.Update(msg)
			m.complete = cm
			if res.Consumed {
				return m, nil
			}
		}
		if m.st == stateApproval {
			m.pending.reply <- false
			m.st = stateWorking
		}
		if m.cancel != nil {
			m.cancel()
		}
		return m, nil
	}

	// "/exit" and "/quit" are honored in EVERY state, ahead of the state gates
	// below. They used to reach handleSubmit only while idle, so typing one
	// during a long agent turn — exactly when a user most wants out — did
	// nothing. Quitting cancels the in-flight request and denies any tool parked
	// on the approval channel (buffered, so the send never blocks) rather than
	// leaving either stranded behind a dead UI.
	if msg.Type == tea.KeyEnter && !msg.Alt {
		switch strings.TrimSpace(m.input.Value()) {
		case "/exit", "/quit":
			if m.st == stateApproval {
				m.pending.reply <- false
			}
			if m.cancel != nil {
				m.cancel()
			}
			return m, tea.Quit
		}
	}

	// While awaiting a decision, y/n/a take priority over text entry.
	if m.st == stateApproval {
		switch strings.ToLower(msg.String()) {
		case "y":
			m.pending.reply <- true
			m.st = stateWorking
		case "n":
			m.pending.reply <- false
			m.st = stateWorking
		case "a":
			m.allowed.add(m.pending.tool)
			m.pending.reply <- true
			m.st = stateWorking
		}
		return m, nil
	}

	// While the question round is showing it owns the keyboard. Ctrl-C, Esc
	// and "/exit" are handled above, so none of them is taken over here; the
	// round consumes everything else, which is why "/exit" cannot be typed
	// until Esc has left the round.
	if m.qphase == qAsking {
		return m.handleRoundKey(msg)
	}

	// Predictive-text gets first refusal on keys while idle (Tab/→ accept a
	// suggestion, ↑/↓ navigate an open menu, ...). Suggestions are never
	// queried/shown outside stateIdle (see the final Query call below and
	// handleSubmit), so this is inert elsewhere.
	if m.st == stateIdle {
		cm, res := m.complete.Update(msg)
		m.complete = cm
		if res.Accepted != nil {
			m.applyCandidate(*res.Accepted)
			m.queryComplete()
			applyInputHeight(&m)
			return m, nil
		}
		if res.Consumed {
			return m, nil
		}
	}

	// Up/Down recall previously submitted prompts once the completion
	// controller above has declined them (an open menu keeps its ↑/↓
	// navigation). recallHistory declines in turn when the key is really a
	// cursor move — see its doc comment — and the textarea handles it below.
	if m.st == stateIdle && (msg.Type == tea.KeyUp || msg.Type == tea.KeyDown) {
		if nm, consumed := m.recallHistory(msg.Type); consumed {
			return nm, nil
		}
	}

	// Ctrl+J is the newline key. Shift+Enter is honored for terminals that
	// report it distinctly (bubbletea's parser has no such string as of
	// v1.3.10, so that arm is forward-compatible).
	//
	// Alt+Enter is NOT a newline key by default. It arrives as ESC+CR, which is
	// byte-identical to what some keyboard remaps and terminal key mappings emit
	// for ordinary keys — a dash, in the report that prompted this. Once decoded
	// the two are indistinguishable, so the only way to stop a remapped key from
	// silently splitting the prompt is to not bind this sequence. Set
	// GOPHERMIND_ALT_ENTER_NEWLINE=1 to restore it.
	isNewlineKey := msg.Type == tea.KeyCtrlJ || msg.String() == "shift+enter" ||
		(msg.Type == tea.KeyEnter && msg.Alt && altEnterNewlineEnabled())
	if isNewlineKey && m.st == stateIdle {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(tea.KeyMsg{Type: tea.KeyEnter})
		applyInputHeight(&m)
		m.queryComplete()
		return m, cmd
	}

	if msg.Type == tea.KeyEnter && !msg.Alt && m.st == stateIdle {
		if m.complete.Mode() == bubblecomplete.ModeMenu {
			cm, cand := m.complete.Accept()
			m.complete = cm
			if cand != nil {
				m.applyCandidate(*cand)
			}
			m.queryComplete()
			applyInputHeight(&m)
			return m, nil
		}
		mm, cmd := m.handleSubmit()
		return mm, cmd
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	applyInputHeight(&m)
	if m.st == stateIdle {
		m.queryComplete()
	}
	return m, cmd
}

func (m model) handleSubmit() (model, tea.Cmd) {
	text := strings.TrimSpace(m.input.Value())
	m.input.Reset()
	applyInputHeight(&m)
	// Drop any suggestion left over from the submitted text — the input is
	// now empty, so a stale ghost/menu must not linger over it.
	m.queryComplete()
	if text == "" {
		return m, nil
	}

	// While a /plan-v1 flow is active, its state machine consumes input. It
	// declines a slash command, and the model it hands back has already left
	// the flow, so the command below runs in a clean state.
	if m.proj != projNone {
		nm, cmd, handled := m.handleProjectInput(text)
		if handled {
			return nm, cmd
		}
		m = nm
	}

	// Commands taking an argument are matched by their first field so the value
	// can follow (e.g. "/temp 0.7").
	if cmd := strings.Fields(text)[0]; cmd == "/temp" || cmd == "/topp" {
		m.handleSamplingCommand(cmd, text)
		m.sync()
		return m, nil
	}

	// "/goal ..." sets, shows, or clears the session-scoped steering goal that
	// is injected into every subsequent normal prompt (see the injection
	// below). It always prints to the transcript and returns; there is no
	// agent turn.
	if strings.Fields(text)[0] == "/goal" {
		m.handleGoalCommand(text)
		m.sync()
		return m, nil
	}

	switch text {
	case "/exit", "/quit":
		return m, tea.Quit
	case "/clear":
		m.content = ""
		m.stream = ""
		m.st = stateIdle
		if m.agent != nil {
			m.agent.Reset()
		}
		m.sync()
		return m, nil
	case "/help":
		m.appendLine(helpLine())
		m.sync()
		return m, nil
	case "/provider":
		m.appendLine(providerCard(m.profile, m.model, freellm.OdometerPath(), time.Now()))
		m.sync()
		return m, nil
	case "/index":
		return m.handleIndexCommand(), nil
	}

	// "/optimize [profile]" tunes .env for a named performance profile.
	if strings.Fields(text)[0] == "/optimize" {
		return m.handleOptimizeCommand(text), nil
	}

	// "/secaudit [path]" runs a static security scan and writes SECURITY-AUDIT.md.
	if strings.Fields(text)[0] == "/secaudit" {
		return m.handleSecAuditCommand(text), nil
	}

	// "/phase ..." runs the PhaseFlow workflow. State commands print to the
	// transcript and return; a loop step yields a seeded prompt sent to the agent
	// (the /phase line stays as the shown user prompt).
	sendText := text
	if strings.Fields(text)[0] == "/phase" {
		reply, agentTask := m.handlePhaseCommand(text)
		if agentTask == "" {
			m.appendLine(reply)
			m.sync()
			return m, nil
		}
		sendText = agentTask
	}

	// "/config" launches the interactive configuration wizard, saves the result,
	// and reports back. It reuses the same wizard that runs on first launch.
	if strings.Fields(text)[0] == "/config" {
		return m.handleConfigCommand()
	}

	// "/project <brief> [flags]" plans and builds a v2 brief in one run; see
	// project_v2.go.
	if strings.Fields(text)[0] == "/project" {
		return m.handleProjectV2Command(text)
	}

	// "/plan-v1 <name> <brief>" plans the brief into .planning/plan, asks its
	// questions, then approves and exports. Subsequent input is consumed by
	// the block above until the flow ends.
	if strings.Fields(text)[0] == "/plan-v1" {
		return m.handleProjectCommand(text)
	}

	// "/plan-v1-execute" runs every pending task in the approved plan
	// autonomously, streaming per-task progress; see execute.go.
	if strings.Fields(text)[0] == "/plan-v1-execute" {
		return m.handleProjectExecuteCommand()
	}

	// "/questions" opens the question round over the plan tree in
	// .planning/plan; see questions.go.
	if strings.Fields(text)[0] == "/questions" {
		return m.handleQuestionsCommand(text)
	}

	// A session goal (set via "/goal") is injected into every ordinary prompt
	// as a steering preamble, so it reaches the model every turn regardless of
	// backend. The transcript still shows the raw text; only sendText carries
	// the preamble. Slash-command-derived sends (e.g. a "/phase" loop step)
	// are excluded by the leading "/" check on text.
	if m.goal != "" && !strings.HasPrefix(text, "/") {
		sendText = goalPreamble(m.goal, sendText)
	}

	m.appendLine("")
	m.appendLine(renderUserPrompt(text))
	m.st = stateWorking
	m.sync()

	// Record real prompts (not slash commands, e.g. "/phase ..." whose seeded
	// agent task still starts with "/") in history so recall and markov
	// completion see them on the next Query.
	if !strings.HasPrefix(text, "/") {
		if m.hist != nil {
			m.hist.Append(text)
		}
		if m.ngram != nil {
			m.ngram.Train(text)
		}
	}
	// Whatever was submitted, the next Up starts a fresh browse from the newest
	// entry rather than resuming wherever the last one was parked.
	m.resetRecall()

	if m.agent == nil {
		return m, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	sub := m.sub
	ag := m.agent
	go func() {
		ans, err := ag.Send(ctx, sendText)
		if err != nil {
			sub <- errMsg{err: err}
		} else {
			sub <- doneMsg{answer: ans}
		}
	}()
	return m, nil
}

func oneLine(s string) string {
	// Model-authored text reaches the transcript through here, so it must not
	// carry an escape sequence (CSI, OSC 8 hyperlinks and the like) to the
	// terminal. Every control rune that is not whitespace is dropped: C0
	// including ESC, DEL, and C1 (0x80 to 0x9f).
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		cut := 160
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut] + "…"
	}
	return s
}
