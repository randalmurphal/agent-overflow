package memory

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
)

// Session is a provider session's memory as one hook run reads it, for a
// provider that takes every part of a delivery in one hook output and
// confirms what it received only later, as agy's PreInvocation hook does
// (agy.RunMemoryContext). What the model holds of each part is a baseline
// in the session's state file beside its records, so it lives and dies
// with them; the session's records of the other providers' kind are not
// used. A run stages what it sends, and the next run promotes it to the
// baseline only once the provider confirms it (Settle).
//
// A part is in one of these states (docs/specs/memory.md, "agy"):
//
//   - never sent: no baseline. A run sends it whole, or as a pointer when
//     the whole is over the bound.
//   - whole: the baseline holds the sections the model received. A run
//     sends nothing when they are unchanged, the changes when they fit,
//     the whole when only the whole fits, and a pointer when the whole is
//     over the bound.
//   - pointer: the baseline holds the hash of the text the pointer stood
//     for, and its sections. A run sends the whole once it fits, nothing
//     while the text is unchanged, and a new pointer when it changed.
//   - staged: a run sent the part as one of the above. Confirmed, it
//     becomes the part's baseline; not confirmed, it is dropped and the
//     baseline is as before, so the next run works it out again.
//   - removal staged: a part with a baseline that the plan no longer has
//     is named as gone by one message. Confirmed, the baseline goes; not
//     confirmed, it stays, so the next run names it again.
type Session struct {
	plan    Plan
	session string
	name    string
	report  *HookReport
	state   stagedState
	// now is the time of the run's delivery.
	now time.Time
}

// stagedState is a Session's state file.
type stagedState struct {
	// Provider is the provider's own state of the session, which it reads
	// back to confirm the staged delivery.
	Provider json.RawMessage `json:"provider,omitempty"`
	// Parts are the confirmed baselines.
	Parts map[Part]*partBaseline `json:"parts,omitempty"`
	// Pending is the last run's delivery, one message each, in order.
	Pending []stagedMessage `json:"pending,omitempty"`
}

// partBaseline is what the model holds of a part.
type partBaseline struct {
	// Pointer is the hash of the text a pointer stood for; "" when the
	// model received the sections whole.
	Pointer  string    `json:"pointer,omitempty"`
	Sections []section `json:"sections"`
}

// stagedMessage is one message of a delivery: a part's new baseline, or
// the parts a removal names as gone.
type stagedMessage struct {
	Part     Part          `json:"part,omitempty"`
	Baseline *partBaseline `json:"baseline,omitempty"`
	Removed  []Part        `json:"removed,omitempty"`
}

// everyPart is every part a delivery can have, in delivery order.
var everyPart = []Part{PartInstructions, PartHome, PartProject, PartUser, PartWarnings}

// OpenSession reads the plan in planFile and session's state file of name
// (lower-case letters) for one run. A plan that cannot be read, or that has
// no records folder, is the error. A state that cannot be read goes to the
// report, and the run starts from no baseline.
func OpenSession(planFile, session, name string, report *HookReport) (*Session, error) {
	if session == "" {
		return nil, errors.New("a memory session needs its provider session id")
	}
	plan, err := readPlan(planFile)
	if err != nil {
		return nil, err
	}
	if err := plan.validateFor(AtPrompt, PartUser); err != nil {
		return nil, err
	}
	s := &Session{plan: plan, session: session, name: name, report: report}
	data, err := s.readState()
	if err == nil && data != nil {
		err = json.Unmarshal(data, &s.state)
	}
	if err != nil {
		report.Printf("read the memory delivery state of session %s: %v; the whole memory is delivered\n", session, err)
		s.state = stagedState{}
	}
	if s.state.Parts == nil {
		s.state.Parts = map[Part]*partBaseline{}
	}
	return s, nil
}

// ProviderState is the provider's state the last run saved, nil for none.
func (s *Session) ProviderState() json.RawMessage { return s.state.Provider }

// Pending is how many messages the last run staged.
func (s *Session) Pending() int { return len(s.state.Pending) }

// Settle resolves the last run's staged delivery: confirmed reports
// whether the provider holds its message i. With reset, the provider's
// history no longer shows what the baselines say, after a compaction or
// when it cannot be read: every part the plan has loses its baseline and
// the staged delivery is dropped. A part the plan no longer has keeps its
// baseline, so its removal is named again.
func (s *Session) Settle(confirmed func(i int) bool, reset bool) {
	defer func() { s.state.Pending = nil }()
	if reset {
		for part := range s.state.Parts {
			if slices.Contains(s.plan.Parts(), part) {
				delete(s.state.Parts, part)
			}
		}
		return
	}
	for i, m := range s.state.Pending {
		if confirmed == nil || !confirmed(i) {
			continue
		}
		if m.Baseline != nil {
			s.state.Parts[m.Part] = m.Baseline
		}
		for _, part := range m.Removed {
			delete(s.state.Parts, part)
		}
	}
}

// SentPart is one message of a delivery: a part's text, or a removal's
// with Part "".
type SentPart struct {
	Part Part
	Text string
}

// SessionDelivery is what one run sends.
type SessionDelivery struct {
	// Parts are the messages, in delivery order, removals last; none when
	// nothing changed. Every text carries Stamp.
	Parts []SentPart
	// Stamp is the text every message of the delivery carries, which tells
	// it from any other run's.
	Stamp string
}

// DeliveryStamp is the text every message of a delivery at at carries: a
// whole part's stamp line opens with it, and a delivery of changes, a
// removal or a pointer carries it on a line of its own.
func DeliveryStamp(at time.Time) string {
	return StampPrefix + at.UTC().Format(stampLayout)
}

