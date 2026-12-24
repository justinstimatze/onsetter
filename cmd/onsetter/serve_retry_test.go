package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcptest"
	"github.com/mark3labs/mcp-go/server"

	"github.com/justinstimatze/onsetter/internal/discover"
)

// Claude Code 2.1.354 retries an mcp_tool hook when its server restarts or
// its connection drops, so one tool call can reach the hook tool twice. The
// first attempt may have done all its work and lost only the reply. These
// tests stand in for that: the first reply is thrown away, the server is
// replaced by a fresh one over the same session store (a restart keeps the
// disk and loses the memory), and the second reply is the only one the
// model would ever see.

// restartableServer starts a server over a session store the caller owns, so
// two of them in one test share it the way a restarted server shares the
// real cache directory.
func restartableServer(t *testing.T) *mcptest.Server {
	t.Helper()
	s := mcptest.NewUnstartedServer(t)
	s.AddServerOptions(server.WithRecovery())
	s.AddTool(hookTool(), hookToolHandler(discover.NewWarm()))
	if err := s.Start(t.Context()); err != nil {
		t.Fatalf("start test server: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// retryRepo is one repo holding a reminder (path gate only), an inspection
// (content gate) and an untouched: ask about the file being written — the
// three shapes whose answer depends on what the session store already holds.
func retryRepo(t *testing.T) (target string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), strings.Join([]string{
		"```ask", "in: a.md", "", "Reminder body.", "```", "",
		"```ask", "when: TODO", "", "Inspection body.", "```", "",
		"```ask", "in: a.md", "untouched: a.md", "always: true", "", "Untouched body.", "```", "",
	}, "\n"))
	target = filepath.Join(repo, "a.md")
	write(t, target, "x")
	return target
}

func injected(t *testing.T, raw string) string {
	t.Helper()
	if raw == "" {
		return ""
	}
	var o out
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatalf("result is not the onsetter out{} shape: %v\n%s", err, raw)
	}
	return o.HookSpecificOutput.AdditionalContext
}

func TestServeRetryOfOneToolCallGetsTheSameAnswer(t *testing.T) {
	target := retryRepo(t)
	args := map[string]any{
		"session_id": "retry", "tool_name": "Write", "tool_use_id": "toolu_one",
		"file_path": target, "content": "has a TODO here",
	}

	first := callHook(t, restartableServer(t).Client(), args) // this reply is the one that gets lost
	second := callHook(t, restartableServer(t).Client(), args)

	if first == "" {
		t.Fatal("first attempt fired nothing; this test is checking nothing")
	}
	if second != first {
		t.Errorf("the retry answered differently from the attempt whose reply was lost\nfirst:\n%s\n\nretry:\n%s", injected(t, first), injected(t, second))
	}
	for _, body := range []string{"Reminder body.", "Inspection body.", "Untouched body."} {
		if !strings.Contains(injected(t, second), body) {
			t.Errorf("retry dropped %q, so the model never sees it", body)
		}
	}
	if strings.Contains(injected(t, second), "already this session") {
		t.Errorf("retry counted its own lost attempt as an earlier firing:\n%s", injected(t, second))
	}

	// The retry must not count twice either: the next real call sees one
	// prior firing of the inspection, not two.
	args["tool_use_id"] = "toolu_two"
	third := injected(t, callHook(t, restartableServer(t).Client(), args))
	if !strings.Contains(third, "asked 1× already this session") {
		t.Errorf("after one tool call and its retry, the next call should see exactly one prior firing:\n%s", third)
	}
}

// Two tool calls that happen to be the same edit are two occurrences: the
// second is a real repeat and says so, and its reminder stays suppressed.
func TestServeTwoDifferentToolCallsStillCountAsTwo(t *testing.T) {
	target := retryRepo(t)
	args := map[string]any{
		"session_id": "two-calls", "tool_name": "Write", "tool_use_id": "toolu_one",
		"file_path": target, "content": "has a TODO here",
	}
	first := injected(t, callHook(t, restartableServer(t).Client(), args))
	args["tool_use_id"] = "toolu_two"
	second := injected(t, callHook(t, restartableServer(t).Client(), args))

	if !strings.Contains(first, "Reminder body.") || !strings.Contains(first, "Untouched body.") {
		t.Fatalf("first call should carry the reminder and the untouched: ask:\n%s", first)
	}
	if strings.Contains(second, "Reminder body.") {
		t.Errorf("a different tool call repeated a reminder already shown:\n%s", second)
	}
	if strings.Contains(second, "Untouched body.") {
		t.Errorf("a different tool call saw a.md as untouched after the first call wrote it:\n%s", second)
	}
	if !strings.Contains(second, "asked 1× already this session") {
		t.Errorf("a different tool call making the same edit should be marked a repeat:\n%s", second)
	}
}

