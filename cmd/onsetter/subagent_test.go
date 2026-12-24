package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
)

// A subagent's hook calls carry its parent's session_id plus an agent_id of
// its own, and its context is its own too. These tests pin which parts of the
// session store follow the agent (reminders) and which stay the session's
// (counts, written paths, the retry journal).

// agentEdit makes one edit as an agent and returns what was injected. A blank
// agent sends the empty agent_id Claude Code 2.1.358 substitutes for a call
// the main session makes.
func agentEdit(t *testing.T, c *client.Client, agent, target, callID string) string {
	t.Helper()
	return injected(t, callHook(t, c, map[string]any{
		"session_id": "family", "agent_id": agent, "tool_name": "Write", "tool_use_id": callID,
		"file_path": target, "content": "has a TODO here",
	}))
}

func TestServeAReminderShownToOneAgentIsStillShownToTheOthers(t *testing.T) {
	target := retryRepo(t)
	c := restartableServer(t).Client()
	for _, agent := range []string{"a1", "a2", ""} {
		if got := agentEdit(t, c, agent, target, ""); !strings.Contains(got, "Reminder body.") {
			t.Errorf("agent %q was never shown the reminder:\n%s", agent, got)
		}
	}
	for _, agent := range []string{"a1", "a2", ""} {
		if got := agentEdit(t, c, agent, target, ""); strings.Contains(got, "Reminder body.") {
			t.Errorf("agent %q was shown the reminder twice:\n%s", agent, got)
		}
	}
}

