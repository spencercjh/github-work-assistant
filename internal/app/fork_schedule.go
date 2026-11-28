package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ForkScheduleConfig struct {
	IntervalDays        int    `json:"interval_days"`
	AnchorUTC           string `json:"anchor_utc"`
	MaxFirstParentItems int    `json:"max_first_parent_items_per_pr"`
}

type ForkScheduleWindow struct {
	Slot      int64  `json:"slot"`
	After     string `json:"after"`
	Through   string `json:"through"`
	BatchSize int    `json:"batch_size"`
	Policy    string `json:"policy"`
	Closed    bool   `json:"closed,omitempty"`
}

func (c ForkScheduleConfig) validate() error {
	anchor, err := time.Parse(time.RFC3339, c.AnchorUTC)
	if err != nil || !strings.HasSuffix(c.AnchorUTC, "Z") || anchor.Unix() <= 0 || anchor.Nanosecond() != 0 ||
		c.IntervalDays < 1 || c.IntervalDays > 365 || c.MaxFirstParentItems < 1 || c.MaxFirstParentItems > 50 {
		return errors.New("fork schedule requires a UTC anchor in whole seconds, interval_days in 1..365 and max_first_parent_items_per_pr in 1..50")
	}
	return nil
}

func (c ForkScheduleConfig) dueSlot(now int64) int64 {
	anchor, err := time.Parse(time.RFC3339, c.AnchorUTC)
	if err != nil || c.IntervalDays < 1 || now < anchor.Unix() {
		return 0
	}
	seconds := int64(c.IntervalDays) * 86400
	return now - (now-anchor.Unix())%seconds
}

func forkWindowActive(p ForkProgress) bool {
	return p.ScheduleWindow != nil && !p.ScheduleWindow.Closed
}

// Check first-parent membership, not just ancestry. An upstream rebase can
// retain a pinned commit as a merge parent while replacing the mainline.
func forkMainlineRange(ctx context.Context, r *forkGitRepository, after, head string) ([]string, error) {
	if !shaRE.MatchString(after) || !shaRE.MatchString(head) {
		return nil, errors.New("upstream range requires full revisions")
	}
	text, err := r.run(ctx, "rev-list", "--first-parent", head, "^"+after)
	if err != nil {
		return nil, fmt.Errorf("read upstream mainline: %w", err)
	}
	commits := strings.Fields(text)
	if len(commits) == 0 && after == head {
		return commits, nil
	}
	if len(commits) > 0 {
		// Negative revision traversal can exclude a common ancestor even if
		// after is on a side branch. Check the parent of the oldest result.
		parent, err := r.run(ctx, "rev-parse", commits[len(commits)-1]+"^1")
		if err == nil && parent == after {
			return commits, nil
		}
	}
	return nil, errors.New("baseline is not on the current upstream first-parent history; reconcile rewritten or divergent history")
}

func checkForkMainline(ctx context.Context, f ForkSpec, p ForkProgress, latest string) error {
	if f.StartAfter == "" && f.Validation == nil {
		return nil
	}
	cursor := p.LastSuccess
	if cursor == "" {
		cursor = f.StartAfter
	}
	if p.Upstream != "" && p.Phase != "synced" && p.Phase != "accounted" {
		cursor = p.Upstream
	}
	if p.Queue != nil && len(p.Queue.Batches) > 0 {
		cursor = p.Queue.Batches[len(p.Queue.Batches)-1].Progress.Upstream
	}
	if forkWindowActive(p) {
		cursor = p.ScheduleWindow.Through
	}
	if cursor == "" {
		return nil
	}
	return withForkGitRepository(ctx, f.queueGitSpec(), func(r *forkGitRepository) error {
		if err := r.ensureCommit(ctx, f.Upstream.Repo, latest); err != nil {
			return err
		}
		if err := r.ensureCommit(ctx, f.Upstream.Repo, cursor); err != nil {
			return err
		}
		_, err := forkMainlineRange(ctx, r, cursor, latest)
		return err
	})
}

