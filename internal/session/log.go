package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Kinds of record. A transcript is a chain of appends with occasional whole-transcript replacements, and the
// difference is worth a field rather than a convention: a consumer that sees `replace` knows the earlier lines are
// history rather than the current answer to "what was said".
const (
	// RecordAppend adds one message to the end.
	RecordAppend = "append"
	// RecordReplace supersedes everything before it with a whole transcript.
	RecordReplace = "replace"
)

var (
	// ErrChainBroken reports an append that would leave a gap: the message index does not follow the log.
	ErrChainBroken = errors.New("the append does not continue the log")
	// ErrSessionClosed reports a message appended after the session was finished.
	ErrSessionClosed = errors.New("the session has already been closed")
	// ErrCanonicalWrite reports a failure of the canonical view after the event log was committed. The record is
	// on disk, so the caller must not roll back the revision or the length; the error is returned only so the
	// caller can report that the view is incomplete.
	ErrCanonicalWrite = errors.New("the canonical transcript could not be written")
	// errLogUnusable reports a log whose event file could not be truncated back to its prior length after a failed
	// write. No further append or replace can be trusted to leave the file and the counters in agreement, so every
	// later call returns this without touching the files.
	errLogUnusable = errors.New("the log is unusable after a failed truncation")
)

// SchemaVersion is the record format this writer produces.
//
// A reader that meets a higher number must refuse rather than guess: a newer writer owns the file, and interpreting
// an unknown shape is how a log becomes corruption. Replay enforces that in E9-T3; the number is written from here
// so that it can.
const SchemaVersion = 1

// Record is one line of the event log, in the shape TDD §6.10 documents.
//
// The revision pair is what makes a log replayable in the face of a crash: `Revision` numbers this record,
// `BaseRevision` says which revision a replacement supersedes, and `MessageIndex` says where in the transcript it
// lands. `ContentDigest` is the integrity check a torn final line needs.
//
// Both kinds carry `Messages` rather than an append carrying one and a replace carrying a list: one field means one
// decoder path, and a reader cannot get the shape right for one kind and wrong for the other.
type Record struct {
	SchemaVersion int       `json:"schema_version"`
	Type          string    `json:"type"`
	Revision      int       `json:"revision"`
	BaseRevision  int       `json:"base_revision"`
	MessageIndex  int       `json:"message_index"`
	Messages      []Message `json:"messages"`
	ContentDigest string    `json:"content_digest"`
	Reason        string    `json:"reason,omitempty"`
}

// file is the subset of *os.File the log uses, so a test can inject a file that fails on demand.
type file interface {
	Write([]byte) (int, error)
	Sync() error
	Truncate(int64) error
	Close() error
}

// Log writes a transcript twice: an event log that can be replayed, and a canonical `.jsonl` that anything can read.
//
// Both are appended, never rewritten, because both are line-oriented and a conversation only ever grows. Two files
// rather than one because they answer different questions — the canonical one is "what was said", the event log is
// "how it got here", including the replacements a canonical file cannot show.
type Log struct {
	events    file
	canonical file
	revision  int
	length    int
	// eventLen is the byte length of the event log as of the last committed record. O_APPEND means a later write
	// always lands at the end, so after a failed write this is the only length the file can be truncated back to.
	eventLen int64
	// canonicalLen is the same for the canonical view. O_APPEND has the same consequence there.
	canonicalLen int64
	// unusable is set when a truncation after a failed write could not be performed. Every later Append or Replace
	// returns it without writing, because the counters and the file can no longer be trusted to agree.
	unusable error
}

// CreateLog opens both files for appending, creating them owner-only.
//
// A transcript can hold anything a person typed and anything a tool printed, so 0600 is the only defensible mode:
// the file is as sensitive as the conversation in it.
func CreateLog(eventsPath, canonicalPath string) (*Log, error) {
	// The existing chain is read before the file is opened for appending, because a writer that started its counters
	// at zero would stamp the next message with an index the log has already passed — which salvage reads as damage
	// and truncates away. Opening an existing log means continuing it.
	revision, length, err := chainOf(eventsPath)
	if err != nil {
		return nil, err
	}
	events, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: the caller names the session's own file
	if err != nil {
		return nil, fmt.Errorf("opening the event log: %w", err)
	}
	info, err := events.Stat()
	if err != nil {
		_ = events.Close()
		return nil, fmt.Errorf("reading the event log: %w", err)
	}
	canonical, err := os.OpenFile(canonicalPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: as above
	if err != nil {
		_ = events.Close()
		return nil, fmt.Errorf("opening the canonical transcript: %w", err)
	}
	canonicalInfo, err := canonical.Stat()
	if err != nil {
		_ = events.Close()
		_ = canonical.Close()
		return nil, fmt.Errorf("reading the canonical transcript: %w", err)
	}
	return &Log{events: events, canonical: canonical, revision: revision, length: length, eventLen: info.Size(), canonicalLen: canonicalInfo.Size()}, nil
}

// chainOf reads the revision and message count an existing log ends at.
//
// It is strict on purpose: a log this writer cannot follow is one a caller must recover first, because stamping new
// records onto a chain nobody could parse is how a damaged file becomes an unusable one.
func chainOf(eventsPath string) (int, int, error) {
	body, err := os.ReadFile(eventsPath) //nolint:gosec // G304: the path is the session's own
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("reading the event log: %w", err)
	}

	read := judge(body)
	if read.newer != nil {
		return 0, 0, read.newer
	}
	if read.good != len(body) {
		return 0, 0, fmt.Errorf("%w: recover the session before appending to it", ErrChainBroken)
	}

	// The revision is the last record's, which is not the same as the message count: a replace keeps the second low
	// while the first keeps climbing.
	revision := 0
	for len(body) > 0 {
		line, rest := cutLine(body)
		body = rest
		if len(line) == 0 {
			continue
		}
		var record Record
		if decodeErr := json.Unmarshal(line, &record); decodeErr != nil {
			return 0, 0, fmt.Errorf("reading the event log: %w", decodeErr)
		}
		revision = record.Revision
	}
	return revision, len(read.messages), nil
}

