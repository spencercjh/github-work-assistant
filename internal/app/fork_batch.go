package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const adaptedBatches = "adapted-batches"

type ForkBatchInput struct {
	WorkInput
	After  string `json:"after"`
	Count  int    `json:"count"`
	Reason string `json:"reason"`
}

func validForkProofHead(p ForkProgress) bool {
	if !shaRE.MatchString(p.ValidatedHead) {
		return false
	}
	if p.SyncMode == adaptedBatches || p.BatchID != "" {
		if !shaRE.MatchString(p.BatchAfter) || len(p.BatchCommits) == 0 || p.BatchCommits[len(p.BatchCommits)-1] != p.Upstream {
			return false
		}
		if p.SyncMode == adaptedBatches {
			return p.ValidatedHead != p.InitialTarget && (len(p.BatchSources) == 0 || forkCommitProofMatches(p, false))
		}
	}
	return p.SyncMode == "" && (p.ValidatedHead == p.Upstream || p.ValidatedResolution.matches(p.Upstream, p.ValidatedBase, p.ValidatedHead, p.ValidatedTree))
}

// Select the oldest next mainline changes. First-parent order preserves merge
// dependencies; timestamps are not an ordering or evidence of incorporation.
func nextForkBatch(ctx context.Context, repo *forkGitRepository, after, latest string, count int) ([]string, error) {
	if !shaRE.MatchString(after) || !shaRE.MatchString(latest) || count < 1 || count > 50 {
		return nil, errors.New("batch requires a full baseline SHA and count in 1..50")
	}
	pending, err := forkMainlineRange(ctx, repo, after, latest)
	if err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return nil, errors.New("no upstream mainline changes after this cursor")
	}
	if count > len(pending) {
		count = len(pending)
	}
	batch := make([]string, count)
	for i := range count {
		batch[i] = pending[len(pending)-1-i]
	}
	return batch, nil
}

// An explicit executor operation starts a bounded adaptation batch. The first
// baseline is documented scope, never a fabricated successful synchronization.
// A published unfinished round cannot be silently replaced.
func (s *Service) StartForkBatch(ctx context.Context, in ForkBatchInput) (ForkProgress, error) {
	if strings.TrimSpace(in.Reason) == "" || len(in.Reason) > 4000 || in.Count < 1 || in.Count > 50 {
		return ForkProgress{}, errors.New("a batch requires a rationale (1..4000 bytes) and count in 1..50")
	}
	if _, err := s.RefreshWorkContext(ctx, in.EventID); err != nil {
		return ForkProgress{}, err
	}
	w, err := s.checkWork(ctx, in.WorkInput, "coordinate")
	if err != nil {
		return ForkProgress{}, err
	}
	f, ok := s.Config.Fork(w.Event.Key)
	if !ok || w.Fork == nil || (w.Guide.ForkSyncMode != adaptedBatches && f.Queue == nil) || w.Guide.Mode != "local-edit" || f.queueGitSpec().LocalRepository == "" || w.Task == nil || w.Task.TaskID != in.TaskID || w.Task.GuideVersion != in.GuideVersion || w.Task.EvidenceVersion != in.EvidenceVersion {
		return ForkProgress{}, ErrWorkDenied
	}
	if f.Schedule != nil {
		return *w.Fork, errors.New("periodic collection opens batches within the configured schedule")
	}
	p := *w.Fork
	var snapshot Snapshot
	if json.Unmarshal(w.Snapshot, &snapshot) != nil {
		return p, ErrStaleWork
	}
	facts, pull := snapshot.Objects["fork"], snapshot.Objects["pull"]
	retired := p.Phase == "restart" && (pull["state"] == "closed" && pull["merged"] == false ||
		(f.Validation != nil && unpublishedForkBatch(p, facts, pull)))
	serialRetry := p.Queue == nil && retired && f.Validation != nil
	if forkWindowActive(p) && !serialRetry {
		if p.LastSuccess != p.ScheduleWindow.Through {
			return p, errors.New("resume scheduled collection to finish the pinned upstream window")
		}
		// RefreshWorkContext has already checked a queue's accepted target
		// ancestry. A serial completion still needs its observed proof.
		if p.Queue == nil {
			if err := checkScheduledForkCompletion(p, snapshot); err != nil {
				return p, err
			}
		}
		closed := *p.ScheduleWindow
		closed.Closed = true
		p.ScheduleWindow = &closed
	}
	if f.Queue != nil && !serialRetry {
		w.Fork = &p
		return s.startQueuedForkBatch(ctx, in, w, f)
	}
	if p.Phase != "synced" && p.Phase != "accounted" && !retired && (p.PR != 0 || str(facts["remote_head"]) != "") {
		return p, errors.New("finish or explicitly retire the published round before selecting another batch")
	}
	after := p.LastSuccess
	if after == "" && p.SyncMode == adaptedBatches {
		after = p.BatchAfter // Retrying an unpublished batch must not skip it.
	}
	if after == "" {
		after = f.StartAfter
	}
	if after == "" {
		after = in.After
	} else if in.After != "" && in.After != after {
		return p, errors.New("batch must resume after the configured baseline, verified cursor or unfinished baseline")
	}
	if f.Validation != nil && (queueValidationRunning(p) || (p.Phase == "accounted" && !forkAccountedTargetMatches(p, facts))) {
		return p, errors.New("finish running validation or reconcile the last verified no-change target before retrying")
	}
	if p.Phase == "synced" && p.SyncMode == adaptedBatches && (pull["merged"] != true || facts["merge_verified"] != true || !validForkProofHead(p)) {
		return p, errors.New("previous batch merge no longer matches its proof")
	}
	through, count := p.ObservedUpstream, in.Count
	if f.Validation != nil && p.SyncMode == adaptedBatches && p.Phase != "synced" && p.Phase != "accounted" {
		// Retry the same range on the current target, including mapping for
		// every source item once an initial slice has been selected.
		through, count = p.Upstream, len(p.BatchCommits)
	}
	var next ForkProgress
	var o ForkObservation
	err = withForkGitRepository(ctx, f, func(repo *forkGitRepository) error {
		var selectErr error
		next, o, selectErr = selectAdaptedForkBatch(ctx, repo, f, p, snapshot, after, through, count, in.Reason, time.Now())
		return selectErr
	})
	if err != nil {
		return p, err
	}
	// Recheck current ownership, policy and the input snapshot after local work.
	fresh, err := s.checkWork(ctx, in.WorkInput, "coordinate")
	if err != nil {
		return p, err
	}
	if fresh.Fork == nil || fresh.Fork.Revision != p.Revision {
		return p, ErrStaleWork
	}
	if err = s.Store.StartForkBatch(ctx, f, p, next, o, in.EvidenceVersion); err != nil {
		return p, err
	}
	return s.Store.ForkProgress(ctx, f.Key())
}