// The command transport reads agent_id from stdin, where the main session's
// payload has no such field at all.
func TestHookAReminderShownToASubagentIsStillShownToItsParent(t *testing.T) {
	bin := buildBinary(t)
	repo, cache := t.TempDir(), t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nin: a.md\n\nReminder body.\n```\n")
	edit := func(agent string) string {
		p := map[string]any{
			"session_id": "s", "hook_event_name": "PreToolUse", "tool_name": "Write",
			"tool_input": map[string]any{"file_path": filepath.Join(repo, "a.md"), "content": "x"},
		}
		if agent != "" {
			p["agent_id"] = agent
		}
		return run(t, bin, cache, p)
	}
	for _, agent := range []string{"a1", ""} {
		if got := edit(agent); !strings.Contains(got, "Reminder body.") {
			t.Errorf("agent %q was never shown the reminder: %q", agent, got)
		}
		if got := edit(agent); got != "" {
			t.Errorf("agent %q was shown the reminder twice: %q", agent, got)
		}
	}
}

func TestServeACompactionReArmsOnlyTheAgentCompacted(t *testing.T) {
	agents := []string{"", "a1", "a2"}
	for _, compacted := range agents {
		t.Run("compacted="+compacted, func(t *testing.T) {
			target := retryRepo(t)
			c := restartableServer(t).Client()
			for _, agent := range agents {
				agentEdit(t, c, agent, target, "")
			}
			callHook(t, c, map[string]any{"session_id": "family", "agent_id": compacted, "hook_event_name": "PostCompact"})
			for _, agent := range agents {
				got := strings.Contains(agentEdit(t, c, agent, target, ""), "Reminder body.")
				if want := agent == compacted; got != want {
					t.Errorf("agent %q shown the reminder again = %v, want %v", agent, got, want)
				}
			}
		})
	}
}

// A subagent's write changes the tree its parent works in, so `untouched:`
// has to see it, and "asked N× already this session" counts the session's
// askings. Neither one hides anything from anybody.
func TestServeCountsAndWrittenPathsStayTheSessions(t *testing.T) {
	target := retryRepo(t)
	c := restartableServer(t).Client()
	if got := agentEdit(t, c, "a1", target, ""); !strings.Contains(got, "Untouched body.") {
		t.Fatalf("the first edit should carry the untouched: ask:\n%s", got)
	}
	got := agentEdit(t, c, "", target, "")
	if strings.Contains(got, "Untouched body.") {
		t.Errorf("the parent was told a.md is untouched after its subagent wrote it:\n%s", got)
	}
	if !strings.Contains(got, "asked 1× already this session") {
		t.Errorf("the count left out the subagent's identical edit:\n%s", got)
	}
}

// The journal is the session's, but the keys in it name the agent: undoing a
// subagent's lost attempt must give the reminder back to that subagent.
func TestServeRetryOfASubagentsCallGetsTheSameAnswer(t *testing.T) {
	target := retryRepo(t)
	agentEdit(t, restartableServer(t).Client(), "", target, "toolu_parent")
	first := agentEdit(t, restartableServer(t).Client(), "a1", target, "toolu_sub")
	second := agentEdit(t, restartableServer(t).Client(), "a1", target, "toolu_sub")
	if !strings.Contains(first, "Reminder body.") {
		t.Fatalf("the subagent's first attempt should carry the reminder:\n%s", first)
	}
	if second != first {
		t.Errorf("the retry answered differently\nfirst:\n%s\n\nretry:\n%s", first, second)
	}
	if got := agentEdit(t, restartableServer(t).Client(), "", target, "toolu_parent2"); strings.Contains(got, "Reminder body.") {
		t.Errorf("the subagent's retry re-armed its parent's reminder:\n%s", got)
	}
}

// A hooks.json from before agent_id was sent, and a template nobody
// substituted, both leave the agent unknown. Every call then shares the main
// session's record, which is how it worked before, and the compaction that
// can't say whose it was still re-arms that record.
func TestServeWithNoUsableAgentIDSharesTheMainRecord(t *testing.T) {
	for name, agent := range map[string]any{"absent": nil, "empty": "", "unsubstituted": "${agent_id}"} {
		t.Run(name, func(t *testing.T) {
			target := retryRepo(t)
			c := restartableServer(t).Client()
			call := func(args map[string]any) string {
				args["session_id"] = "family"
				if agent != nil {
					args["agent_id"] = agent
				}
				return injected(t, callHook(t, c, args))
			}
			edit := map[string]any{"tool_name": "Write", "file_path": target, "content": "x"}
			if got := call(edit); !strings.Contains(got, "Reminder body.") {
				t.Fatalf("first edit did not show the reminder:\n%s", got)
			}
			if got := agentEdit(t, c, "", target, ""); strings.Contains(got, "Reminder body.") {
				t.Errorf("the call was recorded under some agent's name instead of the main session's:\n%s", got)
			}
			call(map[string]any{"hook_event_name": "PostCompact"})
			if got := agentEdit(t, c, "", target, ""); !strings.Contains(got, "Reminder body.") {
				t.Errorf("the compaction did not re-arm the main session's reminder:\n%s", got)
			}
		})
	}
}

// Without the field the plugin silently goes back to one shared record. The
// compaction half is pinned by TestPluginWiresPostCompact.
func TestPluginSendsTheAgentID(t *testing.T) {
	events, _ := readPluginHooks(t)["hooks"].(map[string]any)
	hooks := mcpToolHooks(t, map[string]any{"hooks": map[string]any{"PreToolUse": events["PreToolUse"]}})
	if len(hooks) == 0 {
		t.Fatalf("%s has no mcp_tool hook; this test is checking nothing", pluginHooksPath)
	}
	for _, h := range hooks {
		input, _ := h["input"].(map[string]any)
		if got := input["agent_id"]; got != "${agent_id}" {
			t.Errorf("mcp_tool hook input agent_id = %v, want \"${agent_id}\"", got)
		}
	}
}

// TestLivePluginReminderAfterSubagent runs one real headless Claude Code
// session per arm: a subagent writes one.txt, then the main session writes
// two.txt, with the real `onsetter serve` behind the plugin's own hook wiring.
// It spends real model calls, so it only runs when ONSETTER_LIVE_CLAUDE=1.
//
//   - shipped: hooks/hooks.json as committed. Both writes get the reminder.
//   - no-agent-id: the same without agent_id, which is what the template sent
//     before. Only the subagent gets it. This is the control.
func TestLivePluginReminderAfterSubagent(t *testing.T) {
	if os.Getenv("ONSETTER_LIVE_CLAUDE") != "1" {
		t.Skip("set ONSETTER_LIVE_CLAUDE=1 to run against a real `claude -p` (spends model calls)")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	if v, err := exec.Command(claude, "--version").Output(); err == nil {
		t.Logf("claude --version: %s", strings.TrimSpace(string(v)))
	}
	bin := buildBinary(t)
	for _, arm := range []struct {
		name       string
		sendAgent  bool
		parentNote bool
	}{{"shipped", true, true}, {"no-agent-id", false, false}} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			liveSubagentArm(t, claude, bin, arm.sendAgent, arm.parentNote)
		})
	}
}

func liveSubagentArm(t *testing.T, claude, bin string, sendAgent, parentNote bool) {
	t.Helper()
	const name = "onsetter-subagenttest"
	const reminder = "Subagent reminder body."
	scratch := t.TempDir()
	pluginDir := filepath.Join(scratch, name)
	asked, answers := filepath.Join(scratch, "asked.log"), filepath.Join(scratch, "answers.log")
	work := t.TempDir()
	mkdir(t, filepath.Join(work, ".git"))
	write(t, filepath.Join(work, "CLAUDE.md"), "```ask\nin: *.txt\n\n"+reminder+"\n```\n")

	root := readPluginHooks(t)
	events, _ := root["hooks"].(map[string]any)
	delete(events, "SessionStart") // fetches a release binary; this test brings its own
	for _, h := range mcpToolHooks(t, root) {
		h["server"] = "plugin:" + name + ":onsetter"
		if !sendAgent {
			input, _ := h["input"].(map[string]any)
			delete(input, "agent_id")
		}
	}
	for rel, v := range map[string]any{
		".claude-plugin/plugin.json": map[string]any{"name": name, "version": "0.0.0", "description": "onsetter's hook wiring with both directions logged"},
		"hooks/hooks.json":           root,
		".mcp.json": map[string]any{"mcpServers": map[string]any{"onsetter": map[string]any{
			"command": "/bin/sh",
			"args":    []any{"-c", `tee -a "$2" | "$1" serve | tee -a "$3"`, "sh", bin, asked, answers},
			"env":     map[string]any{"XDG_CACHE_HOME": filepath.Join(scratch, "cache")},
		}}},
	} {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(pluginDir, rel)
		mkdir(t, filepath.Dir(path))
		write(t, path, string(data))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude,
		"-p", "Do these two steps in order. Step 1: start one general-purpose subagent in the foreground, not in the background, and have it use the Write tool exactly once to create one.txt in the current directory with the content ok. Wait for it to finish. Step 2: yourself, without a subagent, use the Write tool exactly once to create two.txt in the current directory with the content ok. Then stop.",
		"--plugin-dir", pluginDir,
		"--setting-sources", "project",
		"--model", "haiku",
		"--allowedTools", "Write,Agent,Task",
		"--permission-mode", "acceptEdits",
		"--no-session-persistence",
	)
	cmd.Dir = work
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("claude: %v\n%s", err, out)
	}

	// Pair each hook call with its answer by JSON-RPC id.
	type message struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Arguments struct {
				AgentID  *string `json:"agent_id"`
				FilePath string  `json:"file_path"`
			} `json:"arguments"`
		} `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	read := func(path string) (msgs []message) {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		lines := bufio.NewScanner(f)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var m message
			if json.Unmarshal(lines.Bytes(), &m) == nil {
				msgs = append(msgs, m)
			}
		}
		return msgs
	}
	noted := map[string]bool{}
	for _, m := range read(answers) {
		noted[string(m.ID)] = strings.Contains(string(m.Result), reminder)
	}
	var order []string
	got := map[string]bool{}
	agent := map[string]*string{}
	for _, m := range read(asked) {
		if m.Method != "tools/call" || m.Params.Arguments.FilePath == "" {
			continue
		}
		file := filepath.Base(m.Params.Arguments.FilePath)
		order = append(order, file)
		got[file], agent[file] = noted[string(m.ID)], m.Params.Arguments.AgentID
		t.Logf("%s: agent_id=%q reminder=%v", file, deref(agent[file]), got[file])
	}
	if strings.Join(order, " ") != "one.txt two.txt" {
		t.Fatalf("writes were %v, want one.txt then two.txt, so this arm measured nothing\n%s", order, out)
	}
	if sendAgent {
		if id := agent["one.txt"]; id == nil || *id == "" || strings.Contains(*id, "${") {
			t.Fatalf("one.txt's agent_id = %q: a subagent didn't write it, or the id wasn't substituted", deref(id))
		}
		if id := agent["two.txt"]; id != nil && *id != "" {
			t.Errorf("two.txt's agent_id = %q, want it blank for the main session", *id)
		}
	}
	if !got["one.txt"] {
		t.Error("the subagent was not shown the reminder")
	}
	if got["two.txt"] != parentNote {
		t.Errorf("the main session was shown the reminder = %v, want %v", got["two.txt"], parentNote)
	}
}

// A server that dies with a batch of subagents' first calls in flight gets
// all of them back as retries. Each agent's first call journals every
// reminder it was shown, so the oldest entry can sit well behind the newest.
func TestServeRetryOfABurstOfSubagentsLosesNoReminder(t *testing.T) {
	const agents, reminders = 20, 30
	target := retryRepo(t)
	var asks strings.Builder
	for i := range reminders {
		fmt.Fprintf(&asks, "```ask\nin: a.md\n\nReminder %02d.\n```\n\n", i)
	}
	write(t, filepath.Join(filepath.Dir(target), "CLAUDE.md"), asks.String())

	round := func() (got []string) {
		c := restartableServer(t).Client()
		for i := range agents {
			got = append(got, agentEdit(t, c, fmt.Sprintf("agent%d", i), target, fmt.Sprintf("toolu_%024d", i)))
		}
		return got
	}
	first, retried := round(), round()
	for i := range first {
		if !strings.Contains(first[i], "Reminder 29.") {
			t.Fatalf("agent %d's first attempt should carry every reminder:\n%s", i, first[i])
		}
		if retried[i] != first[i] {
			t.Errorf("agent %d's retry answered differently from its lost first attempt:\n%s", i, retried[i])
		}
	}
}
