package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type editSource struct {
	*queueSource
	live map[string]any
	refs map[string]string
	full int
}

func (e *editSource) get(_ context.Context, path string) (map[string]any, error) {
	if path != fmt.Sprintf("repos/example/fixture/pulls/%.0f", e.live["number"]) {
		return nil, errors.New("unexpected PR read")
	}
	return e.live, nil
}
func (e *editSource) branchHead(_ context.Context, r BranchRef) (string, error) {
	return e.refs[r.Branch], nil
}
func (e *editSource) CollectFork(context.Context, ForkSpec, ForkProgress) (ForkObservation, error) {
	e.full++
	return ForkObservation{}, errors.New("full refresh attempted")
}

func TestQueueProvenanceEdit(t *testing.T) {
	s, q, _, after := newQueueFixture(t)
	appendQueue(t, s, after)
	first := publishQueue(t, s, q)
	appendQueue(t, s, "")
	child := publishQueue(t, s, q)
	mergeQueue(t, s, q, first.BatchID)
	r := q.prs[child.Branch]
	r.base, r.baseSHA = "main", q.target
	selectQueue(t, s, child.BatchID)
	before, _ := queueInput(t, s)
	if _, err := s.RebuildForkBatch(t.Context(), ForkQueueInput{WorkInput: before, Batch: child.BatchID}); err != nil {
		t.Fatal(err)
	}
	p, _, _ := portQueue(t, s, q)
	if p.RebuildFromHead != r.head || p.ValidatedHead == r.head {
		t.Fatal("missing publication gap")
	}

	r.body = "intro\n" + provenanceStart + "\nold\n" + provenanceEnd + "\nfooter"
	in, _ := queueInput(t, s)
	req := GitHubActionInput{WorkInput: in, Action: "edit-provenance", Head: p.ValidatedHead, Base: p.ValidatedBase, Ref: p.Branch, Body: "intro\n" + p.ValidatedPRSection + "\nfooter"}
	repo := map[string]any{"full_name": "example/fixture"}
	head := map[string]any{"ref": req.Ref, "sha": req.Head, "repo": repo}
	base := map[string]any{"ref": "main", "sha": req.Base, "repo": repo}
	live := map[string]any{"head": head, "base": base, "number": float64(p.PR), "state": "open", "merged": false, "draft": false, "title": "Integrate upstream", "body": r.body}
	e := &editSource{queueSource: q, live: live, refs: map[string]string{req.Ref: req.Head, "main": req.Base}}
	s.GH = e
	check := func(name string, in GitHubActionInput, permit bool) {
		t.Helper()
		got, err := s.CheckGitHubAction(t.Context(), in)
		if (err == nil) != permit || got.Permitted != permit || permit && (got.ExpectedBodyHash != hash([]byte(r.body)) || got.Action != in.Action || got.Number != p.PR || strings.Join(got.EditableFields, ",") != "body") {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
	check("exact", req, true)
	for k, v := range map[string]any{"title": "new", "body": "new", "merged": true, "state": "closed", "draft": true} {
		old := live[k]
		live[k] = v
		check(k, req, false)
		live[k] = old
	}
	for _, m := range []map[string]any{head, base} {
		for _, k := range []string{"sha", "ref", "repo"} {
			old := m[k]
			m[k] = "changed"
			check(k, req, false)
			m[k] = old
		}
	}
	for k, v := range e.refs {
		e.refs[k] = "changed"
		check("branch moved", req, false)
		e.refs[k] = v
	}
	for _, body := range []string{req.Body + "extra", "new" + req.Body, req.Body + provenanceEnd, r.body, ""} {
		bad := req
		bad.Body = body
		check("unrelated change", bad, false)
	}
	bad := req
	bad.GuideVersion = strings.Repeat("0", 64)
	check("guide", bad, false)
	bad = req
	bad.EvidenceVersion = strings.Repeat("0", 64)
	check("evidence", bad, false)
	if e.full != 0 {
		t.Fatal("unexpected queue refresh")
	}
	req.Action = "edit-pr"
	check("ordinary edit", req, false)
	if e.full == 0 {
		t.Fatal("ordinary edit skipped full refresh")
	}
}
