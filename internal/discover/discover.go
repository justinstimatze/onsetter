// Package discover finds the CLAUDE.md and AGENTS.md files whose asks could
// govern a path.
package discover

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/justinstimatze/onsetter/ask"
)

// Names are the files searched in each directory, in the order Claude Code
// itself reads them. `.claude/CLAUDE.md` is here because Claude Code loads it
// as the directory's file, and because some repos deliberately keep their AI
// conventions there — a repo that gitignores `.claude/*` keeps its guidance
// out of the tree it publishes. Asks from it are scoped to the parent directory,
// not to `.claude/`, or every glob in the file would match nothing.
//
// Claude Code reads the AGENTS.md pair only when no CLAUDE.md applies, by
// default. onsetter reads them always: an ask fence means nothing to any other
// reader, so one that is there was put there to fire, and whether it does
// shouldn't turn on a CLAUDE.md being added three directories up.
var Names = []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", "AGENTS.md", ".claude/AGENTS.md"}

// inDir returns which of Names exist in dir, leaving out an AGENTS.md that
// repeats one already found (see repeats).
func inDir(dir string) []string {
	var found []string
	for _, n := range Names {
		p := filepath.Join(dir, n)
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			continue
		}
		if !slices.ContainsFunc(found, func(q string) bool { return repeats(p, q) }) {
			found = append(found, p)
		}
	}
	return found
}

// repeats reports whether p and q, one of them an AGENTS.md, carry the same
// text over the same directory: a symlink either way, or a copy some repos
// commit because a symlink doesn't survive a Windows checkout. Reading both
// would ask every question twice. Two files that differ at all are two files.
func repeats(p, q string) bool {
	if filepath.Base(p) != "AGENTS.md" && filepath.Base(q) != "AGENTS.md" {
		return false
	}
	if projectOf(p) != projectOf(q) {
		return false
	}
	ps, err := os.Stat(p)
	if err != nil {
		return false
	}
	qs, err := os.Stat(q)
	if err != nil {
		return false
	}
	if os.SameFile(ps, qs) {
		return true
	}
	if ps.Size() != qs.Size() {
		return false // the usual answer, and it costs no read
	}
	pb, perr := os.ReadFile(p)
	qb, qerr := os.ReadFile(q)
	return perr == nil && qerr == nil && bytes.Equal(pb, qb)
}

// projectOf returns the directory src's globs are relative to.
func projectOf(src string) string {
	if d := scopeOf(src); d != "" {
		return d
	}
	return filepath.Dir(src)
}

// Roots returns the instruction files governing path, outermost first. It walks
// up from the file's directory and stops after the directory holding .git, or
// at $HOME, whichever comes first.
//
// Stopping at the repo root is what makes `in:` default to "everything below
// this file" instead of "everything on the disk". An ask's blast radius is the
// directory it lives in, which is the only scope an author can reason about
// without holding the whole tree in their head.
func Roots(path string) []string {
	dir := filepath.Dir(path)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	home, _ := os.UserHomeDir()

	var found []string
	for {
		for _, p := range inDir(dir) {
			// A path inside .claude/ reaches that directory's files twice, once
			// as its own and once from the project above it, where a CLAUDE.md
			// may turn out to be the same file under the name that wins.
			i := slices.IndexFunc(found, func(q string) bool { return p == q || repeats(p, q) })
			switch {
			case i < 0:
				found = append(found, p)
			case filepath.Base(found[i]) == "AGENTS.md":
				found[i] = p
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		if dir == home || dir == "/" {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Outermost first, so a repo-wide ask is read before a directory-local one.
	for i, j := 0, len(found)-1; i < j; i, j = i+1, j-1 {
		found[i], found[j] = found[j], found[i]
	}
	return found
}

// Asks collects every ask governing path. Parse errors are returned
// alongside whatever parsed, never instead of it: one bad block must not take
// the rest of the file's asks down with it.
func Asks(path string) ([]*ask.Ask, []error) {
	var out []*ask.Ask
	var errs []error
	for _, src := range Roots(path) {
		rs, err := ParseSource(src)
		if err != nil {
			errs = append(errs, err)
		}
		out = append(out, rs...)
	}
	return out, errs
}

// ParseSource parses one CLAUDE.md with its globs scoped correctly. Every
// caller goes through here, so the `.claude/` exception is known in one place
// rather than remembered in three.
//
// The bare `onsetter hook` CLI is a fresh process per call, so nothing here
// persists between them — the on-disk cache in cache.go, checked by
// path+mtime+size before ever reading src's content, is what carries state
// across those calls. `onsetter serve`'s long-lived process memoizes in
// memory too (see Warm), but still lands here on its own first load or on
// invalidation, so the fingerprint check below is the one path that matters
// either way. A file whose fingerprint doesn't match (or was never cached)
// is parsed for real, then written back so the next call gets the fast
// path. If src can't even be stat'd, there is no fingerprint to check;
// ParseFileScoped runs directly and surfaces whatever error os.Open hits,
// same as the cache had never existed.
func ParseSource(src string) ([]*ask.Ask, error) {
	info, statErr := os.Stat(src)
	if statErr != nil {
		return ask.ParseFileScoped(src, scopeOf(src))
	}
	mtime, size := info.ModTime().UnixNano(), info.Size()

	if asks, ok := Get(src, mtime, size); ok {
		return asks, nil
	}

	asks, err := ask.ParseFileScoped(src, scopeOf(src))
	if err == nil {
		_ = Set(src, mtime, size, asks) // best-effort: a cache write failing must never break parsing
	}
	return asks, err
}

// scopeOf returns the directory a file's `in:` globs are relative to: the
// project directory, which for `.claude/CLAUDE.md` is one level up. Empty
// means "the file's own directory".
//
// $HOME/.claude/CLAUDE.md collides with that rule by directory-name
// coincidence — it also sits in a directory named .claude — but there is no
// project one level above $HOME for its globs to be relative to; treating
// $HOME as that project root means a glob like `in: feedback_*.md` resolves
// against $HOME and never reaches anything under $HOME/.claude/projects/.
// The global file's own directory is the only sensible scope, so it is
// excluded from the parent-scoping rule.
func scopeOf(src string) string {
	dir := filepath.Dir(src)
	if filepath.Base(dir) != ".claude" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && dir == filepath.Join(home, ".claude") {
		return ""
	}
	return filepath.Dir(dir)
}

// Sources lists every CLAUDE.md or AGENTS.md under root that contains at least one ask, or
// that tried to and failed. Used by lint.
//
// A file whose only block is malformed has to be in this list. Dropping it —
// which this did — made `onsetter lint` print "0 ask(s) in 0 file(s)" and exit
// 0 over an unclosed regex, which is the one failure lint exists to catch: the
// author believes the block is watching and nothing says otherwise.
func Sources(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable subtree is not a lint failure
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".venv", "target":
				return filepath.SkipDir
			}
			return nil
		}
		// Match on the base name, not on Names: `.claude/CLAUDE.md` is one
		// entry there but arrives here as a plain `CLAUDE.md` inside a
		// `.claude` directory, and it needs scopeOf to place its globs.
		switch d.Name() {
		case "AGENTS.md":
			// Cleaned, because a root given as ./AGENTS.md arrives uncleaned.
			if !slices.Contains(inDir(projectOf(p)), filepath.Clean(p)) {
				return nil // a CLAUDE.md's text again, listed under that name
			}
			fallthrough
		case "CLAUDE.md", "CLAUDE.local.md":
			if rs, perr := ParseSource(p); len(rs) > 0 || perr != nil {
				out = append(out, p)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}
