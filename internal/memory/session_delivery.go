package memory

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/agenthome"
)

// Session is a provider session's memory as one hook run reads it, for a
// provider that takes every part of a delivery in one hook output, as agy's
// PreInvocation hook does (agy.RunMemoryContext). Each part is worked out
// as RunHook works out its own run of that part. A session may keep a state
// file of its own beside its records (ReadState), which lives and dies with
// them.
type Session struct {
	plan    Plan
	session string
	report  *HookReport
}

// OpenSession reads the plan in planFile for session's runs. A plan that
// cannot be read, or that has no records folder, is the error.
func OpenSession(planFile, session string, report *HookReport) (*Session, error) {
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
	return &Session{plan: plan, session: session, report: report}, nil
}

// DeliveryOptions shape a Session's delivery for its provider.
type DeliveryOptions struct {
	// Whole reports the parts sent whole whatever the session's records
	// say; nil for none.
	Whole func(Part) bool
	// MaxBytes is the most one part's text may be; a longer one is sent as
	// a pointer to the files it shows (pointerText). 0 for no bound.
	MaxBytes int
}

// SentPart is one part's text in a delivery.
type SentPart struct {
	Part Part
	Text string
}

// SessionDelivery is what one run sends a session, and what it records once
// the provider has it.
type SessionDelivery struct {
	// Parts are the parts with something to send, in delivery order; none
	// when nothing changed. Every text carries Stamp.
	Parts []SentPart
	// Stamp is the line every text of the delivery carries, which tells it
	// from any other run's.
	Stamp string

	s    *Session
	now  time.Time
	sent []partDelivery
}

// DeliveryStamp is the text every part of a delivery at at carries: a
// whole part's stamp line opens with it, and a delivery of changes carries
// it on a line of its own.
func DeliveryStamp(at time.Time) string {
	return StampPrefix + at.UTC().Format(stampLayout)
}

// Deliver works out each part's delivery as of now: the whole part where
// opts.Whole says so and where the session has no record of it, what
// changed since the record otherwise, nothing when nothing did. A folder or
// record that cannot be read goes to the report and the delivery goes on.
func (s *Session) Deliver(now time.Time, opts DeliveryOptions) *SessionDelivery {
	d := readDelivery(s.plan, now, "")
	for _, problem := range d.errs {
		s.report.Printf("%v\n", problem)
	}
	out := &SessionDelivery{Stamp: DeliveryStamp(now), s: s, now: now}
	for _, part := range s.plan.Parts() {
		event := AtPrompt
		if opts.Whole != nil && opts.Whole(part) {
			event = AtSessionStart
		}
		sent := deliverPart(s.plan, d, event, part, s.session, now, s.report)
		if sent.text == "" {
			continue
		}
		text := sent.text
		if strings.HasPrefix(text, ChangesHeading+"\n") {
			text = ChangesHeading + "\n" + out.Stamp + ".]\n" + strings.TrimPrefix(text, ChangesHeading+"\n")
		}
		if opts.MaxBytes > 0 && len(text) > opts.MaxBytes {
			text = Stamp(s.pointerText(d, part, len(text)), now)
		}
		out.Parts = append(out.Parts, SentPart{Part: part, Text: text})
		out.sent = append(out.sent, sent)
	}
	return out
}

// pointerText is a part of size bytes, too long for one message, as a
// pointer to the file or folder it shows, without its stamp.
func (s *Session) pointerText(d *delivery, part Part, size int) string {
	where := s.plan.User
	switch part {
	case PartInstructions:
		where = filepath.Join(s.plan.Home, agenthome.InstructionsFile)
	case PartHome:
		where = folderShown(HomeDir(s.plan.Home))
	case PartProject:
		if len(s.plan.Projects) == 1 {
			where = folderShown(s.plan.Projects[0].Dir)
		} else {
			where = folderShown(filepath.Dir(s.plan.Projects[0].Dir))
		}
	case PartUser:
		where = folderShown(s.plan.User)
	case PartWarnings:
		where = folderShown(s.plan.Home)
	}
	notice := fmt.Sprintf("[This part is %d bytes, more than one message reaches you whole, so it is not shown. Read %s from %s before you act; each fact is a file whose description line says what it holds.]", size, d.nameOf(part), where)
	return s.plan.HeadingOf(part) + "\n\n" + notice + "\n\n" + Ending
}

// Record writes what the delivery sent to the session's records, once the
// provider has the texts.
func (d *SessionDelivery) Record() {
	for _, sent := range d.sent {
		sent.record(d.s.plan, d.s.session, d.now, d.s.report)
	}
}

// stateName is the file of the session's state of name in its records
// folder, named as a record is, so it lives and dies with them
// (pruneRecords, ForgetRecords).
func (s *Session) stateName(name string) string {
	return recordName(s.session, Part(name))
}

// ReadState is the session's state of name, nil when there is none. name
// is lower-case letters, as a part's name is.
func (s *Session) ReadState(name string) (_ []byte, err error) {
	root, err := os.OpenRoot(s.plan.Records)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open the memory records %s: %w", s.plan.Records, err)
	}
	defer closeInto(root, &err)
	file, err := root.Open(s.stateName(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open the %s state of session %s: %w", name, s.session, err)
	}
	defer closeInto(file, &err)
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the %s state of session %s: %w", name, s.session, err)
	}
	if len(data) > maxRecordBytes {
		return nil, fmt.Errorf("the %s state of session %s is over %d bytes", name, s.session, maxRecordBytes)
	}
	return data, nil
}

// WriteState replaces the session's state of name with data.
func (s *Session) WriteState(name string, data []byte) (err error) {
	if err := os.MkdirAll(s.plan.Records, 0o700); err != nil {
		return fmt.Errorf("create the memory records %s: %w", s.plan.Records, err)
	}
	root, err := os.OpenRoot(s.plan.Records)
	if err != nil {
		return fmt.Errorf("open the memory records %s: %w", s.plan.Records, err)
	}
	defer closeInto(root, &err)
	file := s.stateName(name)
	temp := file + "." + rand.Text() + ".tmp"
	if err := root.WriteFile(temp, data, 0o600); err != nil {
		return errors.Join(fmt.Errorf("write the %s state of session %s: %w", name, s.session, err), removeIfThere(root, temp))
	}
	if err := root.Rename(temp, file); err != nil {
		return errors.Join(fmt.Errorf("replace the %s state of session %s: %w", name, s.session, err), removeIfThere(root, temp))
	}
	return nil
}

// RemoveState deletes the session's state of name; one that is not there
// is gone.
func (s *Session) RemoveState(name string) (err error) {
	root, err := os.OpenRoot(s.plan.Records)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the memory records %s: %w", s.plan.Records, err)
	}
	defer closeInto(root, &err)
	return removeIfThere(root, s.stateName(name))
}
