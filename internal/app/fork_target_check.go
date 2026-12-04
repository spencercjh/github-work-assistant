package app

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// A trusted integration publishes a check run on Head after verifying this
// exact candidate. Strict branch rules also require the head to contain Base.
type ForkTargetCheck struct {
	Repository string `json:"repository"`
	Branch     string `json:"target_branch"`
	Source     string `json:"source_branch"`
	Head       string `json:"head"`
	Base       string `json:"base"`
	Tree       string `json:"tree"`
	Guide      string `json:"guide_version"`
	Mapping    string `json:"mapping_sha256"`
	ExternalID string `json:"external_id"`
}

func forkTargetCheck(f ForkSpec, p ForkProgress) ForkTargetCheck {
	check := ForkTargetCheck{Repository: strings.ToLower(f.Target.Repo), Branch: f.Target.Branch, Source: p.Branch,
		Head: p.ValidatedHead, Base: p.ValidatedBase, Tree: p.ValidatedTree, Guide: p.ValidatedGuide, Mapping: p.ValidatedMapping}
	check.ExternalID = "ghraft:v1:" + hash(canonical(check))
	return check
}

type forkTargetChecks interface {
	checkForkTargetRules(context.Context, ForkSpec) error
	checkForkTargetResult(context.Context, ForkSpec, ForkTargetCheck) (int64, error)
}

func (g GH) checkForkTargetRules(ctx context.Context, f ForkSpec) error {
	rows, err := g.pages(ctx, "repos/"+f.Target.Repo+"/rules/branches/"+url.PathEscape(f.Target.Branch)+"?per_page=100", "")
	if err != nil {
		return err
	}
	return requireForkTargetRules(rows, *f.Validation)
}

func requireForkTargetRules(rows []map[string]any, policy ForkCommitPolicy) error {
	var reviews, strictCheck bool
	for _, row := range rows {
		params := obj(row["parameters"])
		switch row["type"] {
		case "pull_request":
			count, _ := params["required_approving_review_count"].(float64)
			reviews = reviews || (count >= 1 && params["dismiss_stale_reviews_on_push"] == true && params["require_last_push_approval"] == true)
		case "required_status_checks":
			if params["strict_required_status_checks_policy"] != true {
				continue
			}
			checks, _ := params["required_status_checks"].([]any)
			for _, check := range checks {
				c := obj(check)
				strictCheck = strictCheck || (c["context"] == policy.RequiredTargetCheck && c["integration_id"] == float64(policy.CheckAppID))
			}
		}
	}
	if !reviews || !strictCheck {
		return errors.New("target requires an active ruleset with independent, current approvals and the strict sync check pinned to its GitHub App")
	}
	return nil
}

func (g GH) checkForkTargetResult(ctx context.Context, f ForkSpec, want ForkTargetCheck) (int64, error) {
	query := url.Values{"check_name": {f.Validation.RequiredTargetCheck}, "filter": {"all"}, "per_page": {"100"}}
	rows, err := g.pages(ctx, "repos/"+f.Target.Repo+"/commits/"+want.Head+"/check-runs?"+query.Encode(), "check_runs")
	if err != nil {
		return 0, err
	}
	return latestForkTargetCheck(rows, *f.Validation, want)
}

func latestForkTargetCheck(rows []map[string]any, policy ForkCommitPolicy, want ForkTargetCheck) (int64, error) {
	var latest map[string]any
	var maxID int64
	for _, row := range rows {
		if row["name"] != policy.RequiredTargetCheck || obj(row["app"])["id"] != float64(policy.CheckAppID) {
			continue
		}
		id, ok := row["id"].(float64)
		if !ok || id < 1 || id >= 1<<53 || id != float64(int64(id)) {
			return 0, errors.New("invalid target check run ID")
		}
		if int64(id) == maxID {
			return 0, errors.New("ambiguous target check run")
		}
		if int64(id) > maxID {
			maxID, latest = int64(id), row
		}
	}
	if latest == nil || latest["head_sha"] != want.Head || latest["status"] != "completed" ||
		latest["conclusion"] != "success" {
		return 0, errors.New("the latest required CI check must succeed on the exact tested head")
	}
	if !policy.NativeCI && latest["external_id"] != want.ExternalID {
		return 0, errors.New("the latest trusted target check must succeed for the exact tested head, base, tree, policy and mapping")
	}
	return maxID, nil
}

func (s *Service) requireForkTargetGate(ctx context.Context, f ForkSpec, p *ForkProgress, requireCheck bool) (int64, error) {
	checks, ok := s.GH.(forkTargetChecks)
	if !ok {
		return 0, errors.New("GitHub source cannot verify the required target rules and check")
	}
	if err := checks.checkForkTargetRules(ctx, f); err != nil {
		return 0, err
	}
	if !requireCheck {
		return 0, nil
	}
	return checks.checkForkTargetResult(ctx, f, forkTargetCheck(f, *p))
}