// Deliver works out this run's messages from the baselines as of now, as
// the states above say, and stages them for the next run to settle. A part
// whose message would be over maxBytes goes as a pointer to a file that
// holds it whole, written before the run prints. A folder that cannot be
// read goes to the report and the delivery goes on.
func (s *Session) Deliver(now time.Time, maxBytes int) *SessionDelivery {
	d := readDelivery(s.plan, now, "")
	for _, problem := range d.errs {
		s.report.Printf("%v\n", problem)
	}
	s.now = now
	out := &SessionDelivery{Stamp: DeliveryStamp(now)}
	stampChanges := func(text string) string {
		return ChangesHeading + "\n" + out.Stamp + ".]\n" + strings.TrimPrefix(text, ChangesHeading+"\n")
	}
	var staged []stagedMessage
	for _, part := range s.plan.Parts() {
		sections := d.sectionsOf(part)
		rendered := d.render(part)
		whole := Stamp(rendered, now)
		hash := sha256.Sum256([]byte(rendered))
		fits := len(whole) <= maxBytes
		base := s.state.Parts[part]
		var text string
		next := &partBaseline{Sections: sections}
		switch {
		case base == nil && fits, base != nil && base.Pointer != "" && fits:
			text = whole
		case !fits:
			if base != nil && base.Pointer == hex.EncodeToString(hash[:]) {
				continue
			}
			text = Stamp(s.pointerText(d, part, len(whole), s.writeSource(part, whole)), now)
			next.Pointer = hex.EncodeToString(hash[:])
		default:
			change := changes(base.Sections, sections)
			if change == "" {
				continue
			}
			if text = stampChanges(change); len(text) > maxBytes {
				text = whole
			}
		}
		out.Parts = append(out.Parts, SentPart{Part: part, Text: text})
		staged = append(staged, stagedMessage{Part: part, Baseline: next})
	}
	var gone []section
	var removed []Part
	for _, part := range everyPart {
		if base := s.state.Parts[part]; base != nil && !slices.Contains(s.plan.Parts(), part) {
			gone = append(gone, base.Sections...)
			removed = append(removed, part)
		}
	}
	if len(removed) > 0 {
		out.Parts = append(out.Parts, SentPart{Text: stampChanges(changes(gone, nil))})
		staged = append(staged, stagedMessage{Removed: removed})
	}
	s.state.Pending = staged
	return out
}

// pointerText is a part of size bytes, too long for one message, as a
// pointer to source, which holds it whole, without its stamp. The user
// part keeps its write rules, which are short and which the model needs
// before it writes.
func (s *Session) pointerText(d *delivery, part Part, size int, source string) string {
	text := s.plan.HeadingOf(part) + "\n\n" + fmt.Sprintf("[This part is %d bytes, more than one message reaches you whole, so it is not shown here. Read it whole from %s before you act.]", size, source)
	if part == PartUser {
		for _, sec := range d.sectionsOf(part) {
			if sec.ID == "rules" {
				text += "\n\n" + sec.text
			}
		}
	}
	return text + "\n\n" + Ending
}

// writeSource writes whole, a part's whole text, to the session's source
// file of part beside its records, and returns the file's path. A failure
// goes to the report; the pointer still names the file.
func (s *Session) writeSource(part Part, whole string) string {
	name := strings.TrimSuffix(recordName(s.session, part), ".json") + ".md"
	if err := s.writeFile(name, []byte(whole)); err != nil {
		s.report.Printf("write the memory part %s for its pointer: %v\n", part, err)
	}
	return s.plan.Records + string(os.PathSeparator) + name
}

// Save publishes the run's state, provider its own part, in one atomic
// write, after the run printed its delivery, then prunes the records
// folder as a record's write does. A run whose state is not saved leaves
// the last saved one, which the next run settles again.
func (s *Session) Save(provider json.RawMessage) (err error) {
	s.state.Provider = provider
	data, err := json.Marshal(s.state)
	if err != nil {
		return fmt.Errorf("encode the memory delivery state of session %s: %w", s.session, err)
	}
	if err := s.writeFile(recordName(s.session, Part(s.name)), data); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.plan.Records)
	if err != nil {
		return fmt.Errorf("open the memory records %s: %w", s.plan.Records, err)
	}
	defer closeInto(root, &err)
	return pruneRecords(root, s.now)
}

// readState is the session's state file, nil when there is none.
func (s *Session) readState() (_ []byte, err error) {
	root, err := os.OpenRoot(s.plan.Records)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closeInto(root, &err)
	file, err := root.Open(recordName(s.session, Part(s.name)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closeInto(file, &err)
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRecordBytes {
		return nil, fmt.Errorf("it is over %d bytes", maxRecordBytes)
	}
	return data, nil
}

// writeFile replaces name in the records folder with data.
func (s *Session) writeFile(name string, data []byte) (err error) {
	if err := os.MkdirAll(s.plan.Records, 0o700); err != nil {
		return fmt.Errorf("create the memory records %s: %w", s.plan.Records, err)
	}
	root, err := os.OpenRoot(s.plan.Records)
	if err != nil {
		return fmt.Errorf("open the memory records %s: %w", s.plan.Records, err)
	}
	defer closeInto(root, &err)
	temp := name + "." + rand.Text() + ".tmp"
	if err := root.WriteFile(temp, data, 0o600); err != nil {
		return errors.Join(fmt.Errorf("write %s of session %s: %w", name, s.session, err), removeIfThere(root, temp))
	}
	if err := root.Rename(temp, name); err != nil {
		return errors.Join(fmt.Errorf("replace %s of session %s: %w", name, s.session, err), removeIfThere(root, temp))
	}
	return nil
}
