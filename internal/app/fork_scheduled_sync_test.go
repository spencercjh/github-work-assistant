package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type perCommitSource struct {
	*forkFixtureSource
	rulesErr error
	runs     []map[string]any
}

func (g *perCommitSource) CollectFork(ctx context.Context, f ForkSpec, p ForkProgress) (ForkObservation, error) {
	o, err := g.forkFixtureSource.CollectFork(ctx, f, p)
	if !g.merged && p.Phase != "accounted" {
		o.ContainsValidated = false
	}
	return o, err
}

func (g *perCommitSource) checkForkTargetRules(context.Context, ForkSpec) error {
	return g.rulesErr
}

func (g *perCommitSource) checkForkTargetResult(_ context.Context, f ForkSpec, check ForkTargetCheck) (int64, error) {
	return latestForkTargetCheck(g.runs, *f.Validation, check)
}

func perCommitFixture(t *testing.T) (*Service, *perCommitSource, ForkSpec) {
	t.Helper()
	s, g, _ := forkFixtureConfigured(t, true)
	f := s.Config.Forks[0]
	f.ID = "versioned"
	f.Upstream.Branch = "development"
	f.StartAfter = fixtureGit(t, g.repository, "", "rev-parse", g.upstream+"^1")
	f.Validation = &ForkCommitPolicy{
		Mode: "per_commit", Profile: "downstream-regression", TimeoutMinutes: 25,
		TestCommands:        [][]string{{"python3", "-c", "from calculator import score; assert score(0) == 2"}},
		RequiredTargetCheck: "sync-verified", CheckAppID: 427,
	}
	s.Config.Forks = []ForkSpec{f}
	s.Raft.Config = s.Config
	source := &perCommitSource{forkFixtureSource: g}
	s.GH = source
	return s, source, f
}

func beginPerCommitBatch(t *testing.T, s *Service, g *perCommitSource, count int) (WorkInput, ForkProgress, Workspace) {
	t.Helper()
	if err := s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	in, _ := currentForkInput(t, s)
	p, err := s.StartForkBatch(t.Context(), ForkBatchInput{WorkInput: in, Count: count, Reason: "Select the oldest next upstream changes."})
	if err != nil {
		t.Fatal(err)
	}
	in, _ = currentForkInput(t, s)
	ws, err := s.PrepareWorkspace(t.Context(), in, g.repository)
	if err != nil || ws.Head != g.target {
		t.Fatal(ws, err)
	}
	return in, p, ws
}

