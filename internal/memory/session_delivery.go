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
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/agenthome"
)

// Session is a provider session's memory as one hook run reads it, for a
// provider that takes every part of a delivery in one hook output and
// confirms what it received only later, as agy's PreInvocation hook does
// (agy.RunMemoryContext). What the model holds of each part is a baseline
// in the session's state file beside its records, so it lives and dies
// with them; the session's records of the other providers' kind are not
// used. A run stages what it sends, and the next run makes it the baseline
// only once the provider confirms it, or trusts it (Settle). The states a
// part goes through are in docs/specs/memory.md, "agy".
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
	// Named are the section headings of every part a run sent, confirmed
	// or not, until a removal of the part is confirmed: a part named here
	// that the plan no longer has is named as gone.
	Named map[Part][]string `json:"named,omitempty"`
	// Pending is the last run's delivery, one message each, in order.
	Pending []stagedMessage `json:"pending,omitempty"`
}

// partBaseline is what the model holds of a part: its sections, or, for a
// part over the budget, the hash of what its cut or notice stood for
// (overBudget).
type partBaseline struct {
	Notice   string    `json:"notice,omitempty"`
	Sections []section `json:"sections,omitempty"`
}

// stagedMessage is one message of a delivery: a part's new baseline, or
// the parts a removal names as gone.
type stagedMessage struct {
	Part     Part          `json:"part,omitempty"`
	Baseline *partBaseline `json:"baseline,omitempty"`
	Removed  []Part        `json:"removed,omitempty"`
}

// partAssistant is the plan's Assistant as a Session tracks it. It is not
// among everyPart: it goes whole on every change, never as memory.
const partAssistant Part = "assistant"

// The message that carries Plan.Assistant. It says it is current, since the
// conversation keeps every earlier copy, and the one that ends it is sent
// when the thread is no longer the assistant's.
const (
	assistantHeading = "## Agent Overflow assistant instructions"
	assistantCurrent = "These are your current instructions as an assistant. They supersede every earlier copy in this conversation and are not memory."
	assistantOver    = "You are no longer this assistant, and its instructions in this conversation no longer apply. Answer in plain text without <ao:post> or <ao:quiet/>."
	assistantEnding  = "[End of Agent Overflow assistant instructions]"
)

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
	if err := plan.validateRecorded(); err != nil {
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
	if s.state.Named == nil {
		s.state.Named = map[Part][]string{}
	}
	return s, nil
}

// HoldsAssistant reports whether a session with records in the folder dir
// was sent an assistant's instructions (Plan.Assistant) and has not
// confirmed that they ended. A thread that is no assistant's current thread
// then needs a delivery that ends them, whether or not it receives memory. A
// state that cannot be decoded holds nothing, as OpenSession reads it.
func HoldsAssistant(dir string) (holds bool, err error) {
	err = eachSessionFile(dir, func(root *os.Root, name string) error {
		if holds {
			return nil
		}
		data, err := root.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the memory delivery state %s: %w", name, err)
		}
		var state stagedState
		if json.Unmarshal(data, &state) == nil {
			_, holds = state.Named[partAssistant]
		}
		return nil
	})
	return holds, err
}

// eachSessionFile calls visit for every record, state and note of dir, in
// name order, and joins its errors. A folder that is not there has none.
func eachSessionFile(dir string, visit func(root *os.Root, name string) error) (err error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the memory records %s: %w", dir, err)
	}
	defer closeInto(root, &err)
	folder, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("list the memory records %s: %w", dir, err)
	}
	defer closeInto(folder, &err)
	names, err := folder.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("list the memory records %s: %w", dir, err)
	}
	slices.Sort(names)
	var errs []error
	for _, name := range names {
		if match := recordFile.FindStringSubmatch(name); match != nil && match[2] == "" {
			errs = append(errs, visit(root, name))
		}
	}
	return errors.Join(errs...)
}

// ProviderState is the provider's state the last run saved, nil for none.
func (s *Session) ProviderState() json.RawMessage { return s.state.Provider }

