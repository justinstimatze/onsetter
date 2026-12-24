package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A reminder is shown once because after that its sentence is in context. A
// compaction ends that, so the next edit it governs shows it again — once.
// The inspection beside it keeps its count, which a compaction says nothing
// about.
func TestServePostCompactShowsAReminderAgain(t *testing.T) {
	target := retryRepo(t)
	c := restartableServer(t).Client()
	edit := func() string {
		return injected(t, callHook(t, c, map[string]any{
			"session_id": "compacted", "tool_name": "Write", "file_path": target, "content": "has a TODO here",
		}))
	}

	if got := edit(); !strings.Contains(got, "Reminder body.") {
		t.Fatalf("first edit did not show the reminder:\n%s", got)
	}
	if got := edit(); strings.Contains(got, "Reminder body.") {
		t.Fatalf("second edit repeated the reminder with no compaction between:\n%s", got)
	}

	if raw := callHook(t, c, map[string]any{"session_id": "compacted", "hook_event_name": "PostCompact"}); raw != "" {
		t.Errorf("PostCompact got output, which that event has no use for: %s", raw)
	}

	got := edit()
	if !strings.Contains(got, "Reminder body.") {
		t.Errorf("the reminder stayed quiet after a compaction:\n%s", got)
	}
	if !strings.Contains(got, "asked 2× already this session") {
		t.Errorf("the inspection lost its count across the compaction:\n%s", got)
	}
	if got := edit(); strings.Contains(got, "Reminder body.") {
		t.Errorf("one compaction re-armed the reminder more than once:\n%s", got)
	}
}

