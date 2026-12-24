package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/justinstimatze/onsetter/ask"
	"github.com/justinstimatze/onsetter/internal/discover"
	"github.com/justinstimatze/onsetter/internal/embed"
	"github.com/justinstimatze/onsetter/internal/session"
)

// payload is the hook call as Claude Code presents it on stdin: a PreToolUse,
// or the PostCompact that dispatch answers by re-arming reminders.
type payload struct {
	SessionID string `json:"session_id"`
	// AgentID is set when a subagent made the call, or was the one compacted.
	// SessionID is its parent's. Blank means the main session.
	AgentID  string `json:"agent_id"`
	Event    string `json:"hook_event_name"`
	ToolName string `json:"tool_name"`
	// ToolUseID names one tool call, so a retried attempt carries the same
	// one. Only serve sets it: Claude Code retries mcp_tool hooks and never
	// command hooks, and a session wired both ways runs both transports for
	// one tool call under one id, which read from stdin here would make the
	// second transport look like a retry of the first.
	ToolUseID string `json:"-"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		FilePath  string `json:"file_path"`
		Content   string `json:"content"`    // Write
		NewString string `json:"new_string"` // Edit
		OldString string `json:"old_string"` // Edit
		Command   string `json:"command"`    // Bash
	} `json:"tool_input"`
}

// out is the only response shape onsetter ever emits. PreToolUse is the one
// event that accepts additionalContext. A sibling project shipped a PreCompact
// hook using this field, where it is not supported, and the block silently
// failed schema validation on the first real compaction. Emitting from exactly
// one place means that class of mistake has one place to be wrong.
//
// PermissionDecision/PermissionDecisionReason are set only when a matched
// ask in this batch carries block: true — every other call leaves both at
// their zero value and omitempty drops them, so an ordinary advisory firing
// is byte-identical to what onsetter emitted before block: existed.
type out struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		AdditionalContext        string `json:"additionalContext"`
		PermissionDecision       string `json:"permissionDecision,omitempty"`
		PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
	} `json:"hookSpecificOutput"`
}

// hit is one ask reached for this edit, plus how many times its occurrence
// key has already fired this session — 0 for a first firing, a reminder, or
// an always: ask, which never gets a marker at all.
type hit struct {
	ask.CascadeHit
	priorCount int
}

// cmdHook is the CLI transport: read stdin, dispatch, write stdout, exit 0
// no matter what. One hook standing in front of every Write and Edit is a
// single point of failure, and the only acceptable failure here is the
// silent, harmless kind — os.Exit(0) is correct for a process that dies
// with this call anyway.
func cmdHook() error {
	defer func() {
		if r := recover(); r != nil {
			os.Exit(0)
		}
	}()

	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return nil
	}
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}

	o, err := dispatch(p, discover.Asks)
	if err != nil || o == nil {
		return nil
	}
	enc := json.NewEncoder(os.Stdout)
	_ = enc.Encode(o)
	return nil
}

// dispatch is the transport-agnostic core, shared by cmdHook (stdin JSON in,
// stdout JSON out, dies with the process on a panic) and onsetter serve's
// MCP tool handler (structured args in, a CallToolResult out, recovered
// per-call by mcp-go's own WithRecovery middleware so one bad call never
// takes the server down). Neither caller's panic policy belongs in here —
// dispatch itself never recovers, so both callers stay free to apply their
// own.
//
// findAsks is the discovery seam: cmdHook passes discover.Asks directly
// (a fresh process gains nothing from an in-memory cache); serve passes its
// own Warm-backed lookup, so this function never needs to know caching
// exists on either side of it.
func dispatch(p payload, findAsks func(string) ([]*ask.Ask, []error)) (*out, error) {
	if p.Event == "PostCompact" {
		// No output: PostCompact accepts no additionalContext, and the next
		// edit a reminder governs is where it belongs anyway.
		session.Open(p.SessionID).Rearm(p.AgentID)
		return nil, nil
	}
	if p.ToolName == "Bash" {
		recordBashTouches(p)
		return nil, nil
	}

	isRead := p.ToolName == "Read"
	content := p.ToolInput.Content
	if content == "" {
		content = p.ToolInput.NewString
	}
	path := p.ToolInput.FilePath
	if path == "" {
		return nil, nil
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	_, statErr := os.Stat(path)
	exists := statErr == nil

	asks, _ := findAsks(path) // parse errors are lint's job, not the edit's
	if len(asks) == 0 {
		return nil, nil
	}

	// Test-only fault injection (hook_test.go's TestHookRecoversFromARealPanic
	// and serve_test.go's equivalent for the MCP path). Every other test that
	// reaches this point exercises the real dispatch fully but never panics,
	// which proved nothing about either caller's recovery — this env var
	// doesn't exist in any documented interface and a real session will
	// never set it; it's read once, after real parsing and discovery already
	// ran, so the test proves recovery catches a fault mid-dispatch, not
	// just at the entry.
	if os.Getenv("ONSETTER_TEST_PANIC") != "" {
		panic("onsetter: deliberate test panic")
	}

	store := session.Open(p.SessionID)
	// A second attempt at the same tool call (Claude Code retries an mcp_tool
	// hook whose server restarted or dropped) has to see the store as the
	// first attempt did, or it answers about its own earlier self.
	retry := store.Rewind(p.ToolUseID)
	ev := ask.Edit{
		Path: path, New: content, Old: p.ToolInput.OldString,
		Touched: store.Touched(), Exists: exists, IsRead: isRead,
	}
	// The file itself is only read when some ask actually gates on it, so the
	// common path stays one stat and no read.
	for _, r := range asks {
		if len(r.Has) > 0 {
			b, err := os.ReadFile(path)
			if err == nil {
				ev.Disk = string(b)
			}
			break
		}
	}
	// Same principle for the one live embed call: only paid when some ask
	// actually has an evokes: list, and paid once regardless of how many do —
	// they all score against the same edit content. Skipped entirely on a
	// Read: content is always "" there, and lint already rejects on: read +
	// evokes: as a dead combination — this is defense in depth for an
	// unlinted CLAUDE.md, not the primary enforcement.
	for _, r := range asks {
		if isRead {
			break
		}
		if len(r.Evokes) > 0 {
			ev.Evokes = embed.BuildPredicate(content, embed.DefaultBudget)
			break
		}
	}

	// Every ask whose own gate matches seeds the cascade, regardless of
	// whether this exact firing has already been shown this session — that
	// filter runs once below, over the combined direct+cued list, so a
	// citer already asked-and-answered can still cue a target that hasn't
	// been. What Cascade walks is "did the gate match", not "is this new".
	var direct []ask.CascadeHit
	for _, r := range asks {
		res := r.Match(ev)
		if res.OK {
			direct = append(direct, ask.CascadeHit{Ask: r, Matched: res.Matched})
		}
	}
	combined := ask.Cascade(asks, direct)

	// A matched hit (Matched != "") always fires — it's a specific quote in
	// a specific edit, and a repeat of it is a genuinely new occurrence
	// worth a fresh look, not the same already-answered question. It's
	// marked with a running count instead. A reminder / has:-only / cued
	// hit (Matched == "") has nothing to distinguish a repeat from the
	// first firing — the literal same sentence — so it keeps the original
	// suppress-after-first behavior, per agent: a subagent's context isn't
	// its parent's. always: skips tracking for either
	// bucket: for a reminder that's unchanged from before (bypass
	// suppression); for a matched ask it now only means "don't clutter this
	// one with a count," since firing every time is already the default.
	var hits []hit
	var ids []string
	for _, h := range combined {
		if h.Ask.Always {
			hits = append(hits, hit{h, 0})
			continue
		}
		if h.Matched == "" {
			key := session.ReminderKey(h.Ask.ID(), p.AgentID)
			if store.Fired(key) {
				continue
			}
			hits = append(hits, hit{h, 0})
			ids = append(ids, key)
			continue
		}
		key := session.Key(h.Ask.ID(), h.Matched, content)
		hits = append(hits, hit{h, store.Count(key)})
		ids = append(ids, key)
	}
	// After matching, so an edit never counts as having already satisfied an
	// `untouched:` gate about itself. Never for a Read — reading a file is
	// not writing it, and marking it touched would corrupt untouched:'s
	// semantics for every other ask watching that path.
	//
	// The journal entry goes first: see session.Journal for why a crash
	// between the two has to land on that side.
	if !retry {
		touching := ""
		if !isRead && !store.HasTouched(path) {
			touching = path
		}
		store.Journal(p.ToolUseID, ids, touching)
	}
	if !isRead {
		store.Touch(path)
	}
	if len(hits) == 0 {
		return nil, nil
	}
	if !retry {
		store.Record(ids...)
	}

	base, _ := os.Getwd()
	var b strings.Builder
	// Not "check": a check is the thing that blocks by default, and only a
	// block: true ask ever does. Every other ask here still only informs.
	noun := "asks"
	if len(hits) == 1 {
		noun = "ask"
	}
	trigger := "edit"
	if isRead {
		trigger = "read"
	}
	fmt.Fprintf(&b, "onsetter — %d %s for this %s. A repeat is marked, not hidden.\n", len(hits), noun, trigger)
	// A hit only ever denies when it's a genuine, uncued match: block: true
	// requires added:/removed: at parse time (ask.parseBlock), and Match sets
	// Matched from whichever gate ran first, added/removed before when:/
	// evokes: — so a non-empty Matched on a block: true ask always reflects
	// the added/removed text, never a cued reach-through (Cascade never sets
	// Matched on a cued hit) and never a bare when:-only reminder (block:
	// true can't parse without added:/removed: in the first place).
	var blockReasons []string
	for _, h := range hits {
		gate := "no content gate"
		switch {
		case h.Matched != "":
			gate = fmt.Sprintf("matched %q", h.Matched)
		case h.Via != nil:
			gate = fmt.Sprintf("cued by %s", h.Via.Where(base))
		}
		if h.priorCount > 0 {
			gate += fmt.Sprintf(" (asked %d× already this session)", h.priorCount)
		}
		if h.Ask.Always {
			gate += " · always"
		}
		if h.Ask.Block && h.Matched != "" {
			gate += " · blocks"
			blockReasons = append(blockReasons, h.Ask.Body)
		}
		fmt.Fprintf(&b, "\n▸ %s · %s\n%s\n", h.Ask.Where(base), gate, h.Ask.Body)
	}
	b.WriteString("\nTo retire one, delete its block from the file named above.")

	var o out
	o.HookSpecificOutput.HookEventName = "PreToolUse"
	if len(blockReasons) > 0 {
		o.HookSpecificOutput.PermissionDecision = "deny"
		o.HookSpecificOutput.PermissionDecisionReason = strings.Join(blockReasons, "\n\n")
	}
	o.HookSpecificOutput.AdditionalContext = b.String()
	return &o, nil
}
