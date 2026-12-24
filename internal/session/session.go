// Package session counts how many times each ask has already fired this
// session.
//
// It used to decide whether to show a question again at all. It doesn't
// anymore, for a matched ask: nothing measurable distinguishes an ask that
// changed an edit from one that was skimmed and ignored, so guessing "this
// one's been handled" from a persisted bit is exactly the kind of decay
// model this package has always refused to build. What it does instead is
// count, so the injection can say "asked N times already" and let the one
// thing actually good at "seen this, still the same, continuing" — the
// model reading it — do the triage. What counts as the same occurrence is
// decided by Key: the ask, plus the text it quoted back and the edit that
// produced it. A reminder (nothing quoted) still suppresses after the
// first sighting, because a second firing of a bare reminder is the
// literal same sentence, not a new occurrence with anything new to say —
// until a compaction takes the first one out of context; see Rearm. Whose
// context that is matters too: a subagent runs under its parent's session id
// with a context of its own, so what it was shown is kept apart; see
// ReminderKey.
package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/justinstimatze/onsetter/internal/secfile"
)

// Store is a per-session count of ask-occurrence keys, kept as one file of
// newline-joined `key:count` lines. Small enough that read-modify-write
// beats anything cleverer.
//
// It also keeps the set of paths written this session, in a sibling file, so
// an ask can gate on "you changed this and not that". That set is only what
// onsetter saw go past: a file rewritten by a shell command never reaches a
// PreToolUse hook on Write or Edit, so it counts as untouched.
//
// A third sibling file is a journal of what each tool call's attempt changed,
// so a retried attempt can be answered as if the first had never run. See
// Rewind.
type Store struct {
	path    string
	seen    map[string]int
	touched map[string]bool
}

// Open loads the fired-set for a session. A blank or unusable id yields a
// store that never persists, which degrades to firing every time rather than
// to failing.
func Open(id string) *Store {
	s := &Store{seen: map[string]int{}, touched: map[string]bool{}}
	if id == "" || strings.ContainsAny(id, "/\\") {
		return s
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return s
	}
	dir := filepath.Join(base, "onsetter", "sessions")
	s.path = filepath.Join(dir, id)

	if tb, err := os.ReadFile(s.path + ".paths"); err == nil {
		for _, line := range strings.Split(string(tb), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				s.touched[line] = true
			}
		}
	}

	seen, err := s.readSeenShared()
	if err != nil {
		// First sighting of this session; a good moment to sweep old ones,
		// since it happens once per session rather than once per edit.
		_ = secfile.EnsureDir(dir, 0o700)
		prune(dir, 14*24*time.Hour)
		return s
	}
	s.seen = seen
	return s
}

// readSeenShared reads the counts while no writer is partway through them. A
// write truncates the file and then fills it, so an unlocked read could find
// it empty and take every reminder for one never shown. With no lock file yet
// there has been no writer to wait for, and a lock that can't be had is read
// past, as Record writes past it.
func (s *Store) readSeenShared() (map[string]int, error) {
	if f, err := os.Open(s.path + ".lock"); err == nil {
		defer f.Close()                           // releases the lock with it
		_ = unix.Flock(int(f.Fd()), unix.LOCK_SH) //nolint:gosec // G115: fd never approaches uintptr's range; unix.Flock requires int
	}
	return readSeen(s.path)
}

// readSeen parses the on-disk key:count format. Its callers hold the lock:
// Open a shared one, and Record and Rearm the exclusive one, so a concurrent
// writer's counts are never clobbered.
func readSeen(path string) (map[string]int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			// key:count, split on the last colon since a matched key already
			// contains one of its own (see keyed). A line from before this
			// format existed — bare, or key:hash with no count — fails to
			// parse as a count and is dropped: that occurrence starts
			// counting fresh in this session rather than erroring, the same
			// fail-soft shape the rest of this package already uses.
			i := strings.LastIndex(line, ":")
			if i < 0 {
				continue
			}
			n, err := strconv.Atoi(line[i+1:])
			if err != nil || n <= 0 {
				continue
			}
			seen[line[:i]] = n
		}
	}
	return seen, nil
}