// Append adds one message, refusing to leave a gap.
//
// The chain check is the whole reason a log beats a bare list of lines: an append that does not continue the last
// record means something was lost between them, and a reader that silently accepted it would answer questions about
// a conversation that never happened.
func (l *Log) Append(message Message) error {
	if l.unusable != nil {
		return l.unusable
	}
	// An empty content is ordinary rather than refused: a tool-only round commits an assistant message with no prose,
	// and a tool that printed nothing produces an empty result. Refusing it stopped the log for the rest of the
	// session, which is a far worse outcome than a record whose digest covers nothing.
	digest := digestOf(message)

	l.revision++
	record := Record{
		SchemaVersion: SchemaVersion,
		Type:          RecordAppend,
		Revision:      l.revision,
		BaseRevision:  l.revision - 1,
		MessageIndex:  l.length,
		Messages:      []Message{message},
		ContentDigest: digest,
	}
	if err := l.write(record); err != nil {
		// Only an event-log failure rolls the counters back: the record is not on disk, so the next append must
		// reuse the revision and index it would have taken. A canonical failure commits the record.
		if errors.Is(err, ErrCanonicalWrite) {
			l.length++
		} else {
			l.revision--
		}
		return err
	}
	l.length++
	return nil
}

// Replace supersedes everything before it with a whole transcript.
//
// Compaction rewrites history rather than deleting it, so the record carries the replacement in full and names the
// revision it supersedes. Replaying the log therefore reproduces the transcript as it stood, and still shows that a
// rewrite happened.
func (l *Log) Replace(messages []Message) error {
	if l.unusable != nil {
		return l.unusable
	}
	l.revision++
	record := Record{
		SchemaVersion: SchemaVersion,
		Type:          RecordReplace,
		Revision:      l.revision,
		BaseRevision:  l.revision - 1,
		MessageIndex:  0,
		Messages:      messages,
		Reason:        "compaction",
	}
	// Replace never reaches the canonical view (it cannot show a replacement), so a write error is always an
	// event-log failure and the record is not on disk: the revision rolls back.
	if err := l.write(record); err != nil {
		l.revision--
		return err
	}
	l.length = len(messages)
	return nil
}

// write puts one record on both files and flushes them.
//
// fsync per record is expensive and correct: a lost message is a lost conversation, and a half-written last line is
// worse than a missing one because it reads as data. The cost is bounded by how often a turn appends, which is once
// per message rather than once per token.
func (l *Log) write(record Record) error {
	line, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encoding the record: %w", err)
	}
	line = append(line, '\n')

	// The event log is the record, so it is written first and every failure here means the record is gone. The
	// truncation is what makes that true: O_APPEND lands the write at the end of the file, so only the pre-write
	// length is a safe boundary to return to.
	preLen := l.eventLen
	written, err := l.events.Write(line)
	if err != nil || written != len(line) {
		if err == nil {
			err = fmt.Errorf("wrote %d of %d bytes", written, len(line))
		}
		l.recoverEventLog(preLen)
		return fmt.Errorf("appending to the event log: %w", err)
	}
	if err := l.events.Sync(); err != nil {
		l.recoverEventLog(preLen)
		return fmt.Errorf("flushing the event log: %w", err)
	}
	l.eventLen = preLen + int64(len(line))

	// The canonical file cannot show a replacement, so it only ever records appends. It is a view, not the record:
	// a failure here must not roll the committed record back, only be reported.
	if record.Type != RecordAppend || len(record.Messages) != 1 {
		return nil
	}
	return l.writeCanonical(record)
}

