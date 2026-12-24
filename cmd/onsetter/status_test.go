package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runStatus runs bin with args, isolated to an explicit settings path and
// cache dir so a test can never read or touch the real machine's
// ~/.claude/settings.local.json or evokes: cache. HOME is pointed at the same
// temp dir as cache — statusPlugin globs $HOME/.claude/plugins, and without
// this a test run on a machine that has actually installed the onsetter
// plugin would pick up the real one.
func runStatus(t *testing.T, bin, dir, settings, cache string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CLAUDE_SETTINGS="+settings, "XDG_CACHE_HOME="+cache, "HOME="+cache, "GOCOVERDIR="+goCoverDir(t))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestStatusReportsNotWiredWithoutSettings(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json") // never written

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: nothing is wired")
	}
	if !strings.Contains(out, "not found") || !strings.Contains(out, "onsetter install") {
		t.Errorf("wiring section does not say what to do about it:\n%s", out)
	}
}

func TestStatusReportsWiredAfterInstall(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err != nil {
		t.Fatalf("status after install: %v\n%s", err, out)
	}
	if !strings.Contains(out, "wired") {
		t.Errorf("wiring section did not report wired after install:\n%s", out)
	}
	if !strings.Contains(out, "command: ") {
		t.Errorf("wiring section did not echo the registered command:\n%s", out)
	}
}

func TestStatusReportsParseErrors(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nwhen: (unclosed\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: the only block on disk fails to parse")
	}
	if !strings.Contains(out, "parse error") {
		t.Errorf("discovery section does not mention the parse error:\n%s", out)
	}
}

func TestStatusReportsMissingRequiresBinary(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nrequires: definitely-not-a-real-binary-xyz\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: the named binary does not exist")
	}
	if !strings.Contains(out, "MISSING definitely-not-a-real-binary-xyz") {
		t.Errorf("requires: section does not name the missing binary:\n%s", out)
	}
}

func TestStatusReportsFoundRequiresBinary(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nrequires: git\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	// install was never run, so overall status still fails on wiring alone —
	// assert requires: specifically rather than the exit code.
	out, _ := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if !strings.Contains(out, "found   git") {
		t.Errorf("requires: section did not report git as found:\n%s", out)
	}
}

func TestStatusReportsNoEvokesPhrasesCleanly(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nwhen: TODO\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	// install was never run, so overall status still fails on wiring alone —
	// assert the evokes: section specifically rather than the exit code.
	out, _ := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if !strings.Contains(out, "no evokes: phrases") {
		t.Errorf("evokes: section did not report cleanly on an ask with none:\n%s", out)
	}
}

// Where(base) needs base to be absolute to compute a clean relative path —
// dir stays the literal "." most callers type, so status must resolve it
// itself before handing it to Where, or every location prints as an ugly
// absolute path instead of "CLAUDE.md:1".
func TestStatusPrintsACleanLocationForTheDefaultDir(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nrequires: definitely-not-a-real-binary-xyz\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, _ := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if !strings.Contains(out, "MISSING definitely-not-a-real-binary-xyz (CLAUDE.md:1)") {
		t.Errorf("location did not resolve to a clean relative path against \".\":\n%s", out)
	}
	if strings.Contains(out, repo) {
		t.Errorf("output leaked the absolute temp dir path instead of resolving it:\n%s", out)
	}
}

func TestStatusReportsMissingEvokesPhraseWithoutTouchingOllama(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nevokes: committing without asking first\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: the phrase was never warmed")
	}
	if !strings.Contains(out, `MISSING "committing without asking first"`) ||
		!strings.Contains(out, "onsetter warm") {
		t.Errorf("evokes: section does not name the missing phrase or the fix:\n%s", out)
	}
}

// The one test in this file that needs a real embed call: a phrase that has
// actually been warmed should read as warmed, not just as present.
func TestStatusReportsWarmedEvokesPhrase(t *testing.T) {
	bin := buildBinary(t)
	cache := t.TempDir()
	skipUnlessOllama(t, bin, cache)

	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nevokes: committing without asking first\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, cache, "warm", "."); err != nil {
		t.Fatalf("warm: %v\n%s", err, out)
	}

	// install was never run, so overall status still fails on wiring alone —
	// assert the evokes: section specifically rather than the exit code.
	out, _ := runStatus(t, bin, repo, settings, cache, "status", ".")
	if !strings.Contains(out, "1 phrase(s), 1 warmed, 0 missing") {
		t.Errorf("evokes: section did not report the phrase as warmed:\n%s", out)
	}
}

