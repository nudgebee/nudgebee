package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"
	commonv1 "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

// maxReportedFailures caps the schedule ids listed in a reseal result.
const maxReportedFailures = 100

// ScheduleResealResult counts what a reseal pass did.
type ScheduleResealResult struct {
	Scanned   int      `json:"scanned"`
	Resealed  int      `json:"resealed"`
	Unchanged int      `json:"unchanged"`
	Failed    int      `json:"failed"`
	FailedIDs []string `json:"failed_ids,omitempty"`
}

// ScheduleResealer re-encrypts the workflow arguments and memo stored in each
// tenant schedule under the codec's primary key.
//
// Temporal keeps a schedule's action payloads exactly as they were encoded when
// the schedule was saved, and copies them into every run it starts. Tenant
// schedules don't expire, so without a reseal they keep payloads sealed under a
// retired key forever. ScheduleHandle.Update alone doesn't help: the SDK hands
// back the stored payloads and writes them again untouched, so each one is
// decrypted and sealed again here.
type ScheduleResealer struct {
	schedules client.ScheduleClient
	codec     *EncryptionCodec
}

func NewScheduleResealer(schedules client.ScheduleClient, codec *EncryptionCodec) *ScheduleResealer {
	return &ScheduleResealer{schedules: schedules, codec: codec}
}

// Run reseals every schedule whose payloads are not yet under the primary key,
// system ones included: they re-encode at boot, but a pod still on the old key
// that restarts mid-rollout would seal them under it again, and resealing is
// harmless. It is idempotent: a schedule already under the primary key is left
// alone, so running it again only picks up what an earlier pass missed. It
// stops early when ctx is cancelled; the counts cover what it did by then.
func (r *ScheduleResealer) Run(ctx context.Context) (ScheduleResealResult, error) {
	// Update rebuilds each schedule's action header from ctx. Without this every
	// run those schedules start would carry the caller's trace and baggage.
	ctx = baggage.ContextWithoutBaggage(trace.ContextWithSpanContext(ctx, trace.SpanContext{}))
	var res ScheduleResealResult
	iter, err := r.schedules.List(ctx, client.ScheduleListOptions{PageSize: 100})
	if err != nil {
		return res, fmt.Errorf("list schedules: %w", err)
	}
	for iter.HasNext() {
		entry, err := iter.Next()
		if err != nil {
			return res, fmt.Errorf("list schedules: %w", err)
		}
		res.Scanned++
		changed, err := r.resealOne(ctx, entry.ID)
		switch {
		case err != nil:
			slog.Warn("schedule reseal failed", "schedule_id", entry.ID, "error", err)
			res.Failed++
			if len(res.FailedIDs) < maxReportedFailures {
				res.FailedIDs = append(res.FailedIDs, entry.ID)
			}
		case changed:
			res.Resealed++
		default:
			res.Unchanged++
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
	}
	return res, nil
}

func (r *ScheduleResealer) resealOne(ctx context.Context, id string) (bool, error) {
	changed := false
	err := r.schedules.GetHandle(ctx, id).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			changed = false
			action, ok := in.Description.Schedule.Action.(*client.ScheduleWorkflowAction)
			if !ok {
				return nil, temporal.ErrSkipScheduleUpdate
			}
			for i, arg := range action.Args {
				resealed, did, err := r.resealValue(arg)
				if err != nil {
					return nil, fmt.Errorf("arg %d: %w", i, err)
				}
				action.Args[i] = resealed
				changed = changed || did
			}
			for k, v := range action.Memo {
				resealed, did, err := r.resealValue(v)
				if err != nil {
					return nil, fmt.Errorf("memo %q: %w", k, err)
				}
				action.Memo[k] = resealed
				changed = changed || did
			}
			if !changed {
				return nil, temporal.ErrSkipScheduleUpdate
			}
			return &client.ScheduleUpdate{Schedule: &in.Description.Schedule}, nil
		},
	})
	return changed, err
}

// resealValue reseals v when it is a stored payload that isn't under the
// primary key. Describe returns every stored arg and memo as a payload.
func (r *ScheduleResealer) resealValue(v any) (any, bool, error) {
	p, ok := v.(*commonv1.Payload)
	if !ok {
		return nil, false, errors.New("stored value is not a payload")
	}
	if !r.codec.NeedsReseal(p) {
		return p, false, nil
	}
	resealed, err := r.codec.Reseal(p)
	if err != nil {
		return nil, false, err
	}
	return resealed, true, nil
}
