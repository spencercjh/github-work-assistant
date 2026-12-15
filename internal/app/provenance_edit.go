package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type provenanceReader interface {
	branchHead(context.Context, BranchRef) (string, error)
	get(context.Context, string) (map[string]any, error)
}

// A rebuild may have just pushed its tested head. Refresh only the coordinates
// needed for the body edit. Never save this view as evidence for another action.
func (s *Service) checkProvenanceEdit(ctx context.Context, w WorkContext, in GitHubActionInput) (GitHubActionCheck, error) {
	var denied GitHubActionCheck
	p := w.Fork
	reader, ok := s.GH.(provenanceReader)
	if !ok || p == nil || p.Queue == nil || p.SyncMode != adaptedBatches || p.PR <= 0 ||
		p.BatchID != queueHead(*p) || p.ParentBatch != "" || p.ValidatedHead != in.Head ||
		p.ValidatedBase != in.Base || p.Branch != in.Ref || in.Head == "" || in.Base == "" {
		return denied, ErrWorkDenied
	}
	if err := requireForkWork(w, in.WorkInput); err != nil {
		return denied, err
	}
	f, ok := s.Config.Fork(w.Event.Key)
	if !ok || forkTargetBranch(f, *p) != f.Target.Branch {
		return denied, ErrWorkDenied
	}
	var snapshot Snapshot
	if json.Unmarshal(w.Snapshot, &snapshot) != nil {
		return denied, ErrStaleWork
	}
	issue, pull, facts := snapshot.Objects["issue"], snapshot.Objects["pull"], snapshot.Objects["fork"]
	if pull["state"] != "open" || pull["merged"] != false || pull["base"] != f.Target.Branch ||
		pull["head_ref"] != p.Branch || !strings.EqualFold(str(pull["head_repo"]), f.Target.Repo) ||
		facts["target_sha"] != in.Base || facts["integration_target_sha"] != in.Base {
		return denied, ErrStaleWork
	}
	old := str(issue["body"])
	if !onlyProvenanceChanged(old, in.Body, p.ValidatedPRSection) {
		return denied, errors.New("edit-provenance requires only the tested replacement of one existing provenance block")
	}
	for _, ref := range []BranchRef{f.Target, {Repo: f.Target.Repo, Branch: p.Branch}} {
		sha, err := reader.branchHead(ctx, ref)
		if err != nil {
			return denied, err
		}
		if (ref.Branch == f.Target.Branch && sha != in.Base) || (ref.Branch == p.Branch && sha != in.Head) {
			return denied, ErrStaleWork
		}
	}
	live, err := reader.get(ctx, fmt.Sprintf("repos/%s/pulls/%d", f.Target.Repo, p.PR))
	if err != nil {
		return denied, err
	}
	head, base := obj(live["head"]), obj(live["base"])
	if live["number"] != float64(p.PR) || live["state"] != "open" || live["merged"] != false || live["draft"] != false ||
		live["body"] != old || str(live["title"]) == "" || live["title"] != issue["title"] || head["ref"] != p.Branch || head["sha"] != in.Head ||
		base["ref"] != f.Target.Branch || base["sha"] != in.Base || !strings.EqualFold(str(obj(head["repo"])["full_name"]), f.Target.Repo) ||
		!strings.EqualFold(str(obj(base["repo"])["full_name"]), f.Target.Repo) {
		return denied, ErrStaleWork
	}
	// Reuse the normal workspace, test proof, mapping and PR checks.
	facts["remote_head"], pull["head"], pull["base_sha"] = in.Head, in.Head, in.Base
	w.Snapshot = canonical(snapshot)
	edit := in
	edit.Action = "edit-pr"
	check, err := s.checkForkAction(ctx, w, edit)
	if err != nil {
		return denied, err
	}
	// The live reads and local Git checks can overlap reassignment or a new batch.
	current, err := s.checkWork(ctx, in.WorkInput, "write")
	if err != nil {
		return denied, err
	}
	if err = requireForkWork(current, in.WorkInput); err != nil {
		return denied, err
	}
	if current.Fork.BatchID != p.BatchID || current.Fork.Revision != p.Revision || current.Fork.Round != p.Round {
		return denied, ErrStaleWork
	}
	check.ExpectedBodyHash = hash([]byte(old))
	check.Action = in.Action
	check.EditableFields = []string{"body"}
	check.Verification = "Replace only the existing provenance block with this exact tested body. Re-read the original body, head and base immediately before editing. Do not change the title or any other field."
	return check, nil
}

func onlyProvenanceChanged(old, body, section string) bool {
	old = strings.ReplaceAll(old, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	if old == body || strings.Count(old, provenanceStart) != 1 || strings.Count(old, provenanceEnd) != 1 || checkProvenanceBody(body, section) != nil {
		return false
	}
	prefix, rest, _ := strings.Cut(old, provenanceStart)
	_, suffix, ok := strings.Cut(rest, provenanceEnd)
	return ok && body == prefix+section+suffix
}
