package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func requestPolicy() QueueApproval {
	return QueueApproval{Branch: "main", Coordinator: "@worker", Reviewers: []string{"first", "second"}, StampReviewers: map[string]string{"first": "@person"}}
}

func TestReviewRequestPolicy(t *testing.T) {
	a := requestPolicy()
	if !a.valid() {
		t.Fatal("valid mapping rejected")
	}
	for _, m := range []map[string]string{{"other": "@person"}, {"first": "person"}, {"first": "@person", "second": "@PERSON"}, {"first": "@x/foreign"}} {
		a.StampReviewers = m
		if a.valid() {
			t.Fatal("invalid mapping accepted", m)
		}
	}
	c := localPolicy(t, "local-edit")
	p := &c.Repositories[0]
	a = requestPolicy()
	p.QueueApproval = &a
	p.GitHubActions = []string{"merge"}
	p.ForkSyncMode = adaptedBatches
	if p.validate() == nil {
		t.Fatal("no request delegation")
	}
	p.GitHubActions = append(p.GitHubActions, "request-review")
	before, err := c.RepositoryGuide(p.Repo)
	if err != nil {
		t.Fatal(err)
	}
	a.StampReviewers["first"] = "@new"
	after, err := c.RepositoryGuide(p.Repo)
	if err != nil || after.Version == before.Version {
		t.Fatal("old guide still valid", err)
	}
}

func stampView(p ForkProgress) map[string]any {
	return map[string]any{"repository": "example/fixture", "number": p.PR, "headSha": p.ValidatedHead, "headRef": p.Branch, "baseRef": "main", "baseRefHeadSha": p.ValidatedBase}
}

func stampRow(p ForkProgress) map[string]any {
	return map[string]any{"reviewer": map[string]any{"kind": "human", "handle": "person", "id": "x", "principal": map[string]any{"kind": "person", "handle": "person", "id": "x", "server": map[string]any{"relation": "this"}}}, "state": "pending", "needsReReview": false, "requestedAt": time.Now().UTC().Format(time.RFC3339), "headShaAtRequest": p.ValidatedHead}
}

func TestStampReviewRequestScope(t *testing.T) {
	p := ForkProgress{PR: 7, Branch: "topic", ValidatedHead: strings.Repeat("a", 40), ValidatedBase: strings.Repeat("b", 40), GenerationAt: 10}
	a := requestPolicy()
	check := func(view map[string]any, known, pending bool) {
		t.Helper()
		got, ok := a.stampPending(canonical(view), p, "example/fixture")
		if ok != known || got["@person"] != pending {
			t.Fatalf("%v -> %v, %v", view, got, ok)
		}
	}
	v := stampView(p)
	check(v, true, false)
	v["reviewRequests"] = nil
	check(v, false, false)
	row := stampRow(p)
	v["reviewRequests"] = []any{row, row}
	check(v, false, false)
	v["reviewRequests"] = []any{row}
	check(v, true, true)
	for _, field := range []string{"repository", "number", "headSha", "headRef", "baseRef", "baseRefHeadSha"} {
		old := v[field]
		delete(v, field)
		check(v, false, false)
		v[field] = old
	}
	for field, value := range map[string]any{"needsReReview": nil, "state": "satisfied", "requestedAt": "?", "headShaAtRequest": "short", "reviewer": nil} {
		old := row[field]
		row[field] = value
		check(v, false, false)
		row[field] = old
	}
	for field, value := range map[string]any{"needsReReview": true, "headShaAtRequest": p.ValidatedBase, "requestedAt": "1970-01-01T00:00:01Z"} {
		old := row[field]
		row[field] = value
		check(v, true, false)
		row[field] = old
	}
	person := obj(obj(row["reviewer"])["principal"])
	for field, value := range map[string]any{"kind": "agent", "handle": "other", "id": "other", "server": map[string]any{"relation": "other"}} {
		old := person[field]
		person[field] = value
		check(v, false, false)
		person[field] = old
	}
}

type reviewSource struct {
	nativeCIQueueSource
	users    []string
	decision string
}

func (q *reviewSource) CollectFork(ctx context.Context, f ForkSpec, p ForkProgress) (ForkObservation, error) {
	o, err := q.queueSource.CollectFork(ctx, f, p)
	if pull := o.Objects["pull"]; pull != nil {
		pull["requested_reviewers"] = q.users
		if q.decision != "" {
			o.Objects["review:1"] = map[string]any{"actor": "first", "state": q.decision, "commit_id": o.SyncHead, "id": float64(1), "submitted_at": time.Now().UTC().Format(time.RFC3339)}
		}
	}
	return o, err
}

