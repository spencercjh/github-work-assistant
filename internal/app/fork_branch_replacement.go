package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ForkBranchReplacement grants one publication lease independently of the
// shared test guide. Other batches keep their proofs when this lease changes.
type ForkBranchReplacement struct {
	ForkID string `json:"fork_id"`
	PR     int    `json:"pr"`
	Base   string `json:"base"`
	SyncBranchReplacement
}

func (c Config) validateForkBranchReplacements() error {
	seen := map[string]bool{}
	for _, grant := range c.ForkBranchReplacements {
		f, ok := c.Fork("fork:" + grant.ForkID)
		key := fmt.Sprintf("%s:%d", grant.ForkID, grant.PR)
		if !ok || f.Queue == nil || grant.PR < 1 || seen[key] ||
			!validBranch(grant.Branch) || !strings.HasPrefix(grant.Branch, "ghraft/sync/"+f.ID+"/") ||
			!shaRE.MatchString(grant.Base) || !shaRE.MatchString(grant.From) || !shaRE.MatchString(grant.To) || grant.From == grant.To {
			return errors.New("fork_branch_replacements requires a configured queue, unique PR, generated branch and exact base/from/to commits")
		}
		g, err := c.RepositoryGuide(f.Target.Repo)
		if err != nil {
			return err
		}
		if g.ForkSyncMode != adaptedBatches || !slices.Contains(g.GitHubActions, "push") {
			return errors.New("fork_branch_replacements requires an adapted-batches queue with push permission")
		}
		seen[key] = true
	}
	return nil
}

func (c Config) allowsForkBranchReplacement(f ForkSpec, p *ForkProgress, pull map[string]any, in GitHubActionInput, remote string) bool {
	// The saved proof must have observed this exact remote head. A grant does
	// not authorize replacing a branch after it moves or a PR is retargeted.
	if p.SyncMode != adaptedBatches || p.Queue == nil || p.PR <= 0 || p.PendingPublishFrom != remote ||
		pull["state"] != "open" || pull["merged"] != false ||
		pull["head"] != remote || pull["head_ref"] != p.Branch || !strings.EqualFold(str(pull["head_repo"]), f.Target.Repo) ||
		pull["base"] != forkTargetBranch(f, *p) || pull["base_sha"] != in.Base {
		return false
	}
	return slices.Contains(c.ForkBranchReplacements, ForkBranchReplacement{
		ForkID: f.ID, PR: p.PR, Base: in.Base,
		SyncBranchReplacement: SyncBranchReplacement{Branch: p.Branch, From: remote, To: in.Head},
	})
}
