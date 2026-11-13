package agents

// DefaultPostmortemFormat is the report the Troubleshoot page's Postmortem button writes when the account
// has no format of its own (#42462). Its sections follow the Google SRE book's example postmortem, in plain
// headings: a postmortem is shared outside the team.
// Supporting Information is not in it: the analyzer appends that section with real links.
const DefaultPostmortemFormat = `# Postmortem: [Alert] on [resource]

**Date:** [Date of the first firing, UTC]
**Status:** Draft generated from the incident's records. Review it before sharing.

| Severity | Triage priority | Duration | Detected by |
|---|---|---|---|
| [Severity at the source] | [Triage priority] | [First firing to the recorded end] | [The alert that fired] |

## Summary
[Two or three sentences: what happened, to which resource, for how long, and how it ended.]

## Impact
- **Users:** [What the investigation says about user impact; "not established" if it does not say]
- **Affected:** [The resource and anything the investigation names as affected]

## Root Causes
[The investigation's root cause, quoted rather than re-derived, with its citations. If the facts say the investigation was written for another firing, say so.]
- **Contributing factors:** [What made it worse or let it happen, from the findings, with their citations]

## Trigger
[The change or event that set it off, with its time, from the findings or the timeline; "not established" if neither names one.]

## Resolution
- **Fix:** [The fix from the incident facts, or "No fix recorded" and how the incident ended]
- **Applied by / at:** [Who applied it and when, from the facts]
- **Proof:** [What shows it worked, from the facts, or "not recorded"]
- **Tried and did not work:** [Failed or declined attempts, or "none recorded"]

## Detection
[Which alert from which source caught it, and when. If the investigation says when the problem actually began, say how long before the first firing that was; otherwise "start of the problem not established".]

## Recurrence
[The alert's other runs from the incident facts: when, how many firings, how each ended. Call out a run that came back after this fix. "None recorded" if there are none.]

## Action Items
| Action | Type | Owner | Priority | Addresses |
|---|---|---|---|---|
| [A concrete change] | [Prevent / Detect / Mitigate] | [A person the facts name for work already done; otherwise "unassigned"] | [P1 / P2 / P3] | [The finding it addresses] |

## Lessons Learned
**What went well**
- [From the facts and findings]

**What went wrong**
- [From the facts and findings]

**Where we got lucky**
- [Only what the facts or findings show, such as recovering before users were affected; leave this part out if nothing applies]

## Timeline
[Date of the first firing] (all times UTC)
[Only rows from the incident facts (key times, timeline, fix attempts, resolution), oldest first. Start a new date line when the day changes.]
- **[HH:MM]** [What happened, and who acted]
- **[HH:MM]** **[INCIDENT BEGINS / FIX APPLIED / RECOVERED / RESOLVED]** [For the key times, with the distance from the first firing as the facts give it]`
