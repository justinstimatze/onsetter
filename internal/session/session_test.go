package session

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// writeOldFormatSessionFile writes a session file the way this package did
// before Record started appending a count — bare lines, no trailing
// ":count" — to exercise the degrade-to-fresh path on the next Open.
func writeOldFormatSessionFile(t *testing.T, id string, keys []string) {
	t.Helper()
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "onsetter", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id)
	if err := os.WriteFile(path, []byte(strings.Join(keys, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A reminder has nothing to quote, so its key is the bare ask ID and it
// suppresses on the second sighting however different the edit was.
func TestKeyWithoutAMatchIsTheAskItself(t *testing.T) {
	if got := Key("abc123", "", "anything"); got != "abc123" {
		t.Errorf("got %q, want the bare id", got)
	}
}

// An inspection keys on the quote, so a different quote is a different
// question.
func TestKeyVariesWithTheQuote(t *testing.T) {
	a := Key("abc123", "you nod", "and you nod slowly")
	b := Key("abc123", "you realize", "and you realize slowly")
	if a == b {
		t.Error("two different quotes produced the same key")
	}
	if a == Key("abc123", "", "") {
		t.Error("a quoted firing collided with the unquoted one")
	}
}

// The whole fix: two edits quoting identical text are two different
// occurrences once the edit around the quote differs — the collision this
// package used to have when the key was the match alone.
func TestKeyVariesWithTheEditNotJustTheQuote(t *testing.T) {
	a := Key("abc123", "you nod", "betty.md: and you nod slowly")
	b := Key("abc123", "you nod", "art_callahan.md: and you nod once")
	if a == b {
		t.Error("the same quote in two different edits produced the same key")
	}
}

// The same edit asked about twice is still the same occurrence — Record is
// what decides whether that occurrence gets counted again, not Key.
func TestKeyIsStableForTheSameEdit(t *testing.T) {
	a := Key("abc123", "TODO", "TODO: fix this")
	b := Key("abc123", "TODO", "TODO: fix this")
	if a != b {
		t.Error("the same quote and edit produced two different keys")
	}
}

// Two asks that happen to match the same string stay separate questions.
func TestKeySeparatesAsksSharingAQuote(t *testing.T) {
	if Key("abc123", "TODO", "x") == Key("def456", "TODO", "x") {
		t.Error("different asks with the same quote produced the same key")
	}
}

// The store is one key per line, and a match can be up to 80 bytes of whatever
// the file contained — including newlines, which clip does not strip. Hashing
// is what keeps one firing from writing two lines and poisoning the set.
func TestKeySurvivesAMatchContainingNewlines(t *testing.T) {
	k := Key("abc123", "a parenthetical\nthat spans\nthree lines", "edit")
	if strings.ContainsAny(k, "\n\r") {
		t.Errorf("key contains a line break: %q", k)
	}
}

// Round-trip through the file: what Record writes, Count reads back — and a
// repeat of the same key increments rather than staying at one, since a
// matched ask's whole point now is that a repeat still counts.
func TestRecordAndCountRoundTripThroughDisk(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	nod := Key("abc123", "you nod", "and you nod")
	realize := Key("abc123", "you realize", "and you realize")

	s := Open("sess-1")
	if s.Count(nod) != 0 {
		t.Fatal("a fresh session already has a count for the key")
	}
	s.Record(nod)
	s.Record(nod) // a genuine repeat: still counts, doesn't collapse

	reopened := Open("sess-1")
	if got := reopened.Count(nod); got != 2 {
		t.Errorf("Count = %d after two Records, want 2", got)
	}
	if reopened.Count(realize) != 0 {
		t.Error("recording one quote gave a count to a different one")
	}
	if !reopened.Fired(nod) {
		t.Error("a key with count > 0 should report Fired")
	}
	if reopened.Fired(realize) {
		t.Error("a never-recorded key reported Fired")
	}
}

// A session file written before counts existed (a bare key or key:hash with
// no trailing count) fails to parse as the new format and is dropped —
// self-healing, that occurrence just starts counting fresh in this session,
// rather than erroring or corrupting every other line.
func TestPreUpgradeFormatDegradesToFreshRatherThanErroring(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	nod := Key("abc123", "you nod", "and you nod")
	writeOldFormatSessionFile(t, "sess-old", []string{"abc123", nod})

	reopened := Open("sess-old")
	if got := reopened.Count(nod); got != 0 {
		t.Errorf("an old-format line should not parse into a count, got %d", got)
	}
	reopened.Record(nod)
	if got := Open("sess-old").Count(nod); got != 1 {
		t.Errorf("after recording once against a degraded store, want count 1, got %d", got)
	}
}

// A blank session id yields a store that never persists, which degrades to
// asking every time rather than to failing.
func TestBlankSessionIDNeverSuppresses(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	k := Key("abc123", "you nod", "and you nod")
	s := Open("")
	s.Record(k)
	if Open("").Count(k) != 0 {
		t.Error("a store with no session id persisted something")
	}
}

// Two Stores sharing a session id is the real-world shape of a plugin
// install wiring the hook alongside a manual one, or a batch of parallel
// tool calls each spawning their own onsetter process. Without a lock
// around Record's read-modify-write, each process's write clobbers the
// other's in-memory snapshot instead of merging with it, and the losing
// increments vanish. This drives real concurrent processes, not goroutines
// sharing memory, so it exercises the actual flock path rather than
// something Go's race detector would catch for free.
func TestConcurrentStoresDoNotLoseIncrements(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)

	const writers = 8
	const perWriter = 25
	k := Key("abc123", "you nod", "and you nod")

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A fresh Store per writer, matching how two real onsetter
			// processes each call Open independently rather than sharing
			// one in-memory Store — that in-memory sharing would trivially
			// serialize the increments and prove nothing about the lock.
			s := Open("sess-race")
			for j := 0; j < perWriter; j++ {
				s.Record(k)
			}
		}()
	}
	wg.Wait()

	want := writers * perWriter
	if got := Open("sess-race").Count(k); got != want {
		t.Errorf("Count = %d after %d concurrent Records across %d stores, want %d — some increments were lost to the race", got, want, writers, want)
	}
}