func unpublishedForkBatch(p ForkProgress, facts, pull map[string]any) bool {
	return p.PR == 0 && pull == nil && str(facts["remote_head"]) == ""
}

func selectAdaptedForkBatch(ctx context.Context, repo *forkGitRepository, f ForkSpec, p ForkProgress, snapshot Snapshot, after, through string, count int, reason string, now time.Time) (ForkProgress, ForkObservation, error) {
	var next ForkProgress
	var o ForkObservation
	if err := repo.ensureCommit(ctx, f.Upstream.Repo, through); err != nil {
		return next, o, err
	}
	if err := repo.ensureCommit(ctx, f.Upstream.Repo, after); err != nil {
		return next, o, err
	}
	batch, err := nextForkBatch(ctx, repo, after, through, count)
	if err != nil {
		return next, o, err
	}
	target := str(snapshot.Objects["fork"]["target_sha"])
	if !shaRE.MatchString(target) {
		return next, o, ErrStaleWork
	}
	if err = repo.ensureCommit(ctx, f.Target.Repo, target); err != nil {
		return next, o, err
	}
	end := batch[len(batch)-1]
	round := hash([]byte(fmt.Sprintf("%s:%s:%s:%s:%d", f.Key(), after, end, target, p.Revision+1)))
	baseline := p.AdaptationBaseline
	if baseline == "" {
		baseline = after
	}
	next = ForkProgress{AdaptationBaseline: baseline, PrivateRepos: p.PrivateRepos, SpecVersion: p.SpecVersion,
		SyncMode: adaptedBatches, Round: round, Phase: "working", BatchAfter: after, BatchCommits: batch,
		BatchReason: reason, Upstream: end, InitialTarget: target, ObservedUpstream: p.ObservedUpstream,
		Branch: "ghraft/sync/" + f.ID + "/" + round[:12], LastSuccess: p.LastSuccess,
		ScheduleWindow: p.ScheduleWindow, NextAttempt: now.Add(4 * time.Hour).Unix()}
	if f.Validation != nil {
		next.BatchSources, err = forkBatchSources(ctx, repo, after, batch)
		if err != nil {
			return next, o, err
		}
	}
	contains, err := repo.contains(ctx, end, target)
	o = ForkObservation{Classification: snapshot.Classification, Upstream: p.ObservedUpstream,
		Target: target, ContainsPinned: contains, Objects: Objects{}}
	return next, o, err
}

// Each mainline item contributes precisely the graph newly reachable from that
// item, including side merges and the mainline merge's own resolution.
func forkBatchSources(ctx context.Context, repo *forkGitRepository, after string, batch []string) ([]string, error) {
	var sources []string
	for _, sha := range batch {
		out, err := repo.run(ctx, "rev-list", "--reverse", "--topo-order", sha, "^"+after)
		if err != nil {
			return nil, fmt.Errorf("expand source item %s: %w", sha, err)
		}
		rows := strings.Fields(out)
		if len(rows) == 0 || rows[len(rows)-1] != sha {
			return nil, errors.New("source inventory does not end at the selected mainline commit")
		}
		sources = append(sources, rows...)
		after = sha
	}
	return sources, nil
}