func TestStatusReportsDanglingCue(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\ncues: nowhere-at-all\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: cues: names no ask anywhere")
	}
	if !strings.Contains(out, `MISSING cues: "nowhere-at-all"`) {
		t.Errorf("cues: section does not name the dangling value:\n%s", out)
	}
}

func TestStatusExitsZeroWithAValidCue(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), ""+
		"```ask\nwhen: TODO\ncues: check-token-scope\n\nCiting question.\n```\n\n"+
		"```ask\nname: check-token-scope\nnot-in: **\n\nCued question.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", out, err)
	}

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err != nil {
		t.Fatalf("want exit 0 with a valid name:/cues: pair:\n%v\n%s", err, out)
	}
}

// The sixth silent-failure mode: an on: read ask with no Read wiring to
// ever reach it. install (no --read) leaves the ask unreachable, and
// status should say so rather than exit 0 over a dead ask.
func TestStatusReportsOnReadAskWithReadUnwired(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\non: read\n\nNever read the corpus directly.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: on: read has no Read wiring to ever reach it")
	}
	if !strings.Contains(out, "UNREACHABLE") || !strings.Contains(out, "on: read") ||
		!strings.Contains(out, "install --read") {
		t.Errorf("status did not report the unreachable on: read ask:\n%s", out)
	}
}

// Wiring Read with --read clears the same report.
func TestStatusClearsOnReadReportWhenReadIsWired(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\non: read\n\nNever read the corpus directly.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", "--read", settings); err != nil {
		t.Fatalf("install --read: %v\n%s", err, out)
	}

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err != nil {
		t.Fatalf("want exit 0 once Read is wired:\n%v\n%s", err, out)
	}
	if !strings.Contains(out, "Read is wired") {
		t.Errorf("status did not confirm Read is wired:\n%s", out)
	}
}

func TestStatusReportsNoPluginInstallCleanly(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, _ := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if !strings.Contains(out, "no marketplace-installed onsetter found") {
		t.Errorf("plugin section did not report cleanly with nothing installed:\n%s", out)
	}
}

func TestStatusReportsFetchedPluginBinary(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json") // never written — no manual install

	home := t.TempDir()
	dataDir := filepath.Join(home, ".claude", "plugins", "data", "onsetter-community")
	mkdir(t, filepath.Join(dataDir, "bin"))
	pluginBin := filepath.Join(dataDir, "bin", "onsetter")
	write(t, pluginBin, "#!/bin/sh\n")
	if err := os.Chmod(pluginBin, 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := runStatus(t, bin, repo, settings, home, "status", ".")
	if !strings.Contains(out, "fetched binary") {
		t.Errorf("plugin section did not report the fetched binary:\n%s", out)
	}
	if strings.Contains(out, "WARNING") {
		t.Errorf("a plugin-only install should not warn about double-wiring:\n%s", out)
	}
	_ = err // other sections may still fail this bare repo; only the plugin section is under test
}

func TestStatusWarnsOnDoubleWiring(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	home := t.TempDir()
	dataDir := filepath.Join(home, ".claude", "plugins", "data", "onsetter-community")
	mkdir(t, filepath.Join(dataDir, "bin"))
	pluginBin := filepath.Join(dataDir, "bin", "onsetter")
	write(t, pluginBin, "#!/bin/sh\n")
	if err := os.Chmod(pluginBin, 0o755); err != nil {
		t.Fatal(err)
	}

	// runStatus always points HOME at its cache arg, so the manual install
	// below and the plugin data dir above must share one temp dir (home) for
	// both to be visible to the same status run.
	if out, err := runStatus(t, bin, repo, settings, home, "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}

	out, err := runStatus(t, bin, repo, settings, home, "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: double-wiring is a real problem")
	}
	if !strings.Contains(out, "WARNING") || !strings.Contains(out, "runs onsetter hook twice") {
		t.Errorf("status did not warn about double-wiring:\n%s", out)
	}
}

// Invalid JSON in the settings file is a distinct failure from the file not
// existing at all — status has to name it as "not valid JSON" rather than
// reading it as "not found" and pointing at `onsetter install`, which would
// silently overwrite a file some other tool left mid-write.
func TestStatusReportsInvalidSettingsJSON(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")
	write(t, settings, "{ not json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: settings.local.json is not valid JSON")
	}
	if !strings.Contains(out, "not valid JSON") {
		t.Errorf("wiring section does not say the file is invalid JSON:\n%s", out)
	}
}