func TestPerCommitForkRejectsIntermediateRegressionAndGatesMerge(t *testing.T) {
	s, g, f := perCommitFixture(t)
	first := g.upstream
	second := syntheticCommit(t, g.repository, fixtureGit(t, g.repository, "", "rev-parse", first+"^{tree}"), first)
	g.upstream = second
	in, p, ws := beginPerCommitBatch(t, s, g, 2)
	if !slices.Equal(p.BatchSources, []string{first, second}) || p.LastSuccess != "" || p.BatchAfter != f.StartAfter {
		t.Fatal(p)
	}
	// The final tree restores the downstream offset. An aggregate-only test
	// would pass despite the previous tree breaking the downstream behavior.
	badTree := fixtureGit(t, g.repository, "", "rev-parse", first+"^{tree}")
	goodTree := fixtureGit(t, g.repository, "", "merge-tree", "--write-tree", g.target, first)
	bad := mappedCommit(t, g.repository, badTree, g.target, first)
	head := mappedCommit(t, g.repository, goodTree, bad, second)
	fixtureGit(t, ws.Path, "", "reset", "--hard", head)
	rows := []ForkCommitMapping{
		{Upstream: first, Commit: bad, Status: "ported", Reason: "Initial port."},
		{Upstream: second, Commit: head, Status: "ported", Reason: "Reconcile follow-up."},
	}
	writeMapping(t, ws.MappingFile, rows)
	check := GitHubActionInput{WorkInput: in, Action: "push", Head: head, Base: g.target, Ref: p.Branch}
	if proof, err := s.TestWorkspace(t.Context(), in); err == nil || proof.Passed || !strings.Contains(err.Error(), first) {
		t.Fatal("an intermediate regression was missed", proof, err)
	}
	if _, err := s.CheckGitHubAction(t.Context(), check); err == nil {
		t.Fatal("push permitted after intermediate failure")
	}

	// Both adapted trees retain the downstream behavior and are distinct.
	blob := fixtureGit(t, g.repository, "additional upstream change\n", "hash-object", "-w", "--stdin")
	extraTree := fixtureGit(t, g.repository, "", "ls-tree", goodTree)
	extraTree = fixtureGit(t, g.repository, extraTree+"\n100644 blob "+blob+"\tupstream.txt\n", "mktree")
	rows[0].Commit = mappedCommit(t, g.repository, goodTree, g.target, first)
	head = mappedCommit(t, g.repository, extraTree, rows[0].Commit, second)
	rows[1].Commit = head
	fixtureGit(t, ws.Path, "", "reset", "--hard", head)
	writeMapping(t, ws.MappingFile, rows)
	proof, err := s.TestWorkspace(t.Context(), in)
	if err != nil || !proof.Passed || proof.TargetCheck == nil || proof.Commits == nil ||
		len(proof.Commits.Steps) != 2 || proof.Commits.Steps[0].Tree != goodTree ||
		proof.Commits.Steps[1].Parent != rows[0].Commit || proof.Tree != extraTree {
		t.Fatal(proof, err)
	}
	g.rulesErr = errors.New("no target rules")
	check.Head = head
	if _, err = s.CheckGitHubAction(t.Context(), check); err == nil {
		t.Fatal("push permitted without target rules")
	}
	g.rulesErr = nil
	if _, err = s.CheckGitHubAction(t.Context(), check); err != nil {
		t.Fatal("verified push refused", err)
	}
	// Guide changes invalidate the proof even though the source/head are fixed.
	f.Validation.Profile = "updated-regression"
	check.WorkInput, _ = currentForkInput(t, s)
	if _, err = s.CheckGitHubAction(t.Context(), check); err == nil {
		t.Fatal("old policy authorized push")
	}
	f.Validation.Profile = "downstream-regression"
	check.WorkInput, _ = currentForkInput(t, s)
	rows[0].Reason = "Different adaptation evidence."
	writeMapping(t, ws.MappingFile, rows)
	if _, err = s.CheckGitHubAction(t.Context(), check); err == nil {
		t.Fatal("changed mapping authorized push")
	}
	rows[0].Reason = "Initial port."
	writeMapping(t, ws.MappingFile, rows)
	g.pr, g.remoteHead, g.prBranch = 1, head, p.Branch
	if err = s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	in, _ = currentForkInput(t, s)
	check.WorkInput, check.Action, check.Ref = in, "merge", f.Target.Branch
	if _, err = s.CheckGitHubAction(t.Context(), check); err == nil {
		t.Fatal("merge permitted without a trusted check")
	}
	success := map[string]any{"name": f.Validation.RequiredTargetCheck, "app": map[string]any{"id": float64(f.Validation.CheckAppID)},
		"id": float64(21), "head_sha": head, "status": "completed", "conclusion": "success", "external_id": proof.TargetCheck.ExternalID}
	g.runs = []map[string]any{success}
	schedule := ForkScheduleConfig{IntervalDays: 7, AnchorUTC: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339), MaxFirstParentItems: 1}
	s.Config.Forks[0].Schedule = &schedule
	if _, err = s.CheckGitHubAction(t.Context(), check); err != nil {
		t.Fatal("enabling the calendar invalidated the in-flight proof", err)
	}
	schedule.IntervalDays = 15
	schedule.MaxFirstParentItems = 2
	if _, err = s.CheckGitHubAction(t.Context(), check); err != nil {
		t.Fatal("changing the calendar invalidated the bound GitHub check", err)
	}
	merge := syntheticCommit(t, g.repository, proof.Tree, g.target)
	g.target, g.mergeCommit, g.merged, g.closed = merge, merge, true, true
	tested, err := s.Store.ForkProgress(t.Context(), f.Key())
	if err != nil {
		t.Fatal(err)
	}
	const prDiscussion = "Synthetic private PR body, outside the provenance section."
	body := prDiscussion + "\n\n" + tested.ValidatedPRSection
	g.prBody = &body
	if err = s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	in, _ = currentForkInput(t, s)
	report := WorkResult{WorkInput: in, ReportID: fixtureReport, Outcome: "merged", Summary: "Verified the squash, independent review and exact target check."}
	success["conclusion"] = "neutral"
	if err = s.RecordWorkResult(t.Context(), report); err == nil {
		t.Fatal("advanced after a merge whose check was not successful")
	}
	success["conclusion"] = "success"
	s.Config.Forks[0].Schedule = nil
	if err = s.RecordWorkResult(t.Context(), report); err != nil {
		t.Fatal("pausing the calendar invalidated completion of an already merged PR", err)
	}
	done, err := s.Store.ForkProgress(t.Context(), f.Key())
	if err != nil || done.LastSuccess != second || done.TargetCheckRun != 21 {
		t.Fatal(done, err)
	}

	snapshot, version, err := s.Store.Snapshot(t.Context(), f.Key())
	if err != nil || !strings.Contains(string(snapshot), prDiscussion) {
		t.Fatal("missing raw PR discussion before rollover", err)
	}
	g.upstream = syntheticCommit(t, g.repository, badTree, second)
	if err = s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	in, _ = currentForkInput(t, s)
	if _, err = s.StartForkBatch(t.Context(), ForkBatchInput{WorkInput: in, Count: 1, Reason: "Select next verified range."}); err != nil {
		t.Fatal(err)
	}
	archive, err := s.Store.Meta(t.Context(), "fork-commit-archive:"+hash([]byte(f.Key()+":"+done.Round)), "")
	var saved struct {
		Progress     ForkProgress
		EvidenceHash string `json:"evidence_hash"`
		Snapshot     json.RawMessage
		PR           int
		Head         string
		Base         string
		Merge        string
	}
	if err != nil || json.Unmarshal([]byte(archive), &saved) != nil || len(saved.Snapshot) != 0 ||
		strings.Contains(archive, prDiscussion) || !forkCommitProofMatches(saved.Progress, false) ||
		saved.EvidenceHash != version || saved.PR != 1 || saved.Head != proof.Head || saved.Base != proof.Base || saved.Merge != merge {
		t.Fatal("archive did not preserve only the proof and required metadata", saved, err)
	}
}

