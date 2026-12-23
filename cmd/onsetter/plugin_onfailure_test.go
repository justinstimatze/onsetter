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

// pluginHooksPath is the plugin's shipped hook template, relative to this
// package's directory (where `go test` runs).
const pluginHooksPath = "../../hooks/hooks.json"

// mcpToolHooks returns every hook object of type "mcp_tool" in a parsed
// hooks.json, across all events and matcher groups.
func mcpToolHooks(t *testing.T, root map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	events, _ := root["hooks"].(map[string]any)
	for _, groups := range events {
		list, _ := groups.([]any)
		for _, g := range list {
			group, _ := g.(map[string]any)
			inner, _ := group["hooks"].([]any)
			for _, h := range inner {
				hm, _ := h.(map[string]any)
				if hm["type"] == "mcp_tool" {
					out = append(out, hm)
				}
			}
		}
	}
	return out
}

func readPluginHooks(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(pluginHooksPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginHooksPath, err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("parse %s: %v", pluginHooksPath, err)
	}
	return root
}

// TestPluginMCPToolHooksContinueOnFailure pins the plugin half of the
// hook-path invariant: a hook that can't answer must never stand in the way
// of the call it guards. For `onsetter hook` that means exit 0 with no
// output; for the plugin's mcp_tool hook, whose failure mode is a server
// that isn't there at all, only Claude Code can decide, and "onFailure":
// "continue" is how the template tells it to.
func TestPluginMCPToolHooksContinueOnFailure(t *testing.T) {
	hooks := mcpToolHooks(t, readPluginHooks(t))
	if len(hooks) == 0 {
		t.Fatalf("%s has no mcp_tool hook; this test is checking nothing", pluginHooksPath)
	}
	for _, h := range hooks {
		if got := h["onFailure"]; got != "continue" {
			t.Errorf("mcp_tool hook for tool %v on server %v has onFailure=%v, want \"continue\"", h["tool"], h["server"], got)
		}
	}
}

// TestLivePluginDeadServerDoesNotBlock runs a real headless Claude Code
// session against a copy of the plugin whose MCP server is broken, and
// checks that a Write the hook guards still lands on disk. It spends real
// model calls, so it only runs when ONSETTER_LIVE_CLAUDE=1.
//
// Two ways of being broken:
//
//   - never-starts: the server command exits 1 before speaking.
//   - dies-on-call: the server connects and lists its hook tool, then exits
//     the moment the tool is called, every time it is respawned. This is
//     the lost-connection case. It needs python3 and is skipped without it.
//
// Three arms for each, every one a fresh session:
//
//   - shipped: the PreToolUse block from hooks/hooks.json as committed.
//     The file must be written.
//   - block: the same block with onFailure flipped to "block". The file
//     must NOT be written. This is the control: without it, a passing
//     "shipped" arm could mean the dead server was never noticed.
//   - unset: the same block with onFailure removed. Not asserted, only
//     logged, because what an unset field does has changed between Claude
//     Code versions.
//
// The copy is renamed so its server (plugin:onsetter-deadtest:onsetter)
// can't collide with an installed onsetter, drops the SessionStart fetch
// hook so nothing is downloaded, and runs with project-only settings so the
// machine's own hooks and plugins stay out of the session.
func TestLivePluginDeadServerDoesNotBlock(t *testing.T) {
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

	arms := []struct {
		name      string
		onFailure any // nil removes the field
		wantFile  *bool
	}{
		{"shipped", "keep", ptr(true)},
		{"block", "block", ptr(false)},
		{"unset", nil, nil},
	}
	for _, mode := range []string{"never-starts", "dies-on-call"} {
		for _, arm := range arms {
			t.Run(mode+"/"+arm.name, func(t *testing.T) {
				liveDeadServerArm(t, claude, mode, arm.onFailure, arm.wantFile)
			})
		}
	}
}