// A retry opens a fresh Store (the server restarted), so everything Rewind
// knows has to come back off disk.
func TestRewindTakesBackExactlyWhatTheFirstAttemptJournaled(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	earlier := Open("s")
	earlier.Record("reminder-b", "inspect:aaaa")
	earlier.Touch("/repo/old.md")

	first := Open("s")
	if first.Rewind("toolu_1") {
		t.Fatal("a call id never journaled was reported as a retry")
	}
	first.Journal("toolu_1", []string{"reminder-a", "inspect:aaaa"}, "/repo/new.md")
	first.Touch("/repo/new.md")
	first.Record("reminder-a", "inspect:aaaa")

	retry := Open("s")
	if !retry.Rewind("toolu_1") {
		t.Fatal("the second attempt at toolu_1 was not recognized")
	}
	if retry.Fired("reminder-a") {
		t.Error("reminder-a still reads as fired, so the retry would drop it")
	}
	if got := retry.Count("inspect:aaaa"); got != 1 {
		t.Errorf("inspect:aaaa count = %d, want 1 (the earlier call's, not this call's own)", got)
	}
	if !retry.Fired("reminder-b") {
		t.Error("reminder-b was fired by an earlier call and must stay fired")
	}
	if retry.HasTouched("/repo/new.md") {
		t.Error("/repo/new.md still reads as touched, so an untouched: gate about it would see this call's own write")
	}
	if !retry.HasTouched("/repo/old.md") {
		t.Error("/repo/old.md was touched by an earlier call and must stay touched")
	}

	// Rewind is a view: what is on disk still says the call happened once.
	after := Open("s")
	if got := after.Count("inspect:aaaa"); got != 2 {
		t.Errorf("on-disk inspect:aaaa count = %d, want 2", got)
	}
	if !after.Fired("reminder-a") || !after.HasTouched("/repo/new.md") {
		t.Error("Rewind changed what is on disk")
	}
}

