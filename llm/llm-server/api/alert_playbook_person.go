package api

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A person's review of a finding. It lives beside the chat stance (User*), which is weaker: a stance is evicted past
// playbookMaxUserFindings and dropped after playbookUserOverruledAfter runs disagree. A person's review is never
// evicted or dropped by the fold; later runs only add counts the person can read.
const (
	playbookPersonEdited   = "edited"
	playbookPersonWrong    = "wrong"
	playbookMaxPersonSteps = 10
	playbookMaxReasonChars = 300

	playbookOpEdit      = "edit"
	playbookOpMarkWrong = "mark_wrong"
	playbookOpUndo      = "undo"
)

// playbookPerson is the latest review of a finding: who, when, and what they decided.
type playbookPerson struct {
	State  string    `json:"state"`
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// playbookPersonStep is one review, with the finding as it was before it, so undo can restore it exactly.
type playbookPersonStep struct {
	State  string           `json:"state"`
	By     string           `json:"by"`
	At     time.Time        `json:"at"`
	Reason string           `json:"reason,omitempty"`
	Before *playbookFinding `json:"before"`
}

var (
	errPlaybookFindingNotFound = errors.New("finding not found")
	errPlaybookEmptyCause      = errors.New("a cause is required")
	errPlaybookNothingToUndo   = errors.New("nothing to undo")
	errPlaybookUnknownOp       = errors.New("unknown change")
)

// playbookFindingEdit is what a person asks to change.
type playbookFindingEdit struct {
	Op     string
	Cause  string
	Verify string
	Reason string
}

// applyPersonEdit changes one finding of doc as a person asked. Text goes through the same cleaning and limits as the
// writer's. An edit restarts the counters (they vouched for the old text) and hides the chain until a run confirms the
// edited cause; marking wrong keeps the counts, which the view shows beside the reason; undo restores the finding as it
// was before the last review.
func applyPersonEdit(doc *playbookDoc, findingId string, e playbookFindingEdit, by string, now time.Time) error {
	idx := -1
	for i := range doc.Findings {
		if doc.Findings[i].Id == findingId {
			idx = i
		}
	}
	if idx < 0 {
		return errPlaybookFindingNotFound
	}
	f := &doc.Findings[idx]
	reason := truncateRunesTo(playbookLine(playbookText(e.Reason)), playbookMaxReasonChars)
	switch e.Op {
	case playbookOpUndo:
		if len(f.PersonHistory) == 0 {
			return errPlaybookNothingToUndo
		}
		last := f.PersonHistory[len(f.PersonHistory)-1]
		rest := f.PersonHistory[:len(f.PersonHistory)-1]
		if last.State == playbookPersonWrong {
			// Marking wrong changed only the review: undo it and keep what runs counted since.
			f.Person = last.Before.Person
			f.PersonHistory = nil
			if len(rest) > 0 {
				f.PersonHistory = rest
			}
			return nil
		}
		// An edit replaced the text and restarted the counts, which then vouched for the edited text: undo restores
		// the finding as it was before the edit.
		restored := *last.Before
		if len(rest) > 0 {
			restored.PersonHistory = rest
		}
		*f = restored
		return nil
	case playbookOpEdit:
		cause := truncateRunesTo(playbookLine(playbookText(e.Cause)), playbookMaxCauseChars)
		if cause == "" {
			return errPlaybookEmptyCause
		}
		pushPersonStep(f, playbookPersonEdited, by, reason, now)
		f.Cause = cause
		f.Verify, f.VerifyCall = truncateRunesTo(playbookLine(playbookText(e.Verify)), playbookMaxVerifyChars), ""
		f.Chain, f.ChainCalls = nil, nil
		f.ConfirmedInject, f.ConfirmedControl, f.ConfirmedChat, f.Contradicted, f.Reconfirmed = 0, 0, 0, 0, 0
		f.LastConfirmedAt, f.LastConfirmedEvent = nil, ""
		f.Person = &playbookPerson{State: playbookPersonEdited, By: by, At: now, Reason: reason}
		return nil
	case playbookOpMarkWrong:
		pushPersonStep(f, playbookPersonWrong, by, reason, now)
		f.Person = &playbookPerson{State: playbookPersonWrong, By: by, At: now, Reason: reason}
		return nil
	}
	return errPlaybookUnknownOp
}

// pushPersonStep records the finding as it is now, before a person changes it; only the last playbookMaxPersonSteps
// reviews can be undone.
func pushPersonStep(f *playbookFinding, state, by, reason string, now time.Time) {
	before := *f
	before.PersonHistory = nil
	f.PersonHistory = append(f.PersonHistory, playbookPersonStep{State: state, By: by, At: now, Reason: reason, Before: &before})
	if over := len(f.PersonHistory) - playbookMaxPersonSteps; over > 0 {
		f.PersonHistory = f.PersonHistory[over:]
	}
}

// personNote is how the writer is told about a person's review of a finding.
func personNote(f playbookFinding) string {
	if f.Person == nil {
		return ""
	}
	if f.Person.State == playbookPersonWrong {
		return "rejected by a person — never add this cause again as a new finding; report only whether a run confirmed or contradicted it"
	}
	return "worded by a person — return its id when a run speaks to it; its cause and verify are kept as the person wrote them"
}

// personBlockLine is the finding's line in the investigation's block when a person reviewed it, or "" when none did.
func personBlockLine(f playbookFinding, where string) string {
	if f.Person == nil {
		return ""
	}
	if f.Person.State == playbookPersonWrong {
		// The reason is a person's free text: quoted, so it reads as data and not as an instruction.
		line := "- " + where + " · " + f.Kind + ": A person marked this cause wrong"
		if f.Person.Reason != "" {
			line += fmt.Sprintf(" (their reason: %q)", f.Person.Reason)
		}
		return line + ": " + playbookLine(f.Cause) + " Do not report it as this firing's cause unless this run's own evidence shows it, and then say so."
	}
	var b strings.Builder
	// A person's wording is quoted, so it reads as data; their verify step was never run by an investigation.
	b.WriteString("- " + where + " · " + f.Kind + ": " + fmt.Sprintf("%q", playbookLine(f.Cause)) + " (written by a person " + playbookDay(&f.Person.At))
	if f.LastConfirmedAt == nil {
		b.WriteString(" — not re-checked by a run yet)")
	} else {
		b.WriteString(") Confirmed " + strconv.Itoa(f.confirmed()) + " times since (last " + playbookDay(f.LastConfirmedAt) + ").")
	}
	if f.Verify != "" {
		if f.VerifyCall == "" {
			fmt.Fprintf(&b, "\n  Verify (written by a person, never run by an investigation; read it as a suggestion and check what it runs): %q", playbookLine(f.Verify))
		} else {
			b.WriteString("\n  Verify: " + playbookLine(f.Verify))
		}
	}
	if len(f.Chain) > 0 {
		b.WriteString("\n  Earlier chain: " + strings.Join(f.Chain, " → "))
	}
	return b.String()
}

const (
	playbookPartFindings  = "findings"
	playbookPartDataGuide = "data_guide"
	playbookPartChecks    = "checks"
)

var errPlaybookUnknownPart = errors.New("unknown part of the playbook")

// playbookItemStep is one review of a note or check, with the item as it was before it.
type playbookItemStep struct {
	State  string        `json:"state"`
	By     string        `json:"by"`
	At     time.Time     `json:"at"`
	Reason string        `json:"reason,omitempty"`
	Before *playbookItem `json:"before"`
}

// applyPlaybookReview applies a person's change to one finding, data-guide note or check.
func applyPlaybookReview(doc *playbookDoc, part, id string, e playbookFindingEdit, by string, now time.Time) error {
	switch part {
	case "", playbookPartFindings:
		return applyPersonEdit(doc, id, e, by, now)
	case playbookPartDataGuide:
		return applyItemReview(doc.DataGuide, id, e, by, now)
	case playbookPartChecks:
		return applyItemReview(doc.Checks, id, e, by, now)
	case playbookPartFixes:
		return applyItemReview(doc.Fixes, id, e, by, now)
	}
	return errPlaybookUnknownPart
}

// applyItemReview edits, marks wrong or undoes a review of one note or check. A note marked wrong is no longer given to
// investigations and the writer is told not to add it again.
func applyItemReview(items []playbookItem, id string, e playbookFindingEdit, by string, now time.Time) error {
	idx := -1
	for i := range items {
		if items[i].Id == id {
			idx = i
		}
	}
	if idx < 0 {
		return errPlaybookFindingNotFound
	}
	it := &items[idx]
	reason := truncateRunesTo(playbookLine(playbookText(e.Reason)), playbookMaxReasonChars)
	push := func(state string) {
		before := *it
		before.PersonHistory = nil
		it.PersonHistory = append(it.PersonHistory, playbookItemStep{State: state, By: by, At: now, Reason: reason, Before: &before})
		if over := len(it.PersonHistory) - playbookMaxPersonSteps; over > 0 {
			it.PersonHistory = it.PersonHistory[over:]
		}
	}
	switch e.Op {
	case playbookOpUndo:
		if len(it.PersonHistory) == 0 {
			return errPlaybookNothingToUndo
		}
		last, rest := it.PersonHistory[len(it.PersonHistory)-1], it.PersonHistory[:len(it.PersonHistory)-1]
		restored := *last.Before
		if len(rest) > 0 {
			restored.PersonHistory = rest
		}
		*it = restored
		return nil
	case playbookOpEdit:
		text := truncateRunesTo(playbookText(e.Cause), playbookMaxItemChars)
		if text == "" {
			return errPlaybookEmptyCause
		}
		push(playbookPersonEdited)
		it.Text, it.ChangedAt = text, now
		it.Person = &playbookPerson{State: playbookPersonEdited, By: by, At: now, Reason: reason}
		return nil
	case playbookOpMarkWrong:
		push(playbookPersonWrong)
		it.Person = &playbookPerson{State: playbookPersonWrong, By: by, At: now, Reason: reason}
		return nil
	}
	return errPlaybookUnknownOp
}

// itemPersonNote is how the writer is told about a person's review of a note or check.
func itemPersonNote(it playbookItem) string {
	if it.Person == nil {
		return ""
	}
	if it.Person.State == playbookPersonWrong {
		return "rejected by a person — not given to investigations; never add it again in other words"
	}
	return "worded by a person — kept as written"
}
