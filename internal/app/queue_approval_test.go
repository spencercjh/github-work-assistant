package app

import (
	"strings"
	"testing"
)

func TestQueueApprovalScope(t *testing.T) {
	a := QueueApproval{Branch: "integration", Coordinator: "@sync", Reviewers: []string{"one", "two"}}
	if !a.valid() {
		t.Fatal("valid configuration rejected")
	}
	for _, bad := range [][]string{nil, {"one", "ONE"}, {"@agent"}, {"test/bot"}, {"bot[bot]"}} {
		c := a
		c.Reviewers = bad
		if c.valid() {
			t.Fatal("invalid reviewer list", bad)
		}
	}
	f := ForkSpec{Target: BranchRef{Branch: a.Branch}, Channel: "#project", Validation: &ForkCommitPolicy{}}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	p := ForkProgress{PR: 1, Phase: "awaiting-review", BatchID: "first", SyncMode: adaptedBatches, Round: "round", ValidatedHead: head, ValidatedBase: base, ValidatedGuide: "guide", ValidatedTree: "tree", ValidatedMapping: "map", Validation: &ForkValidation{State: "passed"}, GenerationAt: 100}
	p.Queue = &ForkQueueState{Batches: []ForkQueuedBatch{{Progress: p}}}
	objects := Objects{"fork": {"target_sha": base, "integration_target_sha": base, "remote_head": head}, "pull": {"base_sha": base}}
	result := ContributionReference{Outcome: "approved", Executor: "@independent", Round: p.Round, Head: head, Base: base, Guide: "guide", Tree: "tree", Mapping: "map"}
	c := ForkCollaboration{ID: p.BatchID, Items: []ForkWorkItem{{Kind: "coordinate", Task: TaskDispatch{MessageID: "root"}}, {Kind: "review", PRDiscussion: true, PR: 1, Result: &result}}}
	w := WorkContext{Guide: RepositoryGuide{Version: "guide"}, Fork: &p, Snapshot: canonical(Snapshot{Objects: objects}), Collaboration: &c}
	in := GitHubActionInput{WorkInput: WorkInput{Executor: "@sync", TaskID: "root"}, Action: "merge", Head: head, Base: base, Ref: a.Branch}
	check := func(name string, allow bool) {
		t.Helper()
		if err := a.check(w, f, in, objects); (err == nil) != allow {
			t.Fatalf("%s: allowed=%t err=%v", name, allow, err)
		}
	}
	check("no human", false)
	in.Action = "request-review"
	check("request", true)
	in.Action = "merge"
	r := map[string]any{"actor": "One", "state": "APPROVED", "commit_id": head, "id": float64(1), "submitted_at": "2026-01-01T00:00:00Z"}
	objects["review:1"] = r
	check("one approval", true)
	in.Action = "request-review"
	check("duplicate", false)
	in.Action = "merge"
	for k, v := range map[string]any{"actor": "other", "state": "DISMISSED", "commit_id": "old", "id": nil, "submitted_at": "1970-01-01T00:00:01Z"} {
		old := r[k]
		r[k] = v
		check(k, false)
		r[k] = old
	}
	objects["review:2"] = map[string]any{"actor": "one", "state": "CHANGES_REQUESTED", "commit_id": head, "id": float64(2), "submitted_at": "2026-01-01T01:00:00Z"}
	check("withdrawn", false)
	in.Action = "request-review"
	check("do not re-invite unchanged rejected head", false)
	rejected := objects["review:2"]
	rejected["actor"] = "two"
	rejected["submitted_at"] = "invalid"
	in.Action = "merge"
	check("undated rejection cannot be ignored", false)
	in.Action = "request-review"
	check("undated decision blocks invitation", false)
	rejected["submitted_at"] = "1970-01-01T00:00:01Z"
	in.Action = "merge"
	check("rebuild does not dismiss unresolved changes", false)
	rejected["commit_id"] = base
	rejected["submitted_at"] = "2026-01-01T01:00:00Z"
	check("other maintainer cannot override old rejection", false)
	in.Action = "request-review"
	check("do not re-invite after current approval", false)
	delete(objects, "review:1")
	check("invite on new fix", true)
	objects["review:1"] = r
	in.Action = "merge"
	newer := map[string]any{"actor": "Two", "state": "COMMENTED", "commit_id": head, "id": float64(3), "submitted_at": rejected["submitted_at"]}
	objects["review:3"] = newer
	check("comment cannot dismiss rejection", false)
	newer["state"] = "DISMISSED"
	check("dismissed at same timestamp with later id", true)
	newer["state"] = "APPROVED"
	check("reviewer approved fix", true)
	newer["commit_id"] = base
	delete(objects, "review:1")
	check("approval on another commit cannot authorize", false)
	objects["review:1"] = r
	delete(objects, "review:3")
	delete(objects, "review:2")
	c.Items = append(c.Items, ForkWorkItem{Kind: "sync", Revoked: true, Actors: []string{"@Independent"}})
	check("former sync actor", false)
	c.Items = c.Items[:2]
	result.Base = "old"
	check("stale independent review", false)
	result.Base = base
	result.Executor = "@sync"
	check("self", false)
	result.Executor = "@independent"
	c.Items[1].Revoked = true
	check("revoked", false)
	c.Items[1].Revoked = false
	in.Executor = "@other"
	check("executor", false)
	in.Executor = "@sync"
	in.Ref = "main"
	check("branch", false)
	in.Ref = a.Branch
	objects["pull"]["base_sha"] = "old"
	check("old PR base", false)
	objects["pull"]["base_sha"] = base
	p.Queue.Batches[0].Progress.BatchID = "other"
	check("other queue head", false)
}
