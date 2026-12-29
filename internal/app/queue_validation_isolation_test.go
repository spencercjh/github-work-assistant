package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type queueValidationSource struct {
	*queueSource
	branch string
	extra  Objects
}

func (q *queueValidationSource) CollectFork(ctx context.Context, f ForkSpec, p ForkProgress) (ForkObservation, error) {
	o, err := q.queueSource.CollectFork(ctx, f, p)
	if p.Branch == q.branch {
		for key, value := range q.extra {
			o.Objects[key] = value
		}
	}
	return o, err
}

func TestQueueValidationWhileEarlierPRReports(t *testing.T) {
	for _, scenario := range []string{"report", "ci", "report-and-ci", "review", "changes-requested", "failed-ci", "parent-head", "parent-closed", "target", "unknown-evidence"} {
		t.Run(scenario, func(t *testing.T) {
			s, q, _, after := newQueueFixtureMode(t, false)
			s.Config.Forks[0].Channel = "#github-work"
			api := newProjectAPI(t, s)
			appendQueue(t, s, after)
			first := publishQueue(t, s, q)
			source := &queueValidationSource{queueSource: q, branch: first.Branch}
			s.GH = source
			one := prDiscussionItem(t, s, first)
			state := api.tasks[one.Task.MessageID]
			state.Owner = "reviewer"
			api.tasks[one.Task.MessageID] = state
			second := appendQueue(t, s, "")
			in, w := queueInput(t, s)
			if _, err := s.PrepareWorkspace(t.Context(), in, q.repository); err != nil {
				t.Fatal(err)
			}
			store := s.Store.(*Store)
			s.Store = &expiredTestEvidenceStore{Persistence: store, store: store, afterInvalidation: func() {
				current, _ := queueInput(t, s)
				if scenario == "report" || scenario == "report-and-ci" {
					reviewer := participantInput(t, s, current.EventID, one.Task.MessageID, "@reviewer")
					api.reportTask, api.reportAuthor = one.Task.MessageID, "reviewer"
					if err := s.RecordContribution(t.Context(), ContributionInput{WorkInput: reviewer, ReportID: projectReport, Outcome: "investigated", Summary: "Earlier PR investigation while the next batch tests.", Head: first.ValidatedHead, Base: first.ValidatedBase}); err != nil {
						t.Fatal(err)
					}
				}
				switch scenario {
				case "ci", "report-and-ci":
					q.prs[first.Branch].check = "pending"
				case "review":
					source.extra = Objects{"comment:late": {"body": "Follow-up on the earlier PR."}, "review:late": {"state": "COMMENTED"}}
				case "changes-requested":
					source.extra = Objects{"review:late": {"state": "CHANGES_REQUESTED"}}
				case "failed-ci":
					q.prs[first.Branch].check = "failure"
				case "parent-head":
					q.prs[first.Branch].head = q.upstream
				case "parent-closed":
					q.prs[first.Branch].closed = true
				case "target":
					tree := fixtureGit(t, q.repository, "", "rev-parse", q.target+"^{tree}")
					q.target = syntheticCommit(t, q.repository, tree, q.target)
				case "unknown-evidence":
					source.extra = Objects{"policy:new": {"required": "additional validation"}}
				}
			}}
			proof, err := s.TestWorkspace(t.Context(), in)
			p, readErr := store.ForkProgress(t.Context(), w.Event.Key)
			if readErr != nil {
				t.Fatal(readErr)
			}
			allowed := scenario == "report" || scenario == "ci" || scenario == "report-and-ci" || scenario == "review"
			if !allowed {
				if err == nil || proof.Passed || p.ValidatedHead != "" {
					t.Fatal("changed dependency was accepted", proof, err)
				}
				return
			}
			if err != nil || !proof.Passed || p.BatchID != second.BatchID {
				t.Fatalf("earlier PR activity discarded current validation: passed=%v batch=%s error=%v", proof.Passed, p.BatchID, err)
			}
			if scenario != "report" {
				if _, err := s.CheckWork(t.Context(), in); !errors.Is(err, ErrStaleWork) {
					t.Fatal("saving tests authorized a write on old feedback", err)
				}
			}
			fresh, current := queueInput(t, s)
			if _, err := s.CheckGitHubAction(t.Context(), GitHubActionInput{WorkInput: fresh, Action: "push", Ref: current.Fork.Branch, Head: proof.Head, Base: proof.Base}); err != nil {
				t.Fatal("fresh context could not use the saved proof", err)
			}
		})
	}
}