// Valid JSON with no onsetter entry at all (a settings file some other tool
// owns, or one onsetter never wired) is a third distinct wiring state, past
// "not found" and "not valid JSON" — status has to name it separately too.
func TestStatusReportsSettingsWithNoOnsetterEntry(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")
	write(t, settings, `{"hooks": {}}`)

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: no onsetter entry in PreToolUse")
	}
	if !strings.Contains(out, "no onsetter entry in PreToolUse") {
		t.Errorf("wiring section does not say onsetter is missing from PreToolUse:\n%s", out)
	}
}

// statusCues shares ValidateCues with lint, but every existing test for
// duplicate-name and cue-out-of-scope only ever exercises it through
// cmdLint. This is the same check through cmdStatus, which builds its own
// asks list via statusDiscovery rather than lint's.
func TestStatusReportsDuplicateName(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), ""+
		"```ask\nname: dup\n\nFirst.\n```\n\n"+
		"```ask\nname: dup\n\nSecond.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: two asks declare the same name:")
	}
	if !strings.Contains(out, `DUPLICATE name: "dup"`) {
		t.Errorf("cues: section does not name the duplicated value:\n%s", out)
	}
}

// A cues: target declared below the citer's own directory resolves in a
// whole-repo view but discover.Asks only ever walks upward from an edited
// file, so it can never actually be reached at hook time.
func TestStatusReportsCueOutOfScope(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\ncues: nested\n\nCiting question.\n```\n")
	mkdir(t, filepath.Join(repo, "sub"))
	write(t, filepath.Join(repo, "sub", "CLAUDE.md"), "```ask\nname: nested\n\nTarget.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err == nil {
		t.Fatal("want a non-zero exit: the cued target is out of the citer's reachable scope")
	}
	if !strings.Contains(out, `OUT-OF-SCOPE cues: "nested"`) {
		t.Errorf("cues: section does not name the out-of-scope value:\n%s", out)
	}
}

// A cached plugin copy that ships .mcp.json — the shape this phase adds —
// has to read as "configured," not as unwired or as the older command-only
// shape.
func TestStatusReportsMCPWiringConfigured(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json") // never written

	home := t.TempDir()
	cacheDir := filepath.Join(home, ".claude", "plugins", "cache", "market", "onsetter", "1.2.3")
	mkdir(t, cacheDir)
	write(t, filepath.Join(cacheDir, ".mcp.json"), `{"mcpServers":{"onsetter":{}}}`)

	out, _ := runStatus(t, bin, repo, settings, home, "status", ".")
	if !strings.Contains(out, "MCP server wiring: configured") {
		t.Errorf("plugin section did not report the MCP wiring as configured:\n%s", out)
	}
}

// A cached plugin copy that predates this change — no .mcp.json — has to
// say so plainly rather than silently reading as configured or as an error.
func TestStatusReportsMCPWiringMissingFromOlderCache(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	home := t.TempDir()
	cacheDir := filepath.Join(home, ".claude", "plugins", "cache", "market", "onsetter", "1.0.0")
	mkdir(t, cacheDir) // no .mcp.json here — an older cached copy

	out, _ := runStatus(t, bin, repo, settings, home, "status", ".")
	if !strings.Contains(out, "MCP server wiring: not present in this cached copy") {
		t.Errorf("plugin section did not report the missing MCP wiring:\n%s", out)
	}
}

// The plugin's MCP transport wires Read unconditionally — a plugin-only
// install (no manual --read, no manual install at all) still has to clear
// the on: read unreachable report, since statusPlugin's mcpConfigured now
// feeds into it.
func TestStatusClearsOnReadReportForAPluginOnlyMCPInstall(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\non: read\n\nNever read the corpus directly.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json") // never written

	home := t.TempDir()
	cacheDir := filepath.Join(home, ".claude", "plugins", "cache", "market", "onsetter", "1.2.3")
	mkdir(t, cacheDir)
	write(t, filepath.Join(cacheDir, ".mcp.json"), `{"mcpServers":{"onsetter":{}}}`)

	out, _ := runStatus(t, bin, repo, settings, home, "status", ".")
	if strings.Contains(out, "UNREACHABLE") {
		t.Errorf("a plugin-only MCP install should cover on: read without a manual --read flag:\n%s", out)
	}
	if !strings.Contains(out, "Read is wired") {
		t.Errorf("status did not confirm Read is wired via the plugin's MCP transport:\n%s", out)
	}
}