// writeCanonical puts one appended message into the canonical view.
//
// A short write leaves a fragment behind that would glue the next line onto it, so the view is truncated back to
// its pre-write length the same way the event log is. If that truncation fails, the view cannot be trusted to
// agree with the record either, so the log is marked unusable — the same treatment the event log gets when its own
// truncation fails. The event log stays committed; later calls refuse rather than write onto a view that is known
// to be corrupt.
func (l *Log) writeCanonical(record Record) error {
	canonical, marshalErr := json.Marshal(record.Messages[0])
	if marshalErr != nil {
		return fmt.Errorf("%w: %w", ErrCanonicalWrite, marshalErr)
	}
	canonical = append(canonical, '\n')
	preCanonical := l.canonicalLen
	written, err := l.canonical.Write(canonical)
	if err != nil || written != len(canonical) {
		if err == nil {
			err = fmt.Errorf("wrote %d of %d bytes", written, len(canonical))
		}
		l.recoverCanonical(preCanonical)
		return fmt.Errorf("%w: appending to the canonical transcript: %w", ErrCanonicalWrite, err)
	}
	if err := l.canonical.Sync(); err != nil {
		l.recoverCanonical(preCanonical)
		return fmt.Errorf("%w: flushing the canonical transcript: %w", ErrCanonicalWrite, err)
	}
	l.canonicalLen = preCanonical + int64(len(canonical))
	return nil
}

// recoverEventLog truncates the event log back to preLen after a failed write.
//
// If the truncation fails, the log can no longer be trusted to agree with its counters, so every later append or
// replace is refused. The truncation error is deliberately swallowed here: the write error is what the caller needs
// to know, and the unusable flag is what the next call needs to see.
func (l *Log) recoverEventLog(preLen int64) {
	if err := l.events.Truncate(preLen); err != nil {
		l.unusable = fmt.Errorf("%w: %w", errLogUnusable, err)
		return
	}
	l.eventLen = preLen
}

// recoverCanonical truncates the canonical view back to preLen after a failed write. A short write leaves a
// fragment behind that would glue the next line onto it, and the view is a readable copy of the record, so the
// fragment is removed the same way the event log's partial line is. If the truncation fails, the view cannot be
// trusted to agree with the record either, so the log is marked unusable — the same treatment the event log gets
// when its own truncation fails. The event log stays committed; later calls refuse rather than write onto a
// view that is known to be corrupt.
func (l *Log) recoverCanonical(preLen int64) {
	if err := l.canonical.Truncate(preLen); err != nil {
		l.unusable = fmt.Errorf("%w: %w", errLogUnusable, err)
		return
	}
	l.canonicalLen = preLen
}

// Close releases both files.
func (l *Log) Close() error {
	return errors.Join(l.events.Close(), l.canonical.Close())
}

// digestOf is the integrity check a record carries.
//
// It covers the content and the role rather than the whole message: a digest that covered tool-call arguments would
// change whenever a fixture was re-serialised, and the question being asked is "is this the message that was
// written", not "is it byte-identical to what a newer encoder would produce".
func digestOf(message Message) string {
	sum := sha256.Sum256([]byte(string(message.Role) + "\x00" + message.Content))
	return hex.EncodeToString(sum[:])
}

// ReadTranscript reads a transcript, preferring the event log when both files exist.
//
// The event log wins because it is the record; the canonical file is a view of it. That preference is the reason
// both are written during the transition rather than switching in one step — an old reader still works, and a new
// one gets the replacements.
func ReadTranscript(eventsPath, canonicalPath string) ([]Message, error) {
	if body, err := os.ReadFile(eventsPath); err == nil { //nolint:gosec // G304: the caller names the session's own file
		return replay(body)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading the event log: %w", err)
	}

	body, err := os.ReadFile(canonicalPath) //nolint:gosec // G304: as above
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the canonical transcript: %w", err)
	}

	var messages []Message
	for len(body) > 0 {
		line, rest := cutLine(body)
		body = rest
		if len(line) == 0 {
			continue
		}
		var message Message
		if err := json.Unmarshal(line, &message); err != nil {
			return nil, fmt.Errorf("a canonical line is not a message: %w", err)
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// replay rebuilds a transcript from event records. Tolerating a damaged tail is E9-T3's ticket; this is strict on
// purpose so that a bug in the writer is loud here rather than interpreted later.
func replay(body []byte) ([]Message, error) {
	var messages []Message
	for len(body) > 0 {
		line, rest := cutLine(body)
		body = rest
		if len(line) == 0 {
			continue
		}
		var record Record
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("an event line is not a record: %w", err)
		}
		switch record.Type {
		case RecordReplace:
			messages = append([]Message(nil), record.Messages...)
		case RecordAppend:
			if len(record.Messages) != 1 {
				return nil, fmt.Errorf("an append record at revision %d carries %d messages",
					record.Revision, len(record.Messages))
			}
			if record.MessageIndex != len(messages) {
				return nil, fmt.Errorf("%w: index %d after %d messages",
					ErrChainBroken, record.MessageIndex, len(messages))
			}
			messages = append(messages, record.Messages[0])
		default:
			return nil, fmt.Errorf("unknown record type %q at revision %d", record.Type, record.Revision)
		}
	}
	return messages, nil
}

// cutLine splits one newline-terminated line off the front, without allocating when there is no newline.
func cutLine(body []byte) ([]byte, []byte) {
	for index, b := range body {
		if b == '\n' {
			return body[:index], body[index+1:]
		}
	}
	return body, nil
}