func TestQueueTestProjectionKeepsOwnFeedbackAndSourceContext(t *testing.T) {
	selected := ForkProgress{BatchID: "selected"}
	sibling := ForkQueuedBatch{Progress: ForkProgress{BatchID: "sibling"}, Observation: ForkObservation{Objects: Objects{
		"pull":     {"mergeable": true, "conflict_status": "clean", "mergeable_state": "unstable"},
		"check:ci": {"status": "pending"},
	}}}
	selected.Queue = &ForkQueueState{Batches: []ForkQueuedBatch{sibling}}
	objects := Objects{"fork": {"wake": 0, "batch_id": selected.BatchID}, "comment:own": {"body": "Current PR feedback"}}
	queueSnapshot(selected, objects)
	w := WorkContext{Fork: &selected, Snapshot: canonical(Snapshot{Objects: objects})}
	before := string(canonical(w))
	projection := forkTestSnapshot(w, "")
	if string(canonical(w)) != before {
		t.Fatal("test projection changed the full work context")
	}
	selected.Queue.Batches[0].Observation.Objects["comment:concurrent"] = map[string]any{"body": "A newer observation"}
	if string(forkTestSnapshot(w, "")) != string(w.Snapshot) {
		t.Fatal("mixed snapshot and observation were projected")
	}
	delete(selected.Queue.Batches[0].Observation.Objects, "comment:concurrent")
	sibling.Observation.Objects["pull"]["mergeable_state"] = "clean"
	sibling.Observation.Objects["pull"]["requested_reviewers"] = []string{"first"}
	sibling.Observation.ReviewRequests = &ReviewRequests{State: "pending"}
	selected.Queue.Batches[0] = sibling
	queueSnapshot(selected, objects)
	w.Snapshot = canonical(Snapshot{Objects: objects})
	if !forkTestEvidenceMatches(projection, forkTestSnapshot(w, "")) {
		t.Fatal("dependency CI or invitations invalidated the test tree")
	}
	objects["comment:own"]["body"] = "Unread current PR feedback"
	w.Snapshot = canonical(Snapshot{Objects: objects})
	if forkTestEvidenceMatches(projection, forkTestSnapshot(w, "")) {
		t.Fatal("current PR feedback was hidden")
	}
}

func TestReplacementTestProjectionKeepsStructuralEvidence(t *testing.T) {
	oldHead := strings.Repeat("a", 40)
	spec := ForkSpec{ID: "fixture", Queue: &ForkQueueConfig{MaxOpenPRs: 3}}
	p := ForkProgress{BatchID: "selected", PR: 3, SyncMode: adaptedBatches, Queue: &ForkQueueState{}}
	observation := ForkObservation{SyncHead: oldHead, Objects: Objects{
		"pull":      {"head": oldHead, "state": "open", "merged": false, "mergeable": true, "conflict_status": "clean", "mergeable_state": "unstable"},
		"check:e2e": {"status": "in_progress"},
	}}
	project := func(replacementFrom string) []byte {
		p.Queue.Batches = []ForkQueuedBatch{{Progress: unqueuedProgress(p), Observation: observation}}
		w := WorkContext{Fork: &p, Snapshot: forkSnapshot(spec, p, observation)}
		return forkTestSnapshot(w, replacementFrom)
	}
	before, exactHeadBefore := project(oldHead), project("")
	observation.Objects["check:e2e"] = map[string]any{"status": "completed", "conclusion": "success"}
	observation.Objects["pull"]["mergeable_state"] = "clean"
	if !forkTestEvidenceMatches(before, project(oldHead)) {
		t.Fatal("successful checks on the old published head discarded the replacement test")
	}
	if forkTestEvidenceMatches(exactHeadBefore, project("")) {
		t.Fatal("changed checks on the tested published head were hidden")
	}
	observation.Objects["check:e2e"]["conclusion"] = "failure"
	if forkTestEvidenceMatches(before, project(oldHead)) {
		t.Fatal("failed check on the old published head was hidden")
	}
	observation.Objects["check:e2e"]["conclusion"] = "success"
	observation.Objects["review:late"] = map[string]any{"state": "CHANGES_REQUESTED"}
	if forkTestEvidenceMatches(before, project(oldHead)) {
		t.Fatal("a change request on the old published head was hidden")
	}
	delete(observation.Objects, "review:late")
	observation.Objects["pull"]["mergeable"] = false
	observation.Objects["pull"]["conflict_status"] = "conflicting"
	if forkTestEvidenceMatches(before, project(oldHead)) {
		t.Fatal("a merge conflict on the old published head was hidden")
	}
	observation.Objects["pull"]["mergeable"] = true
	observation.Objects["pull"]["conflict_status"] = "clean"
	observation.Target = strings.Repeat("b", 40)
	if forkTestEvidenceMatches(before, project(oldHead)) {
		t.Fatal("a new target was hidden")
	}
}