// A payload with no id is what every Claude Code before the template passed
// one sends, and what a template nobody substituted would send as a literal.
// Neither can name a tool call, so each call stands alone, as before.
func TestServeCallsWithNoUsableIDAreNeverTreatedAsRetries(t *testing.T) {
	for name, id := range map[string]any{
		"absent":        nil,
		"empty":         "",
		"unsubstituted": "${tool_use_id}",
	} {
		t.Run(name, func(t *testing.T) {
			target := retryRepo(t)
			args := map[string]any{
				"session_id": "no-id", "tool_name": "Write",
				"file_path": target, "content": "has a TODO here",
			}
			if id != nil {
				args["tool_use_id"] = id
			}
			first := injected(t, callHook(t, restartableServer(t).Client(), args))
			second := injected(t, callHook(t, restartableServer(t).Client(), args))

			if !strings.Contains(first, "Reminder body.") {
				t.Fatalf("first call should carry the reminder:\n%s", first)
			}
			if strings.Contains(second, "Reminder body.") {
				t.Errorf("second call repeated the reminder, so it was taken for a retry:\n%s", second)
			}
			if !strings.Contains(second, "asked 1× already this session") {
				t.Errorf("second call should be marked a repeat:\n%s", second)
			}
		})
	}
}

// A retried Read is the same hazard with a different trigger, and a retried
// call that fired nothing has to stay silent rather than invent an answer.
func TestServeRetryOfAReadAndOfASilentCall(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nin: a.md\non: read\n\nRead body.\n```\n")
	target := filepath.Join(repo, "a.md")
	write(t, target, "x")
	other := filepath.Join(repo, "b.md")
	write(t, other, "x")

	read := map[string]any{"session_id": "r", "tool_name": "Read", "tool_use_id": "toolu_read", "file_path": target}
	first := callHook(t, restartableServer(t).Client(), read)
	second := callHook(t, restartableServer(t).Client(), read)
	if !strings.Contains(injected(t, first), "Read body.") {
		t.Fatalf("first Read should fire:\n%s", first)
	}
	if second != first {
		t.Errorf("retried Read answered differently:\nfirst: %s\nretry: %s", first, second)
	}

	silent := map[string]any{"session_id": "r", "tool_name": "Write", "tool_use_id": "toolu_silent", "file_path": other, "content": "x"}
	for i := range 2 {
		if got := callHook(t, restartableServer(t).Client(), silent); got != "" {
			t.Errorf("attempt %d of a call no ask is about should be silent, got:\n%s", i+1, got)
		}
	}
}

// The template is the only thing that hands the server an id, and the tool's
// schema is what describes the input to a client: an input key the schema
// lacks, or a tool_use_id the template stops sending, turns the retry
// handling off without failing anything else.
func TestPluginMCPToolHookSendsTheToolUseID(t *testing.T) {
	events, _ := readPluginHooks(t)["hooks"].(map[string]any)
	hooks := mcpToolHooks(t, map[string]any{"hooks": map[string]any{"PreToolUse": events["PreToolUse"]}})
	if len(hooks) == 0 {
		t.Fatalf("%s has no mcp_tool hook; this test is checking nothing", pluginHooksPath)
	}
	schema := hookTool().InputSchema.Properties
	for _, h := range hooks {
		input, _ := h["input"].(map[string]any)
		if got := input["tool_use_id"]; got != "${tool_use_id}" {
			t.Errorf("mcp_tool hook input tool_use_id = %v, want \"${tool_use_id}\"", got)
		}
		for key := range input {
			if _, ok := schema[key]; !ok {
				t.Errorf("hooks.json sends %q, which the hook tool's schema does not declare", key)
			}
		}
	}
}