// Pending is how many messages the last run staged.
func (s *Session) Pending() int { return len(s.state.Pending) }

// Settle resolves the last run's staged delivery: confirmed reports
// whether the provider holds its message i, and a confirmed message is the
// baseline from then on; a provider that cannot confirm trusts what it
// printed by confirming every message, as the other providers' records do.
// A confirmed removal forgets the parts it named. With reset, the
// provider's history no longer shows what the baselines say, as after a
// compaction: every baseline and the staged delivery are dropped, and the
// parts' names stay, so a part that left the plan is still named as gone.
func (s *Session) Settle(confirmed func(i int) bool, reset bool) {
	defer func() { s.state.Pending = nil }()
	if reset {
		clear(s.state.Parts)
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
			delete(s.state.Named, part)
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
	// Parts are the messages, in delivery order, removals of memory last;
	// none when
	// nothing changed. Every text carries Stamp.
	Parts []SentPart
	// Stamp is the text every message of the delivery carries, which tells
	// it from any other run's.
	Stamp string
}

// DeliveryStamp is the text every message of a delivery at at carries: a
// whole part's stamp line opens with it, and a delivery of changes or a
// removal carries it on a line of its own.
func DeliveryStamp(at time.Time) string {
	return StampPrefix + at.UTC().Format(stampLayout)
}

// Deliver works out this run's messages from the baselines as of now and
// stages them for the next run to settle. A part with a baseline of its
// sections goes as its changes when they fit in maxBytes, else whole when
// that fits, else cut or as a notice in its place (overBudget); a part
// with no baseline or a cut goes whole when it fits, else cut again when
// what the cut shows changed. A part the session named that the plan no longer has is
// named as gone in a message of its own, last. A folder that cannot be
// read goes to the report and the delivery goes on. The plan's Assistant
// goes first, whole whenever the session does not hold it as it reads now.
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
	if text, message := s.assistantChange(); text != "" {
		out.Parts = append(out.Parts, SentPart{Part: message.Part, Text: assistantHeading + "\n" + out.Stamp + ".]\n\n" + text + "\n\n" + assistantEnding})
		staged = append(staged, message)
	}
	for _, part := range s.plan.Parts() {
		sections := d.sectionsOf(part)
		rendered := d.render(part)
		whole := Stamp(rendered, now)
		base := s.state.Parts[part]
		next := &partBaseline{Sections: sections}
		var text string
		switch {
		case base != nil && base.Notice == "":
			change := changes(base.Sections, sections)
			if change == "" {
				continue
			}
			if text = stampChanges(change); len(text) <= maxBytes {
				break
			}
			fallthrough
		default:
			if len(whole) <= maxBytes {
				text = whole
				break
			}
			cut, basis := s.overBudget(d, part, rendered, maxBytes-stampSize(d.noun))
			sum := sha256.Sum256([]byte(basis))
			hash := hex.EncodeToString(sum[:])
			if base != nil && base.Notice == hash {
				continue
			}
			text = Stamp(cut, now)
			next = &partBaseline{Notice: hash}
		}
		headings := make([]string, len(sections))
		for i, sec := range sections {
			headings[i] = sec.Heading
		}
		s.state.Named[part] = headings
		out.Parts = append(out.Parts, SentPart{Part: part, Text: text})
		staged = append(staged, stagedMessage{Part: part, Baseline: next})
	}
	var gone []section
	var removed []Part
	for _, part := range everyPart {
		if headings, named := s.state.Named[part]; named && !slices.Contains(s.plan.Parts(), part) {
			for _, heading := range headings {
				gone = append(gone, section{ID: string(part) + ":" + heading, Heading: heading})
			}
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

// assistantChange is what the session must be shown of the plan's Assistant,
// with the message to stage for it; "" when it holds it already.
func (s *Session) assistantChange() (text string, _ stagedMessage) {
	if s.plan.Assistant == "" {
		if _, named := s.state.Named[partAssistant]; !named {
			return "", stagedMessage{}
		}
		return assistantOver, stagedMessage{Removed: []Part{partAssistant}}
	}
	sum := sha256.Sum256([]byte(s.plan.Assistant))
	hash := hex.EncodeToString(sum[:])
	if base := s.state.Parts[partAssistant]; base != nil && base.Notice == hash {
		return "", stagedMessage{}
	}
	s.state.Named[partAssistant] = nil
	return assistantCurrent + "\n\n" + escape(s.plan.Assistant), stagedMessage{Part: partAssistant, Baseline: &partBaseline{Notice: hash}}
}

// overBudget is part, whose text rendered is too long for one message, as
// a text of at most limit bytes without its stamp, and the text whose hash
// stands for it in the baseline. The standing instructions, one file the
// model can read by name, go as a notice that names instructions.md, and
// any change to them sends it again. Every other part is cut at a line
// under limit, its facts in the index's order (by type, then by file name)
// so the ones shown keep their file names, with a notice of how many
// facts were left out and the folder that holds them; the user part keeps
// its write rules after the cut. A cut part is sent again only when what
// it shows changes, its count of facts left out included.
func (s *Session) overBudget(d *delivery, part Part, rendered string, limit int) (text, basis string) {
	if part == PartInstructions {
		source := filepath.Join(s.plan.Home, agenthome.InstructionsFile)
		text = s.plan.HeadingOf(part) + "\n\n" + fmt.Sprintf("[This part is %d bytes, more than one message reaches you whole, so it is not shown here. Read it from %s before you act.]", len(rendered), source) + "\n\n" + Ending
		return text, rendered
	}
	var folder string
	switch {
	case part == PartHome:
		folder = folderShown(HomeDir(s.plan.Home))
	case part == PartProject && d.project != nil:
		folder = folderShown(s.plan.Projects[0].Dir)
	case part == PartUser:
		folder = folderShown(s.plan.User)
	}
	var shown []section
	tail := "\n\n" + Ending
	facts := 0
	for _, sec := range d.sectionsOf(part) {
		if sec.ID == "rules" {
			tail = "\n\n" + sec.text + tail
			continue
		}
		shown = append(shown, sec)
		facts += len(sec.Entries)
	}
	notice := func(left int) string {
		if folder == "" {
			return "\n[This part is longer than one message reaches you whole, so it is cut here.]"
		}
		return fmt.Sprintf("\n[This part is longer than one message reaches you whole, so it is cut here: %d more facts are files in %s, each opening with a description line.]", left, folder)
	}
	body := strings.TrimSuffix(d.text(part, shown), "\n\n"+Ending)
	room := max(min(limit-len(notice(facts))-len(tail), len(body)), 0)
	kept := body[:max(strings.LastIndexByte(body[:room], '\n'), 0)]
	left := 0
	for _, sec := range shown {
		for _, e := range sec.Entries {
			if !strings.Contains(kept, "("+e.Key) {
				left++
			}
		}
	}
	text = kept + notice(left) + tail
	return text, text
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

// WriteNote replaces the session's note of name (lower-case letters)
// beside its records with data, for the app to take (TakeNotes). It lives
// and dies with the session's records.
func (s *Session) WriteNote(name string, data []byte) error {
	return s.writeFile(recordName(s.session, Part(name)), data)
}

// maxNoteBytes bounds a note TakeNotes reads.
const maxNoteBytes = 4 << 10

// TakeNotes reads and removes every session's note of name in the records
// folder dir, in name order; none when the folder or the notes are not
// there.
func TakeNotes(dir, name string) (notes [][]byte, err error) {
	err = eachSessionFile(dir, func(root *os.Root, file string) error {
		if !strings.HasSuffix(file, "-"+name+".json") {
			return nil
		}
		data, err := root.ReadFile(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			err = fmt.Errorf("read the memory note %s: %w", file, err)
		case len(data) > maxNoteBytes:
			err = fmt.Errorf("the memory note %s is over %d bytes", file, maxNoteBytes)
		default:
			notes = append(notes, data)
		}
		return errors.Join(err, removeIfThere(root, file))
	})
	return notes, err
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