func TestReplacementDeploymentAdditions(t *testing.T) {
	head := strings.Repeat("a", 40)
	spec := ForkSpec{ID: "fixture", Queue: &ForkQueueConfig{MaxOpenPRs: 3}}
	p := ForkProgress{BatchID: "selected", PR: 3, SyncMode: adaptedBatches, Queue: &ForkQueueState{}}
	o := ForkObservation{SyncHead: head, Objects: Objects{
		"pull": {"head": head, "state": "open", "merged": false},
	}}
	snapshot := func() WorkContext {
		p.Queue.Batches = []ForkQueuedBatch{{Progress: unqueuedProgress(p), Observation: o}}
		return WorkContext{Fork: &p, Snapshot: forkSnapshot(spec, p, o)}
	}
	before := forkTestSnapshot(snapshot(), head)
	match := func(w WorkContext, from string) bool {
		return forkTestEvidenceMatches(before, forkTestSnapshotSince(w, from, before))
	}
	row := map[string]any{"id": 17, "node_id": "node", "event": "deployed", "created_at": "2026-01-01T00:00:00Z", "actor": "bot", "commit_id": nil}
	const key = "timeline:17"
	o.Objects[key] = row
	w := snapshot()
	full := string(canonical(w))
	if !match(w, head) || string(canonical(w)) != full || string(before) == string(w.Snapshot) {
		t.Fatal("new deployment should only be excluded from the in-flight comparison")
	}
	if match(w, "") || match(w, strings.Repeat("b", 40)) {
		t.Fatal("projection escaped a replacement of the observed head")
	}
	for k, v := range map[string]any{"body": "feedback", "state": "CHANGES_REQUESTED", "status": "failure", "unknown": true, "commit_id": head, "event": "reviewed", "id": 18} {
		previous, found := row[k]
		row[k] = v
		if match(snapshot(), head) {
			t.Errorf("ignored deployment with changed %s", k)
		}
		if found {
			row[k] = previous
		} else {
			delete(row, k)
		}
	}
	mixed := snapshot()
	row["actor"] = "other"
	if match(mixed, head) {
		t.Fatal("projected a different observation over the snapshot")
	}
	row["actor"] = "bot"
	o.Objects["review:late"] = map[string]any{"state": "CHANGES_REQUESTED"}
	if match(snapshot(), head) {
		t.Fatal("deployment hid a change request")
	}
	delete(o.Objects, "review:late")
	before = forkTestSnapshot(snapshot(), head)
	row["actor"] = "another"
	if match(snapshot(), head) {
		t.Fatal("edited deployment was ignored")
	}
	delete(o.Objects, key)
	if match(snapshot(), head) {
		t.Fatal("deleted deployment was ignored")
	}
}
