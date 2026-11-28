package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

const perCommitInstruction = "Map every entry in batch_sources in order, including side commits before the merge that introduced them. Port only the remaining integration change for a merge after its side commits, and document that change. Use one linear adapted commit and one full-SHA Upstream-Commit trailer for each ported entry. Skipped entries need an independent operator approval of the exact mapping and target. test-worktree runs the configured regression for every ported intermediate tree in its own worktree and writes the complete PR provenance. If all entries are approved skips, record the tested result with outcome accounted."

func forkCommitInstruction(queued bool) string {
	if queued {
		return perCommitInstruction + " Create each sync PR as ready for review."
	}
	return perCommitInstruction + " Use a draft unless publication as ready is authorized."
}

type ForkCommitPolicy struct {
	Mode                string             `json:"mode"`
	Profile             string             `json:"profile"`
	TimeoutMinutes      int                `json:"timeout_minutes,omitempty"`
	TestCommands        [][]string         `json:"test_commands,omitempty"`
	RequiredTargetCheck string             `json:"required_target_check"`
	CheckAppID          int64              `json:"check_app_id"`
	NativeCI            bool               `json:"native_ci,omitempty"`
	SkipApprovals       []ForkSkipApproval `json:"skip_approvals,omitempty"`
}

// Only trusted operator configuration can approve a skip. The digest includes
// the full ordered manifest, including the rationale and any ported commits.
type ForkSkipApproval struct {
	Target  string `json:"target"`
	Mapping string `json:"mapping_sha256"`
	Review  string `json:"review"`
}

func (p ForkCommitPolicy) validate() error {
	if p.Mode != "per_commit" || !forkIDRE.MatchString(p.Profile) || p.TimeoutMinutes < 0 || p.TimeoutMinutes > 120 ||
		(p.CheckAppID < 1 || p.CheckAppID >= 1<<53) || strings.TrimSpace(p.RequiredTargetCheck) != p.RequiredTargetCheck ||
		p.RequiredTargetCheck == "" || len(p.RequiredTargetCheck) > 100 || strings.ContainsAny(p.RequiredTargetCheck, "\r\n\x00") {
		return errors.New("per_commit validation requires a profile ID, timeout up to 120 minutes, required_target_check and a positive check_app_id")
	}
	seen := map[[2]string]bool{}
	for _, approval := range p.SkipApprovals {
		key := [2]string{approval.Target, approval.Mapping}
		if !shaRE.MatchString(approval.Target) || !idRE.MatchString(approval.Mapping) || strings.TrimSpace(approval.Review) == "" ||
			len(approval.Review) > 1000 || strings.ContainsAny(approval.Review, "\r\n\x00") || seen[key] {
			return errors.New("skip_approvals require unique exact target and mapping digests and an independent review reference")
		}
		seen[key] = true
	}
	return validateTestCommands(p.TestCommands)
}

func (p ForkCommitPolicy) skipApproval(base, mapping string) *ForkSkipApproval {
	for _, approval := range p.SkipApprovals {
		if approval.Target == base && approval.Mapping == mapping {
			return &approval
		}
	}
	return nil
}

type ForkCommitProof struct {
	Profile      string            `json:"profile"`
	Steps        []ForkCommitStep  `json:"steps"`
	SkipApproval *ForkSkipApproval `json:"skip_approval,omitempty"`
}

type ForkCommitStep struct {
	Upstream string `json:"upstream"`
	Status   string `json:"status"`
	Commit   string `json:"commit,omitempty"`
	Parent   string `json:"parent,omitempty"`
	Tree     string `json:"tree,omitempty"`
	LogHash  string `json:"log_sha256,omitempty"`
}

func forkMappingSources(p *ForkProgress) []string {
	if len(p.BatchSources) > 0 {
		return p.BatchSources
	}
	return p.BatchCommits
}