// The same over the command transport, driven with the payload the hooks
// reference documents for PostCompact.
func TestHookPostCompactShowsAReminderAgain(t *testing.T) {
	bin := buildBinary(t)
	repo, cache := t.TempDir(), t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nin: a.md\n\nReminder body.\n```\n")
	edit := map[string]any{
		"session_id": "s", "hook_event_name": "PreToolUse", "tool_name": "Write",
		"tool_input": map[string]any{"file_path": filepath.Join(repo, "a.md"), "content": "x"},
	}

	if out := run(t, bin, cache, edit); !strings.Contains(out, "Reminder body.") {
		t.Fatalf("first edit did not show the reminder: %q", out)
	}
	if out := run(t, bin, cache, edit); out != "" {
		t.Fatalf("second edit was not silent: %q", out)
	}
	if out := run(t, bin, cache, map[string]any{
		"session_id": "s", "hook_event_name": "PostCompact", "trigger": "auto", "compact_summary": "…",
	}); out != "" {
		t.Errorf("PostCompact wrote output: %q", out)
	}
	if out := run(t, bin, cache, edit); !strings.Contains(out, "Reminder body.") {
		t.Errorf("the reminder stayed quiet after a compaction: %q", out)
	}
}

// The re-arming is only as good as its wiring, and an unwired PostCompact
// fails nothing: reminders just go quiet again.
func TestPluginWiresPostCompact(t *testing.T) {
	events, _ := readPluginHooks(t)["hooks"].(map[string]any)
	hooks := mcpToolHooks(t, map[string]any{"hooks": map[string]any{"PostCompact": events["PostCompact"]}})
	if len(hooks) != 1 {
		t.Fatalf("%s has %d mcp_tool hook(s) on PostCompact, want 1", pluginHooksPath, len(hooks))
	}
	input, _ := hooks[0]["input"].(map[string]any)
	if input["hook_event_name"] != "PostCompact" || input["session_id"] != "${session_id}" || input["agent_id"] != "${agent_id}" {
		t.Errorf("PostCompact input = %v, want the event name, the session id and the agent id", input)
	}
	schema := hookTool().InputSchema.Properties
	for key := range input {
		if _, ok := schema[key]; !ok {
			t.Errorf("hooks.json sends %q, which the hook tool's schema does not declare", key)
		}
	}
}

// TestLivePluginReminderAfterCompaction runs one real headless Claude Code
// session per arm: a Write, a /compact, a second Write, with the real
// `onsetter serve` behind the plugin's own hook wiring. It spends real model
// calls, so it only runs when ONSETTER_LIVE_CLAUDE=1.
//
//   - shipped: hooks/hooks.json as committed. The reminder must reach the
//     session twice, once on each side of the compaction.
//   - unwired: the same without the PostCompact block, which is what the
//     template was before. It must reach the session once. This is the
//     control: without it, "twice" could mean the session id had changed.
func TestLivePluginReminderAfterCompaction(t *testing.T) {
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
		name  string
		wired bool
		want  int
	}{{"shipped", true, 2}, {"unwired", false, 1}} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			liveCompactionArm(t, claude, bin, arm.wired, arm.want)
		})
	}
}

func liveCompactionArm(t *testing.T, claude, bin string, wired bool, want int) {
	t.Helper()
	const name = "onsetter-compacttest"
	const reminder = "Compaction reminder body."
	scratch := t.TempDir()
	pluginDir := filepath.Join(scratch, name)
	answers := filepath.Join(scratch, "answers.log")
	work := t.TempDir()
	mkdir(t, filepath.Join(work, ".git"))
	write(t, filepath.Join(work, "CLAUDE.md"), "```ask\nin: *.txt\n\n"+reminder+"\n```\n")

	root := readPluginHooks(t)
	events, _ := root["hooks"].(map[string]any)
	delete(events, "SessionStart") // fetches a release binary; this test brings its own
	if !wired {
		delete(events, "PostCompact")
	}
	for _, h := range mcpToolHooks(t, root) {
		h["server"] = "plugin:" + name + ":onsetter"
	}
	for rel, v := range map[string]any{
		".claude-plugin/plugin.json": map[string]any{"name": name, "version": "0.0.0", "description": "onsetter's hook wiring with its answers logged"},
		"hooks/hooks.json":           root,
		".mcp.json": map[string]any{"mcpServers": map[string]any{"onsetter": map[string]any{
			"command": "/bin/sh",
			"args":    []any{"-c", `"$1" serve | tee -a "$2"`, "sh", bin, answers},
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
	cmd := exec.CommandContext(ctx, claude, "-p",
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--plugin-dir", pluginDir,
		"--setting-sources", "project",
		"--model", "haiku",
		"--allowedTools", "Write",
		"--permission-mode", "acceptEdits",
		"--no-session-persistence",
	)
	cmd.Dir = work
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// One prompt per finished turn. Sent all at once, the later ones are
	// steered into the first turn and the second Write lands before the
	// compaction it is supposed to follow.
	prompts := []string{
		"Use the Write tool exactly once to create one.txt in the current directory with the content ok. Then stop.",
		"/compact",
		"Use the Write tool exactly once to create two.txt in the current directory with the content ok. Then stop.",
	}
	next := func() {
		if len(prompts) == 0 {
			_ = stdin.Close()
			return
		}
		line, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompts[0]}})
		if err != nil {
			t.Fatal(err)
		}
		prompts = prompts[1:]
		_, _ = stdin.Write(append(line, '\n'))
	}
	next()
	var out strings.Builder
	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		out.WriteString(line)
		var msg struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &msg) == nil && msg.Type == "result" {
			next()
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("claude: %v\n%s", err, out.String())
	}

	for _, f := range []string{"one.txt", "two.txt"} {
		if _, err := os.Stat(filepath.Join(work, f)); err != nil {
			t.Fatalf("%s was not written, so this arm measured nothing\n%s", f, out.String())
		}
	}
	if !strings.Contains(out.String(), `"compact_boundary"`) {
		t.Fatalf("the session never compacted, so this arm measured nothing\n%s", out.String())
	}
	log, _ := os.ReadFile(answers)
	t.Logf("reminder sent %d time(s)", strings.Count(string(log), reminder))
	if got := strings.Count(string(log), reminder); got != want {
		t.Errorf("the reminder was sent %d time(s), want %d\nanswers:\n%s", got, want, log)
	}
}