// Key is the identity of one occurrence: the ask, the text it quoted back,
// and the edit that produced it.
//
// Two kinds of ask live in the same format and want opposite treatment. An
// ask that gates only on a path is a reminder — the reader needs to know a
// standard exists, and once they know it, saying it again is noise, since a
// second firing is the literal same sentence with nothing new in it. It has
// no match, so its key is the bare ask ID, edit ignored, and it still
// suppresses after the first sighting.
//
// An ask that gates on content is an inspection: it is asking about a
// specific string in a specific place, and "is this narrator overreach" is a
// different question about `you nod` in one file than the same three words
// in another. Keying on the match alone would collapse those into one
// question — the collision this package used to have, and the reason `edit`
// is part of the key now, not an opt-in widening. Two edits producing
// identical matched text are still two different occurrences once the edit
// around the quote differs, and the exact same edit recurring is still
// worth a fresh count rather than a permanent silence.
//
// The match is hashed rather than appended, because it can be up to 80 bytes
// of arbitrary text including newlines, and the store is one key per line.
func Key(id, matched, edit string) string {
	if matched == "" {
		return id
	}
	return keyed(id, matched+"\x00"+edit)
}

// ReminderKey is the key a reminder is recorded under: the bare ask ID for the
// main session, and the ID with a hash of agentID for a subagent. A subagent
// carries its parent's session id but not its context, so a reminder shown to
// one says nothing about whether the other has read it.
//
// Only reminders are kept per agent, because only a reminder is suppressed on
// the strength of having been read. A matched ask's count, the touched set and
// the journal are facts about the session's edits, whoever made them.
//
// The agent is hashed because the store is one key per line and splits on ":",
// and nothing promises what an agent id may contain. One still holding "${" is
// a hook input template nobody substituted, and names nobody: it is read as
// the main session, which is where every agent was recorded before this.
func ReminderKey(id, agentID string) string { return id + agentScope(agentID) }

func agentScope(agentID string) string {
	if agentID == "" || strings.Contains(agentID, "${") {
		return ""
	}
	sum := sha256.Sum256([]byte(agentID))
	return "@" + hex.EncodeToString(sum[:])[:8]
}

func keyed(id, material string) string {
	sum := sha256.Sum256([]byte(material))
	return id + ":" + hex.EncodeToString(sum[:])[:8]
}

// Fired reports whether this key has already been shown at least once.
// Callers pass a Key, not a bare ask ID. This is what the reminder bucket
// still suppresses on; a matched ask reads Count instead.
func (s *Store) Fired(id string) bool { return s.seen[id] > 0 }

// Count reports how many times this key has already fired, 0 if never. A
// matched ask's injection uses this to mark a repeat rather than hide it.
func (s *Store) Count(id string) int { return s.seen[id] }

// Record marks occurrences as shown, incrementing each one's count by one —
// including a key that was already present, since "fired again" is the
// whole point for a matched ask now, not a fact to collapse away. Errors are
// dropped: failing to persist means a count resets, a nuisance, not a fault
// worth surfacing mid-edit.
//
// More than one onsetter process can share a session id — a plugin install
// running alongside a manual one wires the hook twice, and a batch of
// parallel tool calls invokes it concurrently even with one wiring. Without
// a lock, each process's Record overwrites the file with its own in-memory
// snapshot from whenever it called Open, silently discarding whatever another
// process recorded in between. The lock's critical section rereads the
// on-disk state fresh rather than trusting that snapshot, so two concurrent
// writers merge instead of racing.
func (s *Store) Record(ids ...string) {
	if s.path == "" || len(ids) == 0 {
		return
	}

	unlock, err := s.lock()
	if err != nil {
		s.recordUnlocked(ids)
		return
	}
	defer unlock()

	// The file on disk wins over this process's older view of it: a reminder
	// missing from it now was taken out by Rearm since Open, and writing it
	// back would undo that. The view only stands in for a file that's gone.
	current, err := readSeen(s.path)
	if err != nil {
		current = s.seen
	}
	for _, id := range ids {
		current[id]++
	}
	s.seen = current
	s.writeSeen()
}

