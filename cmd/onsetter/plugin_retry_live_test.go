package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLivePluginRetryAfterLostReply runs a real headless Claude Code session
// against a copy of the plugin whose server is the real `onsetter serve`
// behind a proxy that loses one reply: on the first hook call it lets
// onsetter do all its work, throws the answer away and exits, so Claude Code
// sees a dropped connection. Its changelog for 2.1.354 says mcp_tool hooks
// are retried when their server restarts or its connection drops; whether
// this particular loss is one it retries is the version's to decide, so an
// arm where the hook was called only once checks what it can and then skips
// rather than fails. It spends real model calls, so it only runs when
// ONSETTER_LIVE_CLAUDE=1. ONSETTER_LIVE_KEEP_DEBUG names a directory to keep
// each arm's Claude Code debug log in.
//
// The ask in the session is a reminder, the shape that goes silent once it
// has been recorded as shown. Two arms, each a fresh session:
//
//   - shipped: hooks/hooks.json as committed, which sends tool_use_id. The
//     retry must arrive with the same toolu_ id as the first attempt and
//     its answer must carry the reminder.
//   - no-id: the same block with tool_use_id removed from the input, which
//     is what the template sent before. The retry's answer must NOT carry
//     the reminder. This is the control: without it a passing "shipped"
//     arm could mean the first attempt never recorded anything.
func TestLivePluginRetryAfterLostReply(t *testing.T) {
	if os.Getenv("ONSETTER_LIVE_CLAUDE") != "1" {
		t.Skip("set ONSETTER_LIVE_CLAUDE=1 to run against a real `claude -p` (spends model calls)")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}
	if v, err := exec.Command(claude, "--version").Output(); err == nil {
		t.Logf("claude --version: %s", strings.TrimSpace(string(v)))
	}
	bin := buildBinary(t)

	for _, arm := range []struct {
		name     string
		sendID   bool
		wantNote bool
	}{
		{"shipped", true, true},
		{"no-id", false, false},
	} {
		t.Run(arm.name, func(t *testing.T) {
			liveLostReplyArm(t, claude, python, bin, arm.sendID, arm.wantNote)
		})
	}
}

// lostReplyProxy sits between Claude Code and `onsetter serve`. It forwards
// every line both ways and appends one JSON line per hook call and per hook
// answer to its log. The first hook answer of the proxy's first life is
// logged as dropped and never forwarded; the proxy exits instead. A marker
// file tells the respawned proxy that its one loss is already spent.
//
// argv: log, marker, onsetter binary, XDG_CACHE_HOME for the server.
const lostReplyProxy = `import json, os, subprocess, sys, threading
log_path, marker, binary, cache = sys.argv[1:5]
lock = threading.Lock()
def note(obj):
    with lock:
        with open(log_path, "a") as f:
            f.write(json.dumps(obj) + "\n")
env = dict(os.environ, XDG_CACHE_HOME=cache)
child = subprocess.Popen([binary, "serve"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
losing = {"id": None}
def pump_out():
    for raw in child.stdout:
        try:
            msg = json.loads(raw)
        except ValueError:
            msg = {}
        if "result" in msg and "content" in (msg.get("result") or {}):
            text = "".join(c.get("text", "") for c in msg["result"]["content"])
            if losing["id"] is not None and msg.get("id") == losing["id"]:
                note({"event": "answer", "dropped": True, "text": text})
                os._exit(1)
            note({"event": "answer", "dropped": False, "text": text})
        sys.stdout.buffer.write(raw)
        sys.stdout.buffer.flush()
threading.Thread(target=pump_out, daemon=True).start()
for raw in sys.stdin.buffer:
    try:
        msg = json.loads(raw)
    except ValueError:
        msg = {}
    if msg.get("method") == "tools/call":
        args = (msg.get("params") or {}).get("arguments") or {}
        note({"event": "call", "tool_use_id": args.get("tool_use_id"), "tool_name": args.get("tool_name")})
        if not os.path.exists(marker):
            open(marker, "w").close()
            losing["id"] = msg.get("id")
    child.stdin.write(raw)
    child.stdin.flush()
`