func TestPerCommitForkExpandsSideHistoryOnce(t *testing.T) {
	s, g, f := perCommitFixture(t)
	main := g.upstream
	tree := fixtureGit(t, g.repository, "", "rev-parse", main+"^{tree}")
	sideTree := fixtureGit(t, g.repository, "", "rev-parse", g.target+"^{tree}")
	side := syntheticCommit(t, g.repository, sideTree, f.StartAfter)
	nested := syntheticCommit(t, g.repository, tree, side)
	merge := syntheticCommit(t, g.repository, tree, main, nested)
	laterSide := syntheticCommit(t, g.repository, tree, nested)
	last := syntheticCommit(t, g.repository, tree, merge, laterSide)
	g.upstream = last
	_, p, ws := beginPerCommitBatch(t, s, g, 3)
	want := []string{main, side, nested, merge, laterSide, last}
	rows, err := readForkMapping(ws.MappingFile)
	var sources []string
	for _, row := range rows {
		sources = append(sources, row.Upstream)
	}
	if err != nil || !slices.Equal(p.BatchCommits, []string{main, merge, last}) || !slices.Equal(p.BatchSources, want) || !slices.Equal(sources, want) {
		t.Fatal(p.BatchCommits, p.BatchSources, sources, err)
	}
	// Shared ancestry as a non-first parent does not authorize continuing.
	g.upstream = syntheticCommit(t, g.repository, tree, f.StartAfter, last)
	if err = s.Collect(t.Context()); err == nil || !strings.Contains(err.Error(), "first-parent") {
		t.Fatal("rewritten mainline accepted", err)
	}
}