// Called only from periodic collection. Work-context refreshes must never
// replace the round that a caller is still completing.
func (s *Service) advanceForkSchedule(ctx context.Context, f ForkSpec, now time.Time) error {
	p, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil {
		return err
	}
	if p.SpecVersion != f.Version() {
		return ErrStaleWork
	}
	// A retired serial round still owns its source range. Retry it on the
	// existing serial path before the queue starts issuing successors.
	if f.Queue != nil && (p.Queue != nil || p.Phase != "restart") {
		return s.advanceForkQueueSchedule(ctx, f, p, now)
	}
	switch p.Phase {
	case "scheduled", "awaiting-batch", "synced", "accounted", "restart":
	default:
		return nil
	}
	window := p.ScheduleWindow
	restart := p.Phase == "restart"
	slot := f.Schedule.dueSlot(now.Unix())
	if !restart && !forkWindowActive(p) && (slot == 0 || (window != nil && slot <= window.Slot)) {
		return nil
	}

	body, version, err := s.Store.Snapshot(ctx, f.Key())
	if err != nil {
		return err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(body, &snapshot); err != nil {
		return err
	}
	facts, pull := snapshot.Objects["fork"], snapshot.Objects["pull"]
	if facts["round"] != p.Round {
		return ErrStaleWork
	}
	if err := checkScheduledForkCompletion(p, snapshot); err != nil {
		return err
	}
	if restart && (pull["state"] != "closed" || pull["merged"] != false) && !unpublishedForkBatch(p, facts, pull) {
		return errors.New("scheduled batch restart requires an unpublished or closed, unmerged batch")
	}
	after := p.LastSuccess
	if after == "" {
		after = f.StartAfter
	}
	if restart {
		after = p.BatchAfter
	} else if !forkWindowActive(p) {
		window = &ForkScheduleWindow{Slot: slot, After: after, Through: p.ObservedUpstream,
			BatchSize: f.Schedule.MaxFirstParentItems, Policy: hash(canonical(f.Schedule))}
	}
	if !restart && after == window.Through {
		// Preserve the completed round and its snapshot. Advancing the calendar
		// is bookkeeping and does not need another work notification.
		closed := *window
		closed.Closed = true
		next := p
		next.ScheduleWindow = &closed
		return s.Store.StartForkBatch(ctx, f, p, next, ForkObservation{}, version)
	}

	var count int
	var through, reason string
	if restart {
		// Retry the original source slice even if it started manually before
		// scheduling was enabled. Do not consume a slot for that manual batch.
		count, through, reason = len(p.BatchCommits), p.Upstream, p.BatchReason
	} else {
		count, through = window.BatchSize, window.Through
		reason = "Scheduled upstream window " + time.Unix(window.Slot, 0).UTC().Format(time.RFC3339)
	}
	var next ForkProgress
	var o ForkObservation
	if err = withForkGitRepository(ctx, f, func(repo *forkGitRepository) error {
		var selectErr error
		next, o, selectErr = selectAdaptedForkBatch(ctx, repo, f, p, snapshot, after, through, count, reason, now)
		return selectErr
	}); err != nil {
		return err
	}
	next.ScheduleWindow = window
	return s.Store.StartForkBatch(ctx, f, p, next, o, version)
}

func (s *Service) advanceForkQueueSchedule(ctx context.Context, f ForkSpec, p ForkProgress, now time.Time) error {
	if queueValidationRunning(p) {
		return nil
	}
	if p.Queue == nil && p.Phase != "scheduled" && p.Phase != "awaiting-batch" && !queueBatchFinished(p) {
		return nil
	}
	slot := f.Schedule.dueSlot(now.Unix())
	window := p.ScheduleWindow
	if !forkWindowActive(p) && (slot == 0 || (window != nil && slot <= window.Slot)) {
		return nil
	}
	body, version, err := s.Store.Snapshot(ctx, f.Key())
	if err != nil {
		return err
	}
	var snapshot Snapshot
	if err = json.Unmarshal(body, &snapshot); err != nil {
		return err
	}
	if snapshot.Objects["fork"]["round"] != p.Round {
		return ErrStaleWork
	}
	if p.Queue == nil {
		if err := checkScheduledForkCompletion(p, snapshot); err != nil {
			return err
		}
	}
	guide, err := (WorkDefinition{Key: f.Key(), Fork: &f}).Guide(s.Config)
	if err != nil {
		return err
	}
	completed := p.LastSuccess
	if completed == "" {
		completed = f.StartAfter
	}
	frontier := completed
	if p.Queue != nil && len(p.Queue.Batches) > 0 {
		frontier = p.Queue.Batches[len(p.Queue.Batches)-1].Progress.Upstream
	}
	if !forkWindowActive(p) {
		window = &ForkScheduleWindow{Slot: slot, After: completed, Through: p.ObservedUpstream,
			BatchSize: f.Schedule.MaxFirstParentItems, Policy: hash(canonical(f.Schedule))}
	}
	next := cloneForkProgress(p)
	windowCopy := *window
	next.ScheduleWindow = &windowCopy
	if completed == window.Through {
		windowCopy.Closed = true
	}
	if windowCopy.Closed || frontier == window.Through || queueAppendBlock(p, f, guide.Version) != "" {
		if p.ScheduleWindow != nil && *p.ScheduleWindow == windowCopy {
			return nil
		}
		return s.Store.StartForkBatch(ctx, f, p, next, ForkObservation{}, version)
	}
	input := ForkBatchInput{Count: window.BatchSize, Reason: "Scheduled upstream window " + time.Unix(window.Slot, 0).UTC().Format(time.RFC3339)}
	next, observation, err := planQueuedForkBatch(ctx, f, next, snapshot, guide, input, now)
	if err != nil {
		return err
	}
	return s.Store.StartForkBatch(ctx, f, p, next, observation, version)
}

func checkScheduledForkCompletion(p ForkProgress, snapshot Snapshot) error {
	facts, pull := snapshot.Objects["fork"], snapshot.Objects["pull"]
	if p.Phase == "synced" && (pull["merged"] != true || facts["merge_verified"] != true || !validForkProofHead(p)) {
		return errors.New("previous scheduled merge no longer matches its proof")
	}
	if p.Phase == "accounted" && !forkAccountedTargetMatches(p, facts) {
		return errors.New("target no longer contains the last verified no-change baseline")
	}
	return nil
}