// lock takes this session's exclusive file lock and returns its release.
func (s *Store) lock() (unlock func(), err error) {
	f, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = secfile.Narrow(s.path+".lock", 0o600)                     // O_CREATE only applies the mode on create; narrow an already-existing lock file too
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // G115: fd never approaches uintptr's range; unix.Flock requires int
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) //nolint:gosec // G115: fd never approaches uintptr's range; unix.Flock requires int
		_ = f.Close()
	}, nil
}

// writeSeen persists the in-memory counts, one key:count per line.
func (s *Store) writeSeen() {
	lines := make([]string, 0, len(s.seen))
	for k, n := range s.seen {
		lines = append(lines, k+":"+strconv.Itoa(n))
	}
	_ = secfile.WriteFile(s.path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// Rearm forgets every reminder shown so far to one agent, or to the main
// session when agentID is blank, so each can be shown to it once more. It is
// for a compaction: a reminder is suppressed because its sentence is already
// in the model's context, and a compaction is the moment that stops being
// true.
//
// Only that agent's reminders are dropped, the keys ReminderKey made for it:
// nobody else's context was compacted. A matched ask was never
// suppressed, and its count is a fact about the session that a compaction
// doesn't change. The touched set stays for the same reason.
//
// A hook call in flight across this can't undo it: Record starts from the file
// as it stands, not from what the call read when it opened the store.
func (s *Store) Rearm(agentID string) {
	if s.path == "" {
		return
	}
	if unlock, err := s.lock(); err == nil {
		defer unlock()
	}
	current, err := readSeen(s.path)
	if err != nil {
		return // nothing recorded, so nothing to forget
	}
	scope := agentScope(agentID)
	for k := range current {
		if strings.Contains(k, ":") {
			continue // a matched ask's count
		}
		if at := strings.IndexByte(k, '@'); (at < 0 && scope == "") || (at >= 0 && k[at:] == scope) {
			delete(current, k)
		}
	}
	s.seen = current
	s.writeSeen()
}

// recordUnlocked is the pre-lock fallback: best effort against a machine
// where flock itself is unavailable, rather than dropping the record.
func (s *Store) recordUnlocked(ids []string) {
	for _, id := range ids {
		s.seen[id]++
	}
	s.writeSeen()
}

// Touched returns every path written this session, in no particular order.
func (s *Store) Touched() []string {
	out := make([]string, 0, len(s.touched))
	for p := range s.touched {
		out = append(out, p)
	}
	return out
}

// Touch records a path as written. Call it after matching, so that the edit in
// hand does not count as having already satisfied an `untouched:` gate about
// itself.
func (s *Store) Touch(path string) {
	if s.path == "" || s.touched[path] {
		return
	}
	s.touched[path] = true
	f, err := os.OpenFile(s.path+".paths", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_ = secfile.Narrow(s.path+".paths", 0o600) // O_CREATE only applies the mode on create; narrow an already-existing file too
	defer f.Close()
	_, _ = f.WriteString(path + "\n")
}

// call is one journal line: what a single tool call's hook attempt was about
// to change in this store. Keys are the occurrence keys it recorded; Touched
// is the path it marked written, set only when that path was new.
type call struct {
	ID      string   `json:"id"`
	Keys    []string `json:"keys,omitempty"`
	Touched string   `json:"touched,omitempty"`
}

// journalTail bounds how much of the journal a lookup reads. A retry follows
// its first attempt at once, with at most a batch of parallel tool calls in
// between, so only the newest entries can ever be the one asked for; reading
// the tail keeps the cost flat however long the session runs. The batch can
// be every subagent's first call, each entry naming every reminder that agent
// was shown at some 25 bytes apiece: 20 agents with 30 reminders is 15 KiB.
const journalTail = 32 << 10

// usableCallID reports whether id can name one tool call. A blank id is a
// transport that doesn't send one. An id still holding "${" is a hook input
// template nobody substituted, which would be the same string on every call
// and make each one look like a retry of the last.
func usableCallID(id string) bool {
	return id != "" && !strings.Contains(id, "${")
}

// Rewind makes a second attempt at one tool call see the store as its first
// attempt did. An mcp_tool hook is retried when its server restarts or its
// connection drops, and the first attempt may have recorded everything and
// lost only the reply: without this the retry reads its own first attempt as
// an earlier firing, drops every reminder as already shown, marks every
// inspection "asked 1× already", and finds the file in hand already touched.
//
// It reports whether callID was seen before. When it was, the counts and the
// touched path that attempt journaled are taken back out of this store's
// in-memory view, and the caller skips Record so the call is counted once.
// A blank or unsubstituted id is never a retry.
func (s *Store) Rewind(callID string) bool {
	if s.path == "" || !usableCallID(callID) {
		return false
	}
	c, ok := findCall(s.path+".calls", callID)
	if !ok {
		return false
	}
	for _, k := range c.Keys {
		if s.seen[k] > 1 {
			s.seen[k]--
		} else {
			delete(s.seen, k)
		}
	}
	if c.Touched != "" {
		delete(s.touched, c.Touched)
	}
	return true
}

// HasTouched reports whether path is already in this session's written set.
func (s *Store) HasTouched(path string) bool { return s.touched[path] }

// Journal notes what the attempt in hand is about to Record and Touch, under
// its tool call's id, so Rewind can undo exactly that for a retry. Call it
// before either one. A process that dies in between then leaves a journal
// entry for work that never landed, and the retry under-counts by one or
// shows a reminder once more than it had to; the other order would leave
// work with no entry, which is the lost note this exists to prevent.
//
// Nothing is written when there is nothing to undo, which is most calls: a
// retry of an attempt that changed nothing reads the same store and gives
// the same answer unaided.
func (s *Store) Journal(callID string, keys []string, touched string) {
	if s.path == "" || !usableCallID(callID) || (len(keys) == 0 && touched == "") {
		return
	}
	line, err := json.Marshal(call{ID: callID, Keys: keys, Touched: touched})
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.path+".calls", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_ = secfile.Narrow(s.path+".calls", 0o600) // O_CREATE only applies the mode on create; narrow an already-existing file too
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// findCall returns the newest journal entry for id within the journal's tail.
func findCall(path, id string) (call, bool) {
	f, err := os.Open(path)
	if err != nil {
		return call{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return call{}, false
	}
	off := max(info.Size()-journalTail, 0)
	buf := make([]byte, info.Size()-off)
	if n, _ := f.ReadAt(buf, off); n < len(buf) {
		buf = buf[:n]
	}
	// Nearly every lookup is a first attempt, whose id is nowhere in the
	// file: one scan of the bytes settles that without splitting them.
	if !bytes.Contains(buf, []byte(id)) {
		return call{}, false
	}
	lines := strings.Split(string(buf), "\n")
	if off > 0 {
		lines = lines[1:] // the window opened mid-line
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], id) {
			continue
		}
		var c call
		if json.Unmarshal([]byte(lines[i]), &c) == nil && c.ID == id {
			return c, true
		}
	}
	return call{}, false
}

func prune(dir string, age time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-age)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
		_ = os.Remove(filepath.Join(dir, e.Name()) + ".paths")
		_ = os.Remove(filepath.Join(dir, e.Name()) + ".lock")
		_ = os.Remove(filepath.Join(dir, e.Name()) + ".calls")
	}
}
