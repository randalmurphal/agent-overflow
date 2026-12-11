package memory

import "time"

// SessionDelivery is one hook run's delivery of every part of a plan to a
// provider session that takes all of them in one hook output, as agy's
// PreInvocation hook does (agy.RunMemoryContext). Each part is
// worked out as RunHook works out its own run of that part.
type SessionDelivery struct {
	// Texts are what the run sends, one per part with something to send,
	// in delivery order; none when nothing changed.
	Texts []string

	plan    Plan
	session string
	now     time.Time
	parts   []partDelivery
	report  *HookReport
}

// DeliverToSession reads the plan in planFile and works out each part's
// delivery to session as of now: as a prompt's run of RunHook works it out,
// or as a start's, the whole part, when whole is set. A folder or record
// that cannot be read goes to report and the delivery goes on. A plan that
// cannot be read, or that has no records folder, is the error, and nothing
// is sent.
func DeliverToSession(planFile, session string, whole bool, now time.Time, report *HookReport) (*SessionDelivery, error) {
	plan, err := readPlan(planFile)
	if err != nil {
		return nil, err
	}
	if err := plan.validateFor(AtPrompt, PartUser); err != nil {
		return nil, err
	}
	event := AtPrompt
	if whole {
		event = AtSessionStart
	}
	d := readDelivery(plan, now, "")
	for _, problem := range d.errs {
		report.Printf("%v\n", problem)
	}
	out := &SessionDelivery{plan: plan, session: session, now: now, report: report}
	for _, part := range plan.Parts() {
		sent := deliverPart(plan, d, event, part, session, now, report)
		if sent.text == "" {
			continue
		}
		out.Texts = append(out.Texts, sent.text)
		out.parts = append(out.parts, sent)
	}
	return out, nil
}

// Record writes what the delivery sent to the session's records, once the
// provider has the texts.
func (d *SessionDelivery) Record() {
	for _, sent := range d.parts {
		sent.record(d.plan, d.session, d.now, d.report)
	}
}