func TestStatusExitsZeroWhenEverythingIsFine(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	write(t, filepath.Join(repo, "CLAUDE.md"), "```ask\nrequires: git\nwhen: TODO\n\nAsk.\n```\n")
	settings := filepath.Join(t.TempDir(), "settings.local.json")

	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", out, err)
	}

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err != nil {
		t.Fatalf("want exit 0 when wired, parsing clean, requires: satisfied, and no evokes: phrases:\n%v\n%s", err, out)
	}
}

// An install from before PostCompact was wired still fires every ask, so this
// is advice and not a problem — but nothing else would ever say it.
func TestStatusSaysWhenPostCompactIsNotWired(t *testing.T) {
	bin := buildBinary(t)
	repo := t.TempDir()
	mkdir(t, filepath.Join(repo, ".git"))
	settings := filepath.Join(t.TempDir(), "settings.local.json")
	write(t, settings, `{"hooks":{"PreToolUse":[{"matcher":"Write|Edit|Bash","hooks":[{"type":"command","command":"/x/onsetter hook"}]}]}}`)

	out, err := runStatus(t, bin, repo, settings, t.TempDir(), "status", ".")
	if err != nil {
		t.Fatalf("an older install was reported as a problem: %v\n%s", err, out)
	}
	if !strings.Contains(out, "PostCompact not wired") {
		t.Errorf("status said nothing about the missing entry:\n%s", out)
	}
	if out, err := runStatus(t, bin, repo, settings, t.TempDir(), "install", settings); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if out, _ := runStatus(t, bin, repo, settings, t.TempDir(), "status", "."); strings.Contains(out, "PostCompact not wired") {
		t.Errorf("a fresh install still reads as missing it:\n%s", out)
	}
}

// An update leaves the previous version's folder in the cache. Only the copy
// installed_plugins.json names is running, so the old one must neither draw
// the "/plugin update" advice nor lend its wiring to a newer copy without any.
func TestStatusReadsTheInstalledPluginVersion(t *testing.T) {
	const advice = "/plugin update"
	for _, tc := range []struct {
		name       string
		withMCP    []string // versions whose cached copy has .mcp.json
		orphaned   string
		record     string // the installed version; "" writes no record
		configured bool
		advises    bool
	}{
		{"old copy left behind", []string{"0.10.3"}, "", "0.10.3", true, false},
		{"installed copy is the old one", []string{"0.10.3"}, "", "0.6.0", false, true},
		{"no record, old copy marked orphaned", []string{"0.10.3"}, "0.6.0", "", true, false},
		{"no record, nothing marked", []string{"0.10.3"}, "", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugins := filepath.Join(t.TempDir(), ".claude", "plugins")
			home := filepath.Dir(filepath.Dir(plugins))
			copyOf := func(v string) string { return filepath.Join(plugins, "cache", "onsetter", "onsetter", v) }
			for _, v := range []string{"0.6.0", "0.10.3"} {
				mkdir(t, copyOf(v))
			}
			for _, v := range tc.withMCP {
				write(t, filepath.Join(copyOf(v), ".mcp.json"), `{"mcpServers":{"onsetter":{}}}`)
			}
			if tc.orphaned != "" {
				write(t, filepath.Join(copyOf(tc.orphaned), ".orphaned_at"), "1")
			}
			if tc.record != "" {
				write(t, filepath.Join(plugins, "installed_plugins.json"),
					`{"version":2,"plugins":{"other@x":[{"installPath":"/nope"}],"onsetter@onsetter":[{"scope":"user","installPath":"`+copyOf(tc.record)+`"}]}}`)
			}

			repo := t.TempDir()
			mkdir(t, filepath.Join(repo, ".git"))
			out, _ := runStatus(t, buildBinary(t), repo, filepath.Join(home, "none.json"), home, "status", ".")
			if got := strings.Contains(out, "MCP server wiring: configured"); got != tc.configured {
				t.Errorf("configured = %v, want %v:\n%s", got, tc.configured, out)
			}
			if got := strings.Contains(out, advice); got != tc.advises {
				t.Errorf("advises an update = %v, want %v:\n%s", got, tc.advises, out)
			}
		})
	}
}
