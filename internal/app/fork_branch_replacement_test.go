package app

import (
	"errors"
	"strings"
	"testing"
)

func TestQueuedBranchReplacementPreservesPredecessorProof(t *testing.T) {
	s, source, _, after := newQueueFixture(t)
	appendQueue(t, s, after)
	first := publishQueue(t, s, source)
	appendQueue(t, s, "")
	second := publishQueue(t, s, source)
	remote := &queueValidationSource{queueSource: source, branch: second.Branch, extra: Objects{
		"check:old-e2e": {"status": "in_progress"},
	}}
	s.GH = remote
	in, w := queueInput(t, s)
	workspace, err := s.PrepareWorkspace(t.Context(), in, source.repository)
	if err != nil {
		t.Fatal(err)
	}
	files := fixtureGit(t, source.repository, "", "ls-tree", second.ValidatedHead) + "\n"
	blob := fixtureGit(t, source.repository, "candidate", "hash-object", "-w", "--stdin")
	tree := fixtureGit(t, source.repository, files+"100644 blob "+blob+"\treplacement.txt\n", "mktree")
	candidate := mappedCommit(t, source.repository, tree, second.InitialTarget, second.Upstream)
	fixtureGit(t, workspace.Path, "", "reset", "--hard", candidate)
	writeMapping(t, workspace.MappingFile, []ForkCommitMapping{{
		Upstream: second.Upstream, Commit: candidate, Status: "ported", Reason: "Refine the adapted change.",
	}})
	store := s.Store.(*Store)
	s.Store = &expiredTestEvidenceStore{Persistence: store, store: store, afterInvalidation: func() {
		remote.extra["check:old-e2e"] = map[string]any{"status": "completed", "conclusion": "success"}
		remote.extra["check:old-required"] = map[string]any{"status": "completed", "conclusion": "success"}
		remote.extra["timeline:17"] = map[string]any{"id": 17, "node_id": "node", "event": "deployed", "created_at": "2026-01-01T00:00:00Z", "actor": "bot", "commit_id": nil}
	}}
	proof, err := s.TestWorkspace(t.Context(), in)
	if err != nil || !proof.Passed {
		t.Fatal(proof, err)
	}
	if _, err = s.CheckWork(t.Context(), in); !errors.Is(err, ErrStaleWork) {
		t.Fatal("the local test proof authorized stale GitHub work", err)
	}

	in, w = queueInput(t, s)
	originalGuide := w.Guide.Version
	input := GitHubActionInput{WorkInput: in, Action: "push", Ref: second.Branch, Base: second.InitialTarget, Head: candidate}
	if _, err = s.CheckGitHubAction(t.Context(), input); err == nil || !strings.Contains(err.Error(), "exact branch replacement") {
		t.Fatal("non-fast-forward push without a grant", err)
	}
	grant := ForkBranchReplacement{
		ForkID: s.Config.Forks[0].ID, PR: second.PR, Base: second.InitialTarget,
		SyncBranchReplacement: SyncBranchReplacement{Branch: second.Branch, From: second.ValidatedHead, To: candidate},
	}
	wrong := grant
	wrong.PR = first.PR
	s.Config.ForkBranchReplacements = []ForkBranchReplacement{wrong}
	if _, err = s.CheckGitHubAction(t.Context(), input); err == nil || !strings.Contains(err.Error(), "exact branch replacement") {
		t.Fatal("grant escaped its PR", err)
	}
	s.Config.ForkBranchReplacements = []ForkBranchReplacement{grant}
	if err = s.Config.validateForkBranchReplacements(); err != nil {
		t.Fatal(err)
	}

	in, w = queueInput(t, s)
	if w.Guide.Version != originalGuide || w.Fork.ValidatedHead != candidate || w.Fork.ValidatedGuide != originalGuide ||
		!queueReviewReady(w.Fork.Queue.Batches[0], originalGuide) {
		t.Fatal("changing the publication grant invalidated a passing proof or predecessor")
	}
	input.WorkInput = in
	got, err := s.CheckGitHubAction(t.Context(), input)
	if err != nil || !got.Permitted || got.ExpectedRemoteHead != second.ValidatedHead {
		t.Fatal("exact grant did not return a lease", got, err)
	}

	s.Config.ForkBranchReplacements = nil
	if _, err = s.CheckGitHubAction(t.Context(), input); err == nil || !strings.Contains(err.Error(), "exact branch replacement") {
		t.Fatal("revoked grant was accepted", err)
	}
}