// The round transition and new event commit atomically; discussion identity,
// owner, old workspace and report history are deliberately preserved.
func (s *Store) StartForkBatch(ctx context.Context, f ForkSpec, expected, next ForkProgress, o ForkObservation, version string) error {
	tx, err := s.db.BeginWrite(ctx, "resource:"+f.Key())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := readForkProgress(ctx, tx, f.Key())
	if err != nil {
		return err
	}
	var current string
	if err = tx.QueryRowContext(ctx, `SELECT version_hash FROM ghraft_snapshots WHERE resource_key=?`, f.Key()).Scan(&current); err != nil {
		return err
	}
	if p.Revision != expected.Revision || p.Round != expected.Round || p.SpecVersion != next.SpecVersion || (version != "" && version != current) {
		return ErrStaleWork
	}
	// Pinning or consuming a calendar slot without selecting a batch must not
	// replace the observed PR or create a work event.
	if next.Round == p.Round && f.Schedule != nil && next.ScheduleWindow != nil && o.Target == "" &&
		!reflect.DeepEqual(p.ScheduleWindow, next.ScheduleWindow) {
		p.ScheduleWindow = next.ScheduleWindow
		p.Revision++
		if err = writeForkProgress(ctx, tx, f.Key(), p); err != nil {
			return err
		}
		return tx.Commit()
	}
	if f.Validation != nil && p.Queue == nil && p.Round != "" && next.Round != p.Round && queueBatchFinished(p) {
		var body string
		if err = tx.QueryRowContext(ctx, `SELECT body FROM ghraft_snapshots WHERE resource_key=?`, f.Key()).Scan(&body); err != nil {
			return err
		}
		var snapshot Snapshot
		if err = json.Unmarshal([]byte(body), &snapshot); err != nil {
			return err
		}
		// Keep the verified identities and evidence digest within permanent
		// metadata. Raw PR content follows normal snapshot/event retention.
		proof := struct {
			Progress     ForkProgress `json:"progress"`
			EvidenceHash string       `json:"evidence_hash"`
			PR           int          `json:"pr"`
			Head         string       `json:"head"`
			Base         string       `json:"base"`
			Merge        string       `json:"merge"`
		}{p, current, p.PR, p.ValidatedHead, p.ValidatedBase, str(snapshot.Objects["fork"]["merge_commit_sha"])}
		if err = tx.Upsert(ctx, &metaRecord{"fork-commit-archive:" + hash([]byte(f.Key()+":"+p.Round)), string(canonical(proof))}, []string{"name"}, nil); err != nil {
			return err
		}
	}
	if p.Queue != nil {
		for _, b := range p.Queue.Batches {
			i := queueIndex(next, b.Progress.BatchID)
			if i >= 0 && next.Queue.Batches[i].Progress.Round == b.Progress.Round {
				continue
			}
			// Archive retired generations only, atomically with replacement.
			if err = tx.Upsert(ctx, &metaRecord{queueArchiveName(f.Key(), b.Progress.Round), string(queueArchive(b))}, []string{"name"}, []string{"value"}); err != nil {
				return err
			}
		}
	}
	if next.Queue != nil {
		if i := queueIndex(next, next.BatchID); i >= 0 {
			next.Queue.Batches[i].Observation = o
		}
		syncQueueProjection(&next)
		for _, b := range next.Queue.Batches {
			if b.Observation.PR > 0 {
				if err = associateForkPR(ctx, tx, f, b.Observation.PR); err != nil {
					return err
				}
			}
		}
	}
	// A queue scan can outlast the lease it read before the network calls.
	// Heartbeats don't advance Revision. Decide recovery under the write lock
	// using the current attempt, including its original deadline.
	if version == "" && next.Queue != nil && p.Validation != nil && p.Validation.State == "running" {
		if next.BatchID != p.BatchID || next.Round != p.Round || p.Validation.Round != p.Round ||
			next.Validation == nil || next.Validation.ID != p.Validation.ID {
			return ErrStaleWork
		}
		next.Validation = p.Validation
		recoverForkValidation(&next, time.Now().Unix())
		if next.QueueStale != "" {
			next.NextAttempt = 0
		}
	} else if p.Validation != nil && next.Validation != nil && p.Validation.ID == next.Validation.ID && p.Validation.HeartbeatAt > next.Validation.HeartbeatAt {
		next.Validation.HeartbeatAt = p.Validation.HeartbeatAt
	}
	syncQueueProjection(&next)
	next.Revision = p.Revision
	if !reflect.DeepEqual(p, next) {
		next.Revision++
	}
	if err = writeForkProgress(ctx, tx, f.Key(), next); err != nil {
		return err
	}
	if _, err = s.observeTx(ctx, tx, f.Key(), forkSnapshot(f, next, o)); err != nil {
		return err
	}
	return tx.Commit()
}