func (s *Service) testForkCommits(ctx context.Context, policy *ForkCommitPolicy, source Workspace, rows []ForkCommitMapping, mapping string, commands [][]string, out io.Writer) (*ForkCommitProof, string, error) {
	proof := &ForkCommitProof{Profile: policy.Profile, Steps: make([]ForkCommitStep, 0, len(rows))}
	if slices.ContainsFunc(rows, func(row ForkCommitMapping) bool { return row.Status != "ported" }) {
		proof.SkipApproval = policy.skipApproval(source.Base, mapping)
		if proof.SkipApproval == nil {
			return nil, "", fmt.Errorf("skipped entries need independent approval for target %s and mapping_sha256 %s", source.Base, mapping)
		}
	}
	parent := source.Base
	var tree string
	for _, row := range rows {
		step := ForkCommitStep{Upstream: row.Upstream, Status: row.Status, Commit: row.Commit}
		if row.Status == "ported" {
			candidate := source
			candidate.Head = row.Commit
			digest := sha256.New()
			log := io.MultiWriter(out, digest)
			fmt.Fprintf(log, "upstream: %s\nadapted: %s\nparent: %s\ntarget: %s\n", row.Upstream, row.Commit, parent, source.Base)
			var err error
			tree, err = s.testForkCandidate(ctx, candidate, commands, log, "")
			if err != nil {
				return nil, "", fmt.Errorf("regression at upstream %s adapted as %s: %w", row.Upstream, row.Commit, err)
			}
			step.Parent, step.Tree, step.LogHash = parent, tree, hex.EncodeToString(digest.Sum(nil))
			parent = row.Commit
		}
		proof.Steps = append(proof.Steps, step)
	}
	if tree == "" {
		var err error
		fmt.Fprintf(out, "all sources accounted for by independent review: %s\n", proof.SkipApproval.Review)
		tree, err = s.testForkCandidate(ctx, source, commands, out, "")
		if err != nil {
			return nil, "", err
		}
	}
	return proof, tree, nil
}

func forkAccountedTargetMatches(p ForkProgress, facts map[string]any) bool {
	// The completion snapshot may predate the collector's ancestry check.
	// The exact tested target itself already establishes containment.
	return forkCommitProofMatches(p, true) && (facts["target_sha"] == p.ValidatedBase || facts["contains_validated"] == true)
}

// The progress and validation attempt carry the shared base, guide/policy
// version, full mapping digest and complete log digest for every step.
func forkCommitProofMatches(p ForkProgress, allSkipped bool) bool {
	proof := p.ValidatedCommits
	if proof == nil || proof.Profile == "" || p.SyncMode != adaptedBatches || p.InitialTarget != p.ValidatedBase ||
		!shaRE.MatchString(p.ValidatedBase) || !shaRE.MatchString(p.ValidatedTree) ||
		!idRE.MatchString(p.ValidatedMapping) || !idRE.MatchString(p.TestLogHash) ||
		len(p.BatchSources) == 0 || len(p.BatchSources) != len(proof.Steps) {
		return false
	}
	v := p.Validation
	if v == nil || v.State != "passed" || v.Round != p.Round || v.Head != p.ValidatedHead || v.Base != p.ValidatedBase ||
		v.Guide != p.ValidatedGuide || v.Log != p.TestLog {
		return false
	}
	parent, lastTree := p.InitialTarget, ""
	skipped := false
	for i, step := range proof.Steps {
		if step.Upstream != p.BatchSources[i] {
			return false
		}
		switch step.Status {
		case "ported":
			if step.Parent != parent || !shaRE.MatchString(step.Commit) || !shaRE.MatchString(step.Tree) || !idRE.MatchString(step.LogHash) {
				return false
			}
			parent, lastTree = step.Commit, step.Tree
		case "already-present", "not-applicable":
			if step.Commit != "" || step.Tree != "" || step.Parent != "" || step.LogHash != "" {
				return false
			}
			skipped = true
		default:
			return false
		}
	}
	if skipped {
		a := proof.SkipApproval
		if a == nil || a.Target != p.ValidatedBase || a.Mapping != p.ValidatedMapping || a.Review == "" {
			return false
		}
	}
	if allSkipped {
		return p.ValidatedHead == p.ValidatedBase && lastTree == "" && skipped
	}
	return parent == p.ValidatedHead && lastTree == p.ValidatedTree && p.ValidatedHead != p.ValidatedBase
}

func forkValidationTimeout(policy *ForkCommitPolicy) time.Duration {
	if policy != nil && policy.TimeoutMinutes > 0 {
		return time.Duration(policy.TimeoutMinutes) * time.Minute
	}
	return forkTestTimeout
}
