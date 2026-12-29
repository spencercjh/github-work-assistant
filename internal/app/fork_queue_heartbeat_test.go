package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestForkQueueCollectionValidationLease(t *testing.T) {
	for _, scenario := range []string{"renewed", "expired", "deadline", "replaced", "finished", "target moved"} {
		t.Run(scenario, func(t *testing.T) {
			s, q, _, after := newQueueFixture(t)
			appendQueue(t, s, after)
			ctx, f := t.Context(), s.Config.Forks[0]
			read := func() ForkProgress {
				t.Helper()
				p, err := s.Store.ForkProgress(ctx, f.Key())
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			p := read()
			now := time.Now().Unix()
			p.Validation = &ForkValidation{ID: hash([]byte("attempt")), Round: p.Round, State: "running", StartedAt: now - 300, HeartbeatAt: now - 60, Deadline: now + 300}
			switch scenario {
			case "expired":
				p.Validation.HeartbeatAt = now - 130
			case "deadline":
				p.Validation.Deadline = now - 1
			}
			p.NextAttempt = p.Validation.Deadline
			if err := s.Store.SaveForkProgress(ctx, f.Key(), p.Revision, p, nil); err != nil {
				t.Fatal(err)
			}
			// Model a slow collection without sleeping. Only the collector's copy
			// predates the renewals. Heartbeats do not advance the revision.
			start := read()
			start.Validation.HeartbeatAt = now - 133
			syncQueueProjection(&start)
			switch scenario {
			case "renewed", "target moved":
				if err := s.Store.UpdateForkValidation(ctx, f.Key(), p.Round, p.Validation.ID, "running"); err != nil {
					t.Fatal(err)
				}
				if scenario == "target moved" {
					q.target = q.upstream
				}
			case "replaced":
				next := read()
				next.Validation.ID = hash([]byte("replacement"))
				if err := s.Store.SaveForkProgress(ctx, f.Key(), next.Revision, next, nil); err != nil {
					t.Fatal(err)
				}
			case "finished":
				if err := s.Store.UpdateForkValidation(ctx, f.Key(), p.Round, p.Validation.ID, "failed"); err != nil {
					t.Fatal(err)
				}
			}
			live := read()
			err := s.collectForkQueue(ctx, f, start, q)
			got := read()
			if scenario == "replaced" || scenario == "finished" {
				if !errors.Is(err, ErrStaleWork) || !reflect.DeepEqual(got, live) {
					t.Fatal("late collector changed a superseded attempt", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Validation, got.Queue.Batches[0].Progress.Validation) || got.ValidatedHead != "" {
				t.Fatal("inconsistent queue projection or unearned proof")
			}
			if scenario == "expired" || scenario == "deadline" {
				if got.Validation.State != "interrupted" || got.Validation.NotifiedAt == 0 || got.Wake != live.Wake+1 || got.Retries != live.Retries {
					t.Fatal("lost expiry", got.Validation, got.Wake, got.Retries)
				}
				return
			}
			if !reflect.DeepEqual(got.Validation, live.Validation) || got.Wake != live.Wake || got.Retries != live.Retries {
				t.Fatal("collector interrupted a live validation", got.Validation, live.Validation)
			}
			if scenario == "target moved" {
				if got.QueueStale == "" || got.NextAttempt != 0 {
					t.Fatal("lost target change")
				}
			} else if got.NextAttempt != live.NextAttempt || got.Revision != live.Revision {
				t.Fatal("unexpected reschedule or semantic revision", got.NextAttempt, live.NextAttempt, got.Revision, live.Revision)
			}
		})
	}
}

// Return the pre-renewal copy a long scan would have held. The store keeps the
// real heartbeat, and the actual workspace and proof write run unchanged.
type delayedQueueScan struct {
	Persistence
	observed bool
}

func (d *delayedQueueScan) ForkProgress(ctx context.Context, key string) (ForkProgress, error) {
	p, err := d.Persistence.ForkProgress(ctx, key)
	if err == nil && p.Validation != nil && p.Validation.State == "running" {
		p.Validation.HeartbeatAt -= int64(forkTestLease.Seconds()) + 1
		syncQueueProjection(&p)
		d.observed = true
	}
	return p, err
}

func TestForkQueueRenewedValidationSavesAllSteps(t *testing.T) {
	s, q, _ := newScheduledValidatedQueue(t, 2, 3)
	scan := &delayedQueueScan{Persistence: s.Store}
	s.Store = scan
	p, _, proof := portQueue(t, s, q)
	if !scan.observed || p.Validation.State != "passed" || p.Validation.ID != proof.Attempt ||
		p.ValidatedCommits == nil || len(p.ValidatedCommits.Steps) != 3 || !forkCommitProofMatches(p, false) {
		t.Fatal("missing per-commit proof after a slow queue scan", p.Validation)
	}
}
