package app

import (
	"os"
	"strings"
	"testing"
)

func TestBatchApprovalKeepsParentProof(t *testing.T) {
	s, q, _ := newScheduledValidatedQueue(t, 2, 1)
	b := publishQueue(t, s, q)
	parent := b.Queue.Batches[0].Progress
	in, _ := queueInput(t, s)
	ws, err := s.PrepareWorkspace(t.Context(), in, q.repository)
	if err != nil {
		t.Fatal(err)
	}
	rows := []ForkCommitMapping{{Upstream: b.Upstream, Status: "not-applicable", Reason: "This feature is excluded from this distribution."}}
	writeMapping(t, ws.MappingFile, rows)
	f := s.Config.Forks[0]
	mapping := hash(canonical(rows))
	tree := fixtureGit(t, ws.Path, "", "rev-parse", "HEAD^{tree}")
	a := batchSkipApproval{ForkID: f.ID, Round: b.Round, Head: ws.Head, Tree: tree, Guide: in.GuideVersion, ForkSkipApproval: ForkSkipApproval{Target: ws.Base, Mapping: mapping, Review: "Independent review of exact scope"}}
	if s.Config.configDir == "" {
		t.Fatal("need an isolated config directory")
	}
	if err = os.MkdirAll(s.Config.PrivateFile(""), 0700); err != nil {
		t.Fatal(err)
	}
	path := s.Config.PrivateFile("skip-approval-" + b.Round + ".json")
	write := func(v batchSkipApproval) {
		t.Helper()
		if err := os.WriteFile(path, canonical(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*batchSkipApproval){
		func(v *batchSkipApproval) { v.Guide = hash([]byte("changed")) },
		func(v *batchSkipApproval) { v.Round = parent.Round },
		func(v *batchSkipApproval) { v.Head = q.target },
		func(v *batchSkipApproval) { v.Target = q.target },
		func(v *batchSkipApproval) { v.Mapping = hash([]byte("another")) },
		func(v *batchSkipApproval) { v.Review = " " },
		func(v *batchSkipApproval) { v.ForkID = "other" },
	} {
		wrong := a
		change(&wrong)
		write(wrong)
		if s.Config.batchApproval(f, b.Round, ws, mapping) != nil {
			t.Fatal("accepted unrelated review", wrong)
		}
	}
	wrong := a
	wrong.Tree = strings.Repeat("a", 40)
	write(wrong)
	if proof, e := s.TestWorkspace(t.Context(), in); e == nil || proof.Passed || !strings.Contains(e.Error(), "tested tree") {
		t.Fatal(proof, e)
	}
	write(a)
	in, _ = queueInput(t, s)
	proof, err := s.TestWorkspace(t.Context(), in)
	if err != nil || !proof.Passed || proof.Commits.SkipApproval == nil || *proof.Commits.SkipApproval != a.ForkSkipApproval {
		t.Fatal(proof, err)
	}
	_, w := queueInput(t, s)
	if w.Guide.Version != parent.ValidatedGuide || !sameForkProof(parent, w.Fork.Queue.Batches[0].Progress) || len(f.Validation.SkipApprovals) != 0 {
		t.Fatal("parent proof or policy changed")
	}
}

func TestMixedBatchApprovalRunsRegressionAndPreservesWriteChecks(t *testing.T) {
	s, q, _ := newScheduledValidatedQueue(t, 2, 2)
	in, w := queueInput(t, s)
	ws, err := s.PrepareWorkspace(t.Context(), in, q.repository)
	if err != nil {
		t.Fatal(err)
	}
	p := w.Fork
	first := p.BatchSources[0]
	tree := fixtureGit(t, q.repository, "", "merge-tree", "--write-tree", ws.Base, first)
	head := mappedCommit(t, q.repository, tree, ws.Base, first)
	fixtureGit(t, ws.Path, "", "reset", "--hard", head)
	rows := []ForkCommitMapping{
		{Upstream: first, Status: "ported", Commit: head, Reason: "Preserve downstream offset."},
		{Upstream: p.BatchSources[1], Status: "not-applicable", Reason: "No downstream component."},
	}
	writeMapping(t, ws.MappingFile, rows)
	a := batchSkipApproval{ForkID: s.Config.Forks[0].ID, Round: p.Round, Head: head, Tree: tree, Guide: in.GuideVersion, ForkSkipApproval: ForkSkipApproval{Target: ws.Base, Mapping: hash(canonical(rows)), Review: "Independent mixed manifest review"}}
	if err = os.MkdirAll(s.Config.PrivateFile(""), 0700); err != nil {
		t.Fatal(err)
	}
	path := s.Config.PrivateFile("skip-approval-" + p.Round + ".json")
	if err = os.WriteFile(path, canonical(a), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if proof, e := s.TestWorkspace(t.Context(), in); e == nil || proof.Passed || !strings.Contains(e.Error(), "need independent approval") {
		t.Fatal(proof, e)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	in, _ = queueInput(t, s)
	proof, err := s.TestWorkspace(t.Context(), in)
	if err != nil || !proof.Passed || proof.Commits == nil || len(proof.Commits.Steps) != 2 || proof.Commits.Steps[0].LogHash == "" || proof.Commits.SkipApproval == nil || *proof.Commits.SkipApproval != a.ForkSkipApproval {
		t.Fatal(proof, err)
	}
	in, _ = queueInput(t, s)
	check := GitHubActionInput{WorkInput: in, Action: "push", Ref: p.Branch, Head: head, Base: ws.Base}
	if got, e := s.CheckGitHubAction(t.Context(), check); e != nil || !got.Permitted {
		t.Fatal(got, e)
	}
	rows[1].Reason = "Different reason."
	writeMapping(t, ws.MappingFile, rows)
	if got, e := s.CheckGitHubAction(t.Context(), check); e == nil || got.Permitted {
		t.Fatal("permitted changed manifest", got)
	}
}