func liveLostReplyArm(t *testing.T, claude, python, bin string, sendID, wantNote bool) {
	t.Helper()
	const name = "onsetter-retrytest"
	const reminder = "Retry reminder body."
	scratch := t.TempDir()
	proxyLog := filepath.Join(scratch, "proxy.log")
	debugLog := filepath.Join(scratch, "debug.log")
	pluginDir := filepath.Join(scratch, name)
	script := filepath.Join(pluginDir, "proxy.py")

	work := t.TempDir()
	mkdir(t, filepath.Join(work, ".git"))
	write(t, filepath.Join(work, "CLAUDE.md"), "```ask\nin: proof.txt\n\n"+reminder+"\n```\n")

	root := readPluginHooks(t)
	events, _ := root["hooks"].(map[string]any)
	pre, ok := events["PreToolUse"]
	if !ok {
		t.Fatalf("%s has no PreToolUse block", pluginHooksPath)
	}
	root["hooks"] = map[string]any{"PreToolUse": pre}
	for _, h := range mcpToolHooks(t, root) {
		h["server"] = "plugin:" + name + ":onsetter"
		h["timeout"] = 30 // room for a respawn; the shipped 5s is tuned for a warm server
		if !sendID {
			input, _ := h["input"].(map[string]any)
			delete(input, "tool_use_id")
		}
	}
	server := map[string]any{"command": python, "args": []any{
		script, proxyLog, filepath.Join(scratch, "lost-one"), bin, filepath.Join(scratch, "cache"),
	}}
	files := map[string]any{
		".claude-plugin/plugin.json": map[string]any{"name": name, "version": "0.0.0", "description": "onsetter's hook wiring behind a proxy that loses one reply"},
		"hooks/hooks.json":           root,
		".mcp.json":                  map[string]any{"mcpServers": map[string]any{"onsetter": server}},
	}
	for rel, v := range files {
		path := filepath.Join(pluginDir, rel)
		mkdir(t, filepath.Dir(path))
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, string(data))
	}
	write(t, script, lostReplyProxy)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude,
		"-p", "Use the Write tool exactly once to create the file proof.txt in the current directory with the content ok. Do not use any other tool. If the Write is refused, stop and say so.",
		"--plugin-dir", pluginDir,
		"--setting-sources", "project",
		"--model", "haiku",
		"--allowedTools", "Write",
		"--permission-mode", "acceptEdits",
		"--no-session-persistence",
		"--debug-file", debugLog,
	)
	cmd.Dir = work
	out, runErr := cmd.CombinedOutput()
	t.Logf("claude exit: %v\nreply: %s", runErr, strings.TrimSpace(string(out)))
	if keep := os.Getenv("ONSETTER_LIVE_KEEP_DEBUG"); keep != "" {
		data, _ := os.ReadFile(debugLog)
		_ = os.WriteFile(filepath.Join(keep, strings.ReplaceAll(t.Name(), "/", "_")+".debug.log"), data, 0o600)
	}
	for _, l := range grepLines(debugLog, name) {
		t.Logf("debug: %s", l)
	}

	type event struct {
		Event     string  `json:"event"`
		ToolUseID *string `json:"tool_use_id"`
		Dropped   bool    `json:"dropped"`
		Text      string  `json:"text"`
	}
	var calls, answers []event
	raw, _ := os.ReadFile(proxyLog)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e event
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		t.Logf("proxy: %s", line)
		switch e.Event {
		case "call":
			calls = append(calls, e)
		case "answer":
			answers = append(answers, e)
		}
	}

	if len(calls) == 0 || len(answers) == 0 || !answers[0].Dropped {
		t.Fatalf("the hook tool was never called and its answer dropped, so this arm measured nothing: calls=%+v answers=%+v", calls, answers)
	}
	if !strings.Contains(answers[0].Text, reminder) {
		t.Fatalf("the first attempt never produced the reminder, so there was nothing for a retry to lose:\n%s", answers[0].Text)
	}
	// Checked before anything about the retry, because it holds on every
	// version: the template's ${tool_use_id} has to reach the server as a
	// real id or the retry handling is switched off.
	if sendID {
		if id := calls[0].ToolUseID; id == nil || !strings.HasPrefix(*id, "toolu_") {
			t.Errorf("tool_use_id did not arrive substituted: %s", deref(id))
		}
	}
	if _, err := os.Stat(filepath.Join(work, "proof.txt")); err != nil {
		t.Errorf("proof.txt was not written: the guarded Write did not go ahead")
	}
	if len(calls) < 2 {
		t.Skipf("Claude Code called the hook once and did not retry after this lost reply, so the retry itself went unmeasured here; the in-process tests in serve_retry_test.go cover it")
	}
	if len(answers) < 2 || answers[1].Dropped {
		t.Fatalf("want one dropped answer then one delivered, got %+v", answers)
	}
	if sendID {
		first, second := calls[0].ToolUseID, calls[1].ToolUseID
		if second == nil || *first != *second {
			t.Errorf("the retry carried a different tool_use_id (%s then %s), so nothing ties it to its first attempt", deref(first), deref(second))
		}
	}
	if got := strings.Contains(answers[1].Text, reminder); got != wantNote {
		t.Errorf("retry's answer carries the reminder = %v, want %v\nanswer: %q", got, wantNote, answers[1].Text)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<absent>"
	}
	return *s
}
