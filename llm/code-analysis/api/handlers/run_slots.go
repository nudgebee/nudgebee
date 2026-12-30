package handlers

import "context"

// runSlots caps how many analyses run at once in this process. One process
// serves one workspace pod, and every code run for an account (people's chats,
// investigations, bee fixes, PR follow-ups) shares it. A run that builds a large
// service can take most of the pod's memory, so a handful at once got the pod
// OOM-killed and failed every run in it (#44485).
//
// Runs that may change code (fix mode, PR follow-ups) are the ones that build
// and test, so they get their own, smaller limit on top of the shared one. A
// read-only question then does not wait behind a long fix. A zero or negative
// limit means no limit.
type runSlots struct {
	all chan struct{}
	fix chan struct{}
}

func newRunSlots(maxRuns, maxFixRuns int) *runSlots {
	s := &runSlots{}
	if maxRuns > 0 {
		s.all = make(chan struct{}, maxRuns)
	}
	if maxFixRuns > 0 {
		s.fix = make(chan struct{}, maxFixRuns)
	}
	return s
}

// acquire blocks until the run may start, or ctx ends. onWait is called once,
// before blocking, when no slot is free right away. The returned release must
// be called when the run ends. A nil runSlots never blocks.
func (s *runSlots) acquire(ctx context.Context, fixRun bool, onWait func()) (release func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	// A run cancelled before it got here (cancel or lease expiry right after the
	// request was accepted) must not take a free slot and start.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waited := false
	take := func(slots chan struct{}) error {
		if slots == nil {
			return nil
		}
		select {
		case slots <- struct{}{}:
			return nil
		default:
		}
		if !waited {
			waited = true
			if onWait != nil {
				onWait()
			}
		}
		select {
		case slots <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	give := func(slots chan struct{}) {
		if slots != nil {
			<-slots
		}
	}

	// The fix slot first: a fix waiting for its turn must not hold a shared slot
	// that a read-only run could use meanwhile.
	if fixRun {
		if err := take(s.fix); err != nil {
			return nil, err
		}
	}
	if err := take(s.all); err != nil {
		if fixRun {
			give(s.fix)
		}
		return nil, err
	}
	return func() {
		give(s.all)
		if fixRun {
			give(s.fix)
		}
	}, nil
}

// isFixRun reports whether a request may change code: a PR follow-up, or fix
// mode, which an unset mode falls back to when raise_pr is set (the same rule as
// NBAgentRequest.EffectiveMode).
func isFixRun(req AgenticAnalyzeRequest) bool {
	if req.Followup {
		return true
	}
	switch req.Mode {
	case "fix":
		return true
	case "explore":
		return false
	}
	return req.RaisePR
}

// queuedProgress is the progress text a waiting run shows; llm-server relays it
// to the conversation, so it is written for the person who asked.
const (
	queuedProgress  = "Waiting for another code run in this workspace to finish before starting"
	startedProgress = "Starting the code run"
)