func TestJournalIgnoresIDsThatCannotNameACall(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, id := range []string{"", "${tool_use_id}"} {
		s := Open("s")
		s.Journal(id, []string{"k"}, "/repo/a.md")
		s.Record("k")
		if Open("s").Rewind(id) {
			t.Errorf("id %q was journaled and found again; every call sharing it would look like a retry", id)
		}
	}
	base, _ := os.UserCacheDir()
	if _, err := os.Stat(filepath.Join(base, "onsetter", "sessions", "s.calls")); err == nil {
		t.Error("a journal file was written for ids that cannot name a call")
	}
}

// Most calls change nothing, and a journal line for each would be a write on
// every Read for no retry it could ever help.
func TestJournalWritesNothingWhenThereIsNothingToUndo(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := Open("s")
	s.Record("warm") // make the session exist
	s.Journal("toolu_1", nil, "")
	base, _ := os.UserCacheDir()
	if _, err := os.Stat(filepath.Join(base, "onsetter", "sessions", "s.calls")); err == nil {
		t.Error("a journal line was written for a call with nothing to undo")
	}
}

// Lookup reads a bounded tail, so the entry a retry needs has to be found
// behind a long session's worth of older ones, and an entry that has aged
// out of the tail degrades to "not a retry" rather than to an error.
func TestRewindReadsOnlyTheJournalTail(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := Open("s")
	s.Record("warm")
	s.Journal("toolu_ancient", []string{"k"}, "")
	for i := range 2000 {
		s.Journal("toolu_filler_"+strconv.Itoa(i), []string{"some-ask-id:0123abcd"}, "/repo/some/path/file.go")
	}
	s.Journal("toolu_recent", []string{"k"}, "")

	base, _ := os.UserCacheDir()
	info, err := os.Stat(filepath.Join(base, "onsetter", "sessions", "s.calls"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= journalTail {
		t.Fatalf("journal is %d bytes, not past the %d-byte tail; this test is checking nothing", info.Size(), journalTail)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("journal mode = %o, want 600", info.Mode().Perm())
	}
	if !Open("s").Rewind("toolu_recent") {
		t.Error("the newest entry was not found")
	}
	if !Open("s").Rewind("toolu_filler_1999") {
		t.Error("an entry inside the tail was not found")
	}
	if Open("s").Rewind("toolu_ancient") {
		t.Error("an entry far outside the tail was found; the read is not bounded")
	}
}

// What the journal adds to a call that carries an id: one lookup on every
// call, and one append on a call that fires or touches something new. The
// lookup is measured at its worst, a miss against a journal already past
// the tail, which is what every first attempt in a long session pays.
func BenchmarkRewindMissAgainstAFullTail(b *testing.B) {
	b.Setenv("XDG_CACHE_HOME", b.TempDir())
	s := Open("s")
	s.Record("warm")
	for i := range 2000 {
		s.Journal("toolu_filler_"+strconv.Itoa(i), []string{"some-ask-id:0123abcd"}, "/repo/some/path/file.go")
	}
	b.ResetTimer()
	for b.Loop() {
		if s.Rewind("toolu_01X13Hdf8YdrXtZ5zuZmBHfL") {
			b.Fatal("a miss was reported as a retry")
		}
	}
}

func BenchmarkJournalAppend(b *testing.B) {
	b.Setenv("XDG_CACHE_HOME", b.TempDir())
	s := Open("s")
	s.Record("warm")
	keys := []string{"some-ask-id:0123abcd"}
	b.ResetTimer()
	for b.Loop() {
		s.Journal("toolu_01X13Hdf8YdrXtZ5zuZmBHfL", keys, "/repo/some/path/file.go")
	}
}

// A compaction takes a reminder's sentence out of context, so the reminder
// has to be showable again. A matched ask's count and the written paths are
// facts about the session, and a compaction doesn't change those.
func TestRearmForgetsRemindersAndNothingElse(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	reminder := Key("reminder", "", "")
	matched := Key("matched", "TODO", "a TODO here")

	s := Open("rearm")
	s.Record(reminder, matched)
	s.Record(matched)
	s.Touch("/repo/a.md")

	Open("rearm").Rearm("")

	after := Open("rearm")
	if after.Fired(reminder) {
		t.Error("the reminder still reads as shown, so it stays quiet for the rest of the session")
	}
	if got := after.Count(matched); got != 2 {
		t.Errorf("matched ask's count = %d, want 2", got)
	}
	if !after.HasTouched("/repo/a.md") {
		t.Error("the written path was forgotten")
	}
}

// A compaction in a session where nothing has fired has nothing to forget,
// and must not leave a file behind saying otherwise.
func TestRearmWithNothingRecordedWritesNothing(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	Open("quiet").Rearm("")
	Open("").Rearm("") // a session with no usable id never persists
	if _, err := os.Stat(filepath.Join(cache, "onsetter", "sessions", "quiet")); !os.IsNotExist(err) {
		t.Errorf("Rearm created a session file: %v", err)
	}
}

// A tool call can open the store, have a compaction land, and record after
// it — a background subagent writing while the main conversation compacts.
// Its older view of the store must not silence the reminders again.
func TestRecordFromACallInFlightDoesNotUndoRearm(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	reminder := Key("reminder", "", "")
	matched := Key("matched", "TODO", "a TODO here")
	Open("inflight").Record(reminder, matched)

	inFlight := Open("inflight")
	Open("inflight").Rearm("")
	inFlight.Record(matched)

	after := Open("inflight")
	if after.Fired(reminder) {
		t.Error("a call in flight across the compaction put the reminder back as already shown")
	}
	if got := after.Count(matched); got != 2 {
		t.Errorf("matched ask's count = %d, want 2", got)
	}
}

// Each agent's reminders are its own, down to an id with the store's own
// separators in it, and what a subagent leaves in the file is still one
// `key:count` per line.
func TestReminderKeyKeepsAgentsApart(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	agents := []string{"", "a1", "a2", "with:colon", "with\nnewline", "with@at", "a/b"}
	for _, a := range agents {
		Open("agents").Record(ReminderKey("abc123", a))
	}
	for _, compacted := range agents {
		Open("agents").Rearm(compacted)
		s := Open("agents")
		for _, a := range agents {
			if got, want := s.Fired(ReminderKey("abc123", a)), a != compacted; got != want {
				t.Errorf("after compacting %q, agent %q reads as shown = %v, want %v", compacted, a, got, want)
			}
		}
		s.Record(ReminderKey("abc123", compacted))
	}
}

// The main session's key has to stay the bare ask ID: it is what older
// binaries wrote, and one may be sharing this file.
func TestReminderKeyForTheMainSessionIsTheBareID(t *testing.T) {
	for _, agent := range []string{"", "${agent_id}"} {
		if got := ReminderKey("abc123", agent); got != "abc123" {
			t.Errorf("ReminderKey(%q) = %q, want the bare ask ID", agent, got)
		}
	}
}

// A writer truncates the file before filling it, so a reader that doesn't
// wait for the lock can find it empty and take every reminder for unshown.
func TestOpenNeverReadsAHalfWrittenFile(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	reminder := ReminderKey("abc123", "a1")
	Open("busy").Record(reminder)
	matched := make([]string, 200) // big enough that a write takes a while
	for i := range matched {
		matched[i] = Key("def456", "m"+strconv.Itoa(i), "")
	}

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				Open("busy").Record(matched...)
			}
		}
	}()
	missed := 0
	for range 2000 {
		if !Open("busy").Fired(reminder) {
			missed++
		}
	}
	close(stop)
	<-done
	if missed > 0 {
		t.Errorf("%d of 2000 opens missed a reminder already recorded", missed)
	}
}