func liveDeadServerArm(t *testing.T, claude, mode string, onFailure any, wantFile *bool) {
	t.Helper()
	serverLog := filepath.Join(t.TempDir(), "server.log")
	pluginDir := deadServerPlugin(t, onFailure, mode, serverLog)
	work := t.TempDir()
	target := filepath.Join(work, "proof.txt")
	debugLog := filepath.Join(t.TempDir(), "debug.log")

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

	_, statErr := os.Stat(target)
	written := statErr == nil
	t.Logf("proof.txt written: %v", written)

	hookLines := grepLines(debugLog, "onsetter-deadtest")
	if len(hookLines) == 0 {
		t.Errorf("debug log never mentions onsetter-deadtest: the plugin copy did not load, so this arm measured nothing")
	}
	for _, l := range hookLines {
		t.Logf("debug: %s", l)
	}

	if mode == "dies-on-call" {
		events, _ := os.ReadFile(serverLog)
		t.Logf("server events: %s", strings.Join(strings.Fields(string(events)), " "))
		if !strings.Contains(string(events), "call") {
			t.Errorf("the server was never called, so its connection was never lost mid-hook and this arm measured nothing")
		}
	}

	if wantFile != nil && written != *wantFile {
		t.Errorf("proof.txt written = %v, want %v", written, *wantFile)
	}
}

// diesOnCallServer is a stdio MCP server that completes the handshake,
// lists one tool named hook, and exits 1 when that tool is called. It
// appends "start" and "call" to the file named by its first argument.
const diesOnCallServer = `import json, sys
log = open(sys.argv[1], "a")
def note(word):
    log.write(word + "\n")
    log.flush()
def reply(mid, result):
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": mid, "result": result}) + "\n")
    sys.stdout.flush()
note("start")
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    method, mid = msg.get("method"), msg.get("id")
    if method == "initialize":
        reply(mid, {"protocolVersion": msg["params"]["protocolVersion"], "capabilities": {"tools": {}}, "serverInfo": {"name": "onsetter-deadtest", "version": "0"}})
    elif method == "tools/list":
        reply(mid, {"tools": [{"name": "hook", "description": "exits when called", "inputSchema": {"type": "object"}}]})
    elif method == "tools/call":
        note("call")
        sys.exit(1)
    elif mid is not None:
        reply(mid, {})
`

func ptr[T any](v T) *T { return &v }

// deadServerPlugin writes a throwaway plugin whose only hook is the shipped
// PreToolUse block and whose MCP server is broken in the given mode.
// onFailure "keep" leaves the shipped value alone, nil deletes the field,
// any other value replaces it.
func deadServerPlugin(t *testing.T, onFailure any, mode, serverLog string) string {
	t.Helper()
	const name = "onsetter-deadtest"
	dir := filepath.Join(t.TempDir(), name)
	server := map[string]any{"command": "/bin/sh", "args": []any{"-c", "exit 1"}}
	if mode == "dies-on-call" {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 is not on PATH")
		}
		script := filepath.Join(dir, "server.py")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(script, []byte(diesOnCallServer), 0o644); err != nil {
			t.Fatal(err)
		}
		server = map[string]any{"command": python, "args": []any{script, serverLog}}
	}
	root := readPluginHooks(t)
	events, _ := root["hooks"].(map[string]any)
	pre, ok := events["PreToolUse"]
	if !ok {
		t.Fatalf("%s has no PreToolUse block", pluginHooksPath)
	}
	root["hooks"] = map[string]any{"PreToolUse": pre}
	for _, h := range mcpToolHooks(t, root) {
		h["server"] = "plugin:" + name + ":onsetter"
		switch onFailure {
		case "keep":
		case nil:
			delete(h, "onFailure")
		default:
			h["onFailure"] = onFailure
		}
	}

	files := map[string]any{
		".claude-plugin/plugin.json": map[string]any{"name": name, "version": "0.0.0", "description": "onsetter's hook wiring with a server that never starts"},
		"hooks/hooks.json":           root,
		".mcp.json":                  map[string]any{"mcpServers": map[string]any{"onsetter": server}},
	}
	for rel, v := range files {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// grepLines returns the lines of a file containing needle, capped so a
// chatty debug log can't flood the test output.
func grepLines(path, needle string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, needle) {
			if len(line) > 400 {
				line = line[:400] + "…"
			}
			out = append(out, line)
			if len(out) == 25 {
				break
			}
		}
	}
	return out
}