func reviewQueue(t *testing.T) (*Service, *reviewSource, *projectAPI, ForkProgress, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "view")
	if err := os.WriteFile(filepath.Join(dir, "stamp"), []byte(`#!/bin/sh
[ "$*" = "pr view 101 -R example/fixture --json" ] || exit 1
cat "$VIEW"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIEW", path)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	a := requestPolicy()
	s, q, _, after := newQueueFixtureConfigured(t, true, func(s *Service, q *queueSource, after string) {
		f := &s.Config.Forks[0]
		f.StartAfter = after
		f.Validation = &ForkCommitPolicy{Mode: "per_commit", Profile: "downstream", RequiredTargetCheck: "CI Required", CheckAppID: 15368, NativeCI: true}
		policy := &s.Config.Repositories[0]
		policy.QueueApproval = &a
		policy.GitHubActions = append(policy.GitHubActions, "request-review")
	})
	s.Config.Forks[0].Channel = "#github-work"
	api := newProjectAPI(t, s)
	remote := &reviewSource{nativeCIQueueSource: nativeCIQueueSource{q}, users: []string{"FIRST", "second"}}
	s.GH = remote
	appendQueue(t, s, after)
	p := publishQueue(t, s, q)
	return s, remote, api, p, path
}

func TestReviewOnlyOnSuccessor(t *testing.T) {
	s, remote, _, first, path := reviewQueue(t)
	view := stampView(first)
	view["reviewRequests"] = []any{stampRow(first)}
	if err := os.WriteFile(path, canonical(view), 0600); err != nil {
		t.Fatal(err)
	}
	appendQueue(t, s, "")
	second := publishQueue(t, s, remote.queueSource)
	in, w := queueInput(t, s)
	if second.ParentBatch != first.BatchID || w.Fork.BatchID != second.BatchID || queueHead(*w.Fork) != first.BatchID {
		t.Fatal("expected a published successor")
	}
	if err := s.recordForkResult(t.Context(), w, WorkResult{WorkInput: in, ReviewOnly: true, Outcome: "needs-decision", ReportID: projectReport, Summary: "Prepared successor awaits human review."}); err != nil {
		t.Fatal(err)
	}
	in, _ = queueInput(t, s)
	if _, err := s.CheckGitHubAction(t.Context(), GitHubActionInput{WorkInput: in, Action: "request-review", Ref: second.TargetBranch, Head: second.ValidatedHead, Base: second.ValidatedBase}); err == nil {
		t.Fatal("successor gained review request authority")
	}
}

func TestReviewRequestReadback(t *testing.T) {
	s, remote, api, p, path := reviewQueue(t)
	a := requestPolicy()
	f := s.Config.Forks[0]
	item := prDiscussionItem(t, s, p)
	task := item.Task.MessageID
	assigned := api.tasks[task]
	assigned.Owner = "reviewer"
	api.tasks[task] = assigned
	in, _ := queueInput(t, s)
	reviewer := participantInput(t, s, in.EventID, task, "@reviewer")
	api.reportTask, api.reportAuthor = task, "reviewer"
	if err := s.RecordContribution(t.Context(), ContributionInput{WorkInput: reviewer, ReportID: projectReport, Outcome: "approved", Summary: "Verified both revisions.", Head: p.ValidatedHead, Base: p.ValidatedBase}); err != nil {
		t.Fatal(err)
	}
	view := stampView(p)
	check := func(state string, github, stamp []string) WorkContext {
		t.Helper()
		if err := os.WriteFile(path, canonical(view), 0600); err != nil {
			t.Fatal(err)
		}
		in, w := queueInput(t, s)
		stored, err := s.Store.ForkProgress(t.Context(), f.Key())
		if err != nil {
			t.Fatal(err)
		}
		r := stored.Queue.Batches[0].Observation.ReviewRequests
		var snap Snapshot
		if json.Unmarshal(w.Snapshot, &snap) != nil || snap.Objects["review-requests"]["state"] != state || r == nil || r.State != state {
			t.Fatalf("want %s, got %+v", state, r)
		}
		action, err := s.CheckGitHubAction(t.Context(), GitHubActionInput{WorkInput: in, Action: "request-review", Ref: f.Target.Branch, Head: p.ValidatedHead, Base: p.ValidatedBase})
		if state == "missing" || state == "pending" {
			if err != nil {
				t.Fatal("action", err)
			}

			w, err = s.CheckWork(t.Context(), in)
			if err != nil {
				t.Fatal("check before result", err)
			}
			err = s.recordForkResult(t.Context(), w, WorkResult{WorkInput: in, ReviewOnly: true, Outcome: "needs-decision", ReportID: fixtureReport})
			if state == "pending" && err != nil {
				t.Fatal("pending report", err)
			}
			if state == "missing" && (err == nil || !strings.Contains(err.Error(), "confirm all configured")) {
				t.Fatal("waiting without verified invitations", err)
			}
			if action.ReviewRequestState != state || !slices.Equal(action.Reviewers, github) || !slices.Equal(action.StampReviewers, stamp) || action.Permitted != (state == "missing") {
				t.Fatalf("wrong permissions %+v", action)
			}
		} else if err == nil {
			t.Fatal("unexpected permission", state)
		}
		return w
	}
	// GitHub alone is insufficient. Repeated reads must not create new evidence.
	first := check("missing", nil, []string{"@person"})
	if check("missing", nil, []string{"@person"}).CurrentVersion != first.CurrentVersion {
		t.Fatal("duplicate event")
	}
	remote.users = []string{}
	check("missing", nil, []string{"@person"})
	view["reviewRequests"] = []any{stampRow(p)}
	remote.users = []string{"first"}
	check("missing", []string{"second"}, nil)
	remote.users = append(remote.users, "second")
	w := check("pending", nil, nil)
	remote.decision = "APPROVED"
	if _, err := s.currentRequests(t.Context(), w, f); err == nil {
		t.Fatal("missed approval during collection")
	}
	remote.decision = ""
	w.Fork.ValidatedHead = p.ValidatedBase
	if _, err := s.currentRequests(t.Context(), w, f); err == nil {
		t.Fatal("old readback authorized another head")
	}
	view = stampView(p)
	if err := os.WriteFile(path, canonical(view), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r := a.observeRequests(ctx, f.Target.Repo, p, Objects{"pull": {"requested_reviewers": []string{"first", "second"}}}); r.State != "unknown" {
		t.Fatal("canceled query was treated as missing")
	}
	view = nil
	check("unknown", nil, nil)
	remote.decision = "APPROVED"
	check("approved", nil, nil)
	remote.decision = "CHANGES_REQUESTED"
	check("blocked", nil, nil)
}

func TestReviewRequestPrivateAlert(t *testing.T) {
	for _, state := range []string{"unknown", "missing"} {
		change := Change{Object: "review-requests", After: map[string]any{"state": state, "missing_stamp": []string{"@private"}}}
		event := Event{Payload: canonical(map[string]any{"data_classification": "private", "changes": []Change{change}})}
		notice, err := new(Raft).forkNotice(event, ForkSpec{})
		if err != nil || !strings.Contains(notice.Body, "审阅邀请") || strings.Contains(notice.Body, "@private") {
			t.Fatal(notice, err)
		}
	}
}

func TestReviewRequestsAfterFix(t *testing.T) {
	a := requestPolicy()
	a.StampReviewers = nil
	head := strings.Repeat("a", 40)
	p := ForkProgress{ValidatedHead: head, GenerationAt: 10}
	old := map[string]any{"actor": "first", "id": float64(1), "state": "CHANGES_REQUESTED", "submitted_at": "1970-01-01T00:00:01Z", "commit_id": strings.Repeat("b", 40)}
	objects := Objects{"pull": {"requested_reviewers": []string{}}, "review:1": old}
	check := func(want string) {
		t.Helper()
		if r := a.observeRequests(t.Context(), "example/fixture", p, objects); r.State != want {
			t.Fatalf("want %s, got %+v", want, r)
		}
	}
	check("missing")
	objects["review:2"] = map[string]any{"actor": "second", "id": float64(2), "state": "APPROVED", "submitted_at": "1970-01-01T00:00:20Z", "commit_id": head}
	check("blocked")
	old["state"] = "DISMISSED"
	check("approved")
	old["submitted_at"] = nil
	check("unknown")
}