func TestScheduledForkPinsWindowAcrossConcurrentCollectorsAndRestart(t *testing.T) {
	s, g, f := perCommitFixture(t)
	anchor := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	f.Schedule = &ForkScheduleConfig{IntervalDays: 7, AnchorUTC: anchor.Format(time.RFC3339), MaxFirstParentItems: 1}
	s.Config.Forks[0] = f
	first := g.upstream
	tree := fixtureGit(t, g.repository, "", "rev-parse", first+"^{tree}")
	second := syntheticCommit(t, g.repository, tree, first)
	third := syntheticCommit(t, g.repository, tree, second)
	g.upstream = second
	if err := s.Config.validateForks(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Store.ForkProgress(ctx, f.Key())
	if before.Round != "" || before.ScheduleWindow != nil || before.LastSuccess != "" {
		t.Fatal("opened before the anchor", before)
	}
	other := &Service{Config: s.Config, Store: openTestStore(t)}
	var wg sync.WaitGroup
	for _, service := range []*Service{s, other} {
		wg.Go(func() {
			if err := service.advanceForkSchedule(ctx, f, anchor); err != nil && !errors.Is(err, ErrStaleWork) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// A second process sees the same pin without access to the first process's in-memory state.
	s.Store, s.Raft.Store = other.Store, other.Store
	p, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Upstream != first || p.BatchAfter != f.StartAfter || p.LastSuccess != "" ||
		p.ScheduleWindow == nil || p.ScheduleWindow.Through != second || p.ScheduleWindow.After != f.StartAfter {
		t.Fatal(p, err)
	}
	g.upstream = third
	if err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	in, _ := currentForkInput(t, s)
	if _, err = s.StartForkBatch(ctx, ForkBatchInput{WorkInput: in, Count: 2, Reason: "Must not replace the scheduled scope."}); err == nil {
		t.Fatal("manual start overrode the schedule")
	}
	if _, err = s.RestartFork(ctx, in); err != nil {
		t.Fatal("failed to retire unpublished batch", err)
	}
	later := anchor.Add(23 * 24 * time.Hour)
	if err = s.advanceForkSchedule(ctx, f, later); err != nil {
		t.Fatal(err)
	}
	retry, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || retry.Round == p.Round || retry.Upstream != first ||
		retry.ScheduleWindow.Through != second || retry.ScheduleWindow.Slot != anchor.Unix() {
		t.Fatal("retry changed the pinned window or slice", retry, err)
	}

	// Independently approved all-skipped results progress the original window
	// without a PR. The newly observed third source stays outside that window.
	account := func(upstream string) {
		t.Helper()
		in, _ = currentForkInput(t, s)
		workspace, err := s.PrepareWorkspace(ctx, in, g.repository)
		if err != nil {
			t.Fatal(err)
		}
		rows := []ForkCommitMapping{{Upstream: upstream, Status: "not-applicable", Reason: "Reviewed and specific to upstream distribution."}}
		writeMapping(t, workspace.MappingFile, rows)
		if proof, err := s.TestWorkspace(ctx, in); err == nil || proof.Passed {
			t.Fatal("unapproved skips passed", proof, err)
		}
		f.Validation.SkipApprovals = append(f.Validation.SkipApprovals, ForkSkipApproval{Target: g.target, Mapping: hash(canonical(rows)), Review: "Independent fixture review"})
		in, _ = currentForkInput(t, s)
		if proof, err := s.TestWorkspace(ctx, in); err != nil || !proof.Passed || proof.TargetCheck != nil {
			t.Fatal(proof, err)
		}
		op := WorkResult{WorkInput: in, ReportID: fixtureReport, Outcome: "accounted", Summary: "Reviewed and tested with no target changes."}
		if err := s.RecordWorkResult(ctx, op); err != nil {
			t.Fatal("record accounted:", err)
		}
	}
	account(first)
	_, beforeAccountRefresh, err := s.Store.Snapshot(ctx, f.Key())
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents, err := s.Store.Events(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.collectFork(ctx, f); err != nil {
		t.Fatal(err)
	}
	_, afterAccountRefresh, err := s.Store.Snapshot(ctx, f.Key())
	if err != nil || afterAccountRefresh != beforeAccountRefresh {
		t.Fatal("accounted collector refresh replaced the completion evidence", err)
	}
	afterEvents, err := s.Store.Events(ctx, false)
	if err != nil || len(afterEvents) != len(beforeEvents) {
		t.Fatal("accounted collector refresh emitted a duplicate event", err)
	}
	if err = s.advanceForkSchedule(ctx, f, later); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Upstream != second || p.LastSuccess != first || p.ScheduleWindow.Through != second {
		t.Fatal(p, err)
	}
	archive, err := s.Store.Meta(ctx, "fork-commit-archive:"+hash([]byte(f.Key()+":"+retry.Round)), "")
	var saved struct{ Progress ForkProgress }
	if err != nil || json.Unmarshal([]byte(archive), &saved) != nil ||
		!forkCommitProofMatches(saved.Progress, true) || saved.Progress.LastSuccess != first {
		t.Fatal("lost archived proof", err)
	}
	account(second)
	testedTarget := g.target
	g.target = first
	if err = s.collectFork(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err = s.advanceForkSchedule(ctx, f, later); err == nil || !strings.Contains(err.Error(), "last verified no-change baseline") {
		t.Fatal("advanced after the target lost the tested baseline", err)
	}
	targetTree := fixtureGit(t, g.repository, "", "rev-parse", testedTarget+"^{tree}")
	g.target = syntheticCommit(t, g.repository, targetTree, testedTarget)
	if err = s.collectFork(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err = s.advanceForkSchedule(ctx, f, later); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || !p.ScheduleWindow.Closed || p.LastSuccess != second || p.Upstream != second {
		t.Fatal(p, err)
	}
	if err = s.advanceForkSchedule(ctx, f, later); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Upstream != third || p.LastSuccess != second || p.ScheduleWindow.Slot != anchor.Add(21*24*time.Hour).Unix() {
		t.Fatal("missed slots should coalesce to one new window", p, err)
	}
}

func TestScheduledForkStartsAfterManualObservation(t *testing.T) {
	s, g, f := perCommitFixture(t)
	ctx := t.Context()
	if err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || before.Phase != "awaiting-batch" || before.Round == "" {
		t.Fatal(before, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	f.Schedule = &ForkScheduleConfig{IntervalDays: 7, AnchorUTC: now.Format(time.RFC3339), MaxFirstParentItems: 1}
	s.Config.Forks[0] = f
	if err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || after.Phase != "working" || after.Round == before.Round ||
		after.ScheduleWindow == nil || after.ScheduleWindow.Slot != now.Unix() ||
		after.BatchAfter != f.StartAfter || after.Upstream != g.upstream || after.LastSuccess != "" {
		t.Fatal("enabling the schedule left the manual placeholder in place", after, err)
	}
}

func TestScheduledForkResumesRetiredManualBatchWithoutChangingScope(t *testing.T) {
	s, g, f := perCommitFixture(t)
	ctx := t.Context()
	in, before, _ := beginPerCommitBatch(t, s, g, 1)
	tree := fixtureGit(t, g.repository, "", "rev-parse", g.upstream+"^{tree}")
	g.upstream = syntheticCommit(t, g.repository, tree, g.upstream)
	f.Schedule = &ForkScheduleConfig{IntervalDays: 7, AnchorUTC: time.Now().UTC().Add(time.Hour).Truncate(time.Second).Format(time.RFC3339), MaxFirstParentItems: 2}
	s.Config.Forks[0] = f
	if _, err := s.RestartFork(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || after.Phase != "working" || after.Round == before.Round ||
		after.ScheduleWindow != nil || after.LastSuccess != "" || after.BatchAfter != before.BatchAfter ||
		!slices.Equal(after.BatchSources, before.BatchSources) {
		t.Fatal("retry changed the manual source range or consumed a scheduled slot", after, err)
	}
}

func TestRetiredSerialWindowCanRetryWhileEnablingQueue(t *testing.T) {
	for _, paused := range []bool{false, true} {
		name := "scheduled"
		if paused {
			name = "paused"
		}
		t.Run(name, func(t *testing.T) {
			s, _, f := perCommitFixture(t)
			anchor := time.Now().UTC().Truncate(time.Second)
			f.Schedule = &ForkScheduleConfig{IntervalDays: 7, AnchorUTC: anchor.Format(time.RFC3339), MaxFirstParentItems: 1}
			s.Config.Forks[0] = f
			_, w := queueInput(t, s)
			before := *w.Fork
			in, _ := currentForkInput(t, s)
			if _, err := s.RestartFork(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			s.Config.Forks[0].Queue = &ForkQueueConfig{MaxOpenPRs: 10}
			if paused {
				s.Config.Forks[0].Schedule = nil
				in, _ = currentForkInput(t, s)
				if _, err := s.StartForkBatch(t.Context(), ForkBatchInput{WorkInput: in, Count: 2, Reason: "Retry the already pinned serial slice."}); err != nil {
					t.Fatal(err)
				}
			} else if err := s.Collect(t.Context()); err != nil {
				t.Fatal(err)
			}
			retry, err := s.Store.ForkProgress(t.Context(), f.Key())
			if err != nil || retry.Queue != nil || retry.Round == before.Round || retry.Phase != "working" ||
				!slices.Equal(retry.BatchSources, before.BatchSources) || *retry.ScheduleWindow != *before.ScheduleWindow {
				t.Fatal("retired serial slice did not retry in its original window", retry, err)
			}
		})
	}
}

func TestForkTargetGateUsesExactRulesAndLatestAppCheck(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	g, fixture := fakeGH(t, head, base)
	f := ForkSpec{Target: BranchRef{"example/fixture", "version/next"}, Validation: &ForkCommitPolicy{RequiredTargetCheck: "downstream sync", CheckAppID: 427}}
	p := ForkProgress{ValidatedHead: head, ValidatedBase: base, ValidatedTree: strings.Repeat("c", 40)}
	want := forkTargetCheck(f, p)
	rulePath := "repos/example/fixture/rules/branches/version%2Fnext?per_page=100"
	query := url.Values{"check_name": {"downstream sync"}, "filter": {"all"}, "per_page": {"100"}}
	checkPath := "repos/example/fixture/commits/" + head + "/check-runs?" + query.Encode()
	rules := []any{
		map[string]any{"type": "pull_request", "parameters": map[string]any{"required_approving_review_count": 1, "dismiss_stale_reviews_on_push": true, "require_last_push_approval": true}},
		map[string]any{"type": "required_status_checks", "parameters": map[string]any{"strict_required_status_checks_policy": true,
			"required_status_checks": []any{map[string]any{"context": "downstream sync", "integration_id": 427}}}},
	}
	row := func(id, app int, conclusion, binding string) map[string]any {
		return map[string]any{"id": id, "name": "downstream sync", "status": "completed", "head_sha": head,
			"app": map[string]any{"id": app}, "conclusion": conclusion, "external_id": binding}
	}
	data := readFixture(t, fixture)
	ctx := t.Context()
	data[rulePath] = []any{rules}
	cases := []struct {
		name string
		runs []any
		id   int64
	}{
		{"success", []any{row(1, 427, "success", want.ExternalID)}, 1},
		{"missing", []any{}, 0},
		{"untrusted app", []any{row(1, 428, "success", want.ExternalID)}, 0},
		{"wrong candidate", []any{row(1, 427, "success", strings.Repeat("z", 64))}, 0},
		{"later failure", []any{row(2, 427, "failure", want.ExternalID), row(1, 427, "success", want.ExternalID)}, 0},
		{"later skip", []any{row(1, 427, "success", want.ExternalID), row(2, 427, "skipped", want.ExternalID)}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data[checkPath] = []any{map[string]any{"check_runs": tc.runs}}
			writeFixture(t, fixture, data)
			if err := g.checkForkTargetRules(ctx, f); err != nil {
				t.Fatal(err)
			}
			id, err := g.checkForkTargetResult(ctx, f, want)
			if id != tc.id || (err != nil) != (tc.id == 0) {
				t.Fatal(id, err)
			}
		})
	}
	unbound := row(1, 427, "success", "")
	data[checkPath] = []any{map[string]any{"check_runs": []any{unbound}}}
	writeFixture(t, fixture, data)
	if _, err := g.checkForkTargetResult(ctx, f, want); err == nil {
		t.Fatal("custom check accepted ordinary unbound CI")
	}
	f.Validation.NativeCI = true
	if id, err := g.checkForkTargetResult(ctx, f, want); id != 1 || err != nil {
		t.Fatal("native CI mode rejected the current named check from the pinned app", id, err)
	}
	data[checkPath] = []any{map[string]any{"check_runs": []any{unbound, row(2, 427, "skipped", "")}}}
	writeFixture(t, fixture, data)
	if _, err := g.checkForkTargetResult(ctx, f, want); err == nil {
		t.Fatal("native CI mode accepted a skipped latest run")
	}
	obj(obj(rules[1])["parameters"])["strict_required_status_checks_policy"] = false
	writeFixture(t, fixture, data)
	if err := g.checkForkTargetRules(ctx, f); err == nil {
		t.Fatal("accepted a rule for a stale target")
	}
	if validGitHubReadPath("repos/example/fixture/rules/branches/%2e%2e%2Fnext?per_page=100") {
		t.Fatal("allowed an unrelated branch rules path")
	}
}

func TestScheduledForkClosesAnEmptyDueSlotWithoutCreatingWork(t *testing.T) {
	s, g, f := perCommitFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.Schedule = &ForkScheduleConfig{IntervalDays: 15, AnchorUTC: now.Format(time.RFC3339), MaxFirstParentItems: 2}
	s.Config.Forks[0] = f
	first := g.upstream
	g.upstream = f.StartAfter
	ctx := t.Context()
	if err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Round != "" || p.LastSuccess != "" || p.ScheduleWindow == nil || !p.ScheduleWindow.Closed {
		t.Fatal(p, err)
	}
	g.upstream = first
	if err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Round != "" || p.ScheduleWindow.Through != f.StartAfter {
		t.Fatal("new commits reopened the consumed slot", p, err)
	}
	s.Config.Forks[0].Schedule = nil
	if err = s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Phase != "awaiting-batch" || p.Round == "" || p.ScheduleWindow == nil || !p.ScheduleWindow.Closed {
		t.Fatal("a closed slot blocked manual work after pausing the schedule", p, err)
	}
	s.Config.Forks[0] = f
	if err = s.advanceForkSchedule(ctx, f, now.Add(15*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	p, err = s.Store.ForkProgress(ctx, f.Key())
	if err != nil || p.Upstream != first || p.Round == "" || p.ScheduleWindow.Closed {
		t.Fatal("failed to schedule next period", p, err)
	}
}

type perRuleSource struct {
	*perCommitSource
	byKey map[string]*perCommitSource
}

func (g *perRuleSource) CollectFork(ctx context.Context, f ForkSpec, p ForkProgress) (ForkObservation, error) {
	return g.byKey[f.Key()].CollectFork(ctx, f, p)
}

func TestScheduledForkRunsIndependentRulesWithDifferentBaselinesAndProfiles(t *testing.T) {
	s, g, f := perCommitFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.Schedule = &ForkScheduleConfig{IntervalDays: 7, AnchorUTC: now.Format(time.RFC3339), MaxFirstParentItems: 1}

	repo, target, first := cleanForkHistory(t)
	fixtureGit(t, repo, "", "remote", "set-url", "origin", "https://github.com/example/product.git")
	tree := fixtureGit(t, repo, "", "rev-parse", first+"^{tree}")
	second := syntheticCommit(t, repo, tree, first)
	h := &perCommitSource{forkFixtureSource: &forkFixtureSource{repository: repo, upstream: second, target: target}}
	next := f
	next.ID, next.LocalRepository, next.StartAfter = "product-patch", repo, first
	next.Target = BranchRef{"example/product", "release/patch"}
	next.Schedule = &ForkScheduleConfig{IntervalDays: 15, AnchorUTC: now.Add(-15 * 24 * time.Hour).Format(time.RFC3339), MaxFirstParentItems: 3}
	next.Validation = &ForkCommitPolicy{
		Mode: "per_commit", Profile: "patch-safety", RequiredTargetCheck: "patch-ok", CheckAppID: 428,
		TestCommands: [][]string{{"python3", "-c", "from offset import offset; assert offset == 2"}},
	}
	nextPolicy := s.Config.Repositories[0]
	nextPolicy.Repo = next.Target.Repo
	s.Config.Forks = []ForkSpec{f, next}
	s.Config.Repositories = append(s.Config.Repositories, nextPolicy)
	s.Raft.Config = s.Config
	s.GH = &perRuleSource{perCommitSource: g, byKey: map[string]*perCommitSource{f.Key(): g, next.Key(): h}}

	if err := s.Config.validateForks(); err != nil {
		t.Fatal(err)
	}
	if err := s.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rule ForkSpec
		want string
	}{{f, g.upstream}, {next, second}} {
		p, err := s.Store.ForkProgress(t.Context(), tc.rule.Key())
		if err != nil || p.Upstream != tc.want || p.BatchAfter != tc.rule.StartAfter || p.LastSuccess != "" ||
			p.ScheduleWindow.Through != tc.want || p.ScheduleWindow.BatchSize != tc.rule.Schedule.MaxFirstParentItems {
			t.Fatal(p, err)
		}
		d, err := s.Config.WorkDefinition(tc.rule.Key())
		if err != nil {
			t.Fatal(err)
		}
		guide, err := d.Guide(s.Config)
		if err != nil || !slices.EqualFunc(guide.TestCommands, tc.rule.Validation.TestCommands, slices.Equal) {
			t.Fatal("wrong repo and branch policy", guide.TestCommands, err)
		}
	}
}
