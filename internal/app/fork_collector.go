package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var compareReadRE = regexp.MustCompile(`^repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/compare/[a-f0-9]{40}\.\.\.[a-f0-9]{40}\?per_page=1$`)
var refReadRE = regexp.MustCompile(`^repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/git/(?:ref|matching-refs)/heads/(.+)$`)
var branchRulesReadRE = regexp.MustCompile(`^repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/rules/branches/(.+)\?per_page=100$`)
var commitReadRE = regexp.MustCompile(`^repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/git/commits/[a-f0-9]{40}$`)
var pullsReadRE = regexp.MustCompile(`^repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pulls\?[^\s#]*$`)

func validForkReadPath(path string) bool {
	if (compareReadRE.MatchString(path) && !strings.Contains(strings.SplitN(path, "/compare/", 2)[0], "..")) || (commitReadRE.MatchString(path) && !strings.Contains(path, "..")) {
		return true
	}
	if m := branchRulesReadRE.FindStringSubmatch(path); m != nil {
		branch, err := url.PathUnescape(m[1])
		return err == nil && validBranch(branch) && !strings.Contains(path, "..")
	}
	if m := refReadRE.FindStringSubmatch(path); m != nil {
		branch, err := url.PathUnescape(m[1])
		return err == nil && validBranch(branch) && !strings.Contains(path, "..")
	}
	return pullsReadRE.MatchString(path) && !strings.Contains(path, "..")
}

func (g GH) branchHead(ctx context.Context, ref BranchRef) (string, error) {
	row, err := g.get(ctx, "repos/"+ref.Repo+"/git/ref/heads/"+url.PathEscape(ref.Branch))
	if err != nil {
		return "", err
	}
	sha := str(obj(row["object"])["sha"])
	if row["ref"] != "refs/heads/"+ref.Branch || obj(row["object"])["type"] != "commit" || !shaRE.MatchString(sha) {
		return "", errors.New("branch did not resolve to the exact requested commit reference")
	}
	return sha, nil
}

func (g GH) containsCommit(ctx context.Context, repo, ancestor, head string) (bool, error) {
	if ancestor == "" {
		return false, nil
	}
	if !shaRE.MatchString(ancestor) || !shaRE.MatchString(head) {
		return false, errors.New("invalid ancestry revisions")
	}
	if ancestor == head {
		return true, nil
	}
	row, err := g.get(ctx, "repos/"+repo+"/compare/"+ancestor+"..."+head+"?per_page=1")
	if err != nil {
		return false, err
	}
	switch row["status"] {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	default:
		return false, errors.New("unknown comparison status")
	}
}

func (g GH) CollectFork(ctx context.Context, f ForkSpec, p ForkProgress) (ForkObservation, error) {
	o := ForkObservation{Classification: "public", Objects: Objects{}}
	for _, repo := range []string{f.Upstream.Repo, f.Target.Repo} {
		classification, err := g.RepositoryClassification(ctx, repo)
		if err != nil {
			return o, err
		}
		if classification == "private" {
			o.Classification = "private"
			o.PrivateRepos = append(o.PrivateRepos, strings.ToLower(repo))
		}
	}
	var err error
	if o.Upstream, err = g.branchHead(ctx, f.Upstream); err != nil {
		return o, err
	}
	targetRef := BranchRef{Repo: f.Target.Repo, Branch: forkTargetBranch(f, p)}
	if o.Target, err = g.branchHead(ctx, targetRef); err != nil {
		return o, err
	}
	o.IntegrationTarget = o.Target
	if targetRef.Branch != f.Target.Branch {
		if o.IntegrationTarget, err = g.branchHead(ctx, f.Target); err != nil {
			return o, err
		}
	}
	contains := func(ancestor, head string) (bool, error) {
		return g.containsCommit(ctx, f.Target.Repo, ancestor, head)
	}
	if f.LocalRepository != "" {
		// Keep unrelated GitHub requests outside the shared local Git lock.
		err = withForkGitRepository(ctx, f, func(local *forkGitRepository) error {
			for _, revision := range []struct{ repo, sha string }{{f.Upstream.Repo, o.Upstream}, {f.Target.Repo, o.Target}, {f.Target.Repo, o.IntegrationTarget}, {f.Upstream.Repo, p.Upstream}} {
				if err := local.ensureCommit(ctx, revision.repo, revision.sha); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return o, err
		}
		contains = func(ancestor, head string) (yes bool, err error) {
			err = withForkGitRepository(ctx, f, func(local *forkGitRepository) error {
				yes, err = local.contains(ctx, ancestor, head)
				return err
			})
			return yes, err
		}
	}
	if o.ContainsLatest, err = contains(o.Upstream, o.Target); err != nil {
		return o, err
	}
	if o.ContainsPinned, err = contains(p.Upstream, o.Target); err != nil {
		return o, err
	}
	// The deterministic per-round branch recovers a PR created before a crash,
	// including a response lost before its number could be saved locally.
	if p.Round != "" && p.Branch != "" {
		refs, err := g.api(ctx, "repos/"+f.Target.Repo+"/git/matching-refs/heads/"+url.PathEscape(p.Branch), false)
		if err != nil {
			return o, err
		}
		var matches []map[string]any
		if json.Unmarshal(refs, &matches) != nil {
			return o, errors.New("invalid sync ref response")
		}
		for _, ref := range matches {
			if ref["ref"] == "refs/heads/"+p.Branch {
				o.SyncHead = str(obj(ref["object"])["sha"])
				if !shaRE.MatchString(o.SyncHead) || obj(ref["object"])["type"] != "commit" {
					return o, errors.New("invalid sync branch commit")
				}
			}
		}
		q := url.Values{"state": {"all"}, "head": {strings.Split(f.Target.Repo, "/")[0] + ":" + p.Branch}, "base": {targetRef.Branch}, "per_page": {"100"}}
		if p.BatchID != "" {
			q.Del("base")
		} // Find manual retargets and lost-create responses by immutable head branch.
		rows, err := g.pages(ctx, "repos/"+f.Target.Repo+"/pulls?"+q.Encode(), "")
		if err != nil {
			return o, err
		}
		if len(rows) > 1 {
			return o, errors.New("multiple PRs for the sync branch; reconcile before continuing")
		}
		if len(rows) == 1 {
			number, ok := rows[0]["number"].(float64)
			if !ok || number < 1 || number != float64(int(number)) {
				return o, errors.New("invalid sync PR number")
			}
			o.PR = int(number)
			if p.PR != 0 && p.PR != o.PR {
				return o, errors.New("sync PR identity changed")
			}
			var queueCI *ForkCommitPolicy
			if f.Queue != nil && f.Validation != nil && f.Validation.NativeCI {
				queueCI = f.Validation
			}
			body, err := g.collect(ctx, Watch{f.Target.Repo, o.PR}, true, queueCI)
			if err != nil {
				return o, err
			}
			var snap Snapshot
			if json.Unmarshal(body, &snap) != nil {
				return o, errors.New("invalid sync PR snapshot")
			}
			pull := snap.Objects["pull"]
			if pull["head_ref"] != p.Branch || (p.BatchID == "" && pull["base"] != targetRef.Branch) || !strings.EqualFold(str(pull["head_repo"]), f.Target.Repo) {
				return o, errors.New("PR does not match the configured sync branch and target")
			}
			o.Objects = snap.Objects
		} else if p.PR != 0 {
			return o, errors.New("previous sync PR was not returned; do not replace it")
		}
	}
	// Verify the actual merge against the tested target, upstream and tree only
	// after the corresponding PR was actually merged.
	pull := o.Objects["pull"]
	if pull["merged"] == true && pull["base"] == f.Target.Branch && targetRef.Branch == f.Target.Branch && validForkProofHead(p) && shaRE.MatchString(p.ValidatedTree) && pull["head"] == p.ValidatedHead {
		o.MergeCommit = str(pull["merge_commit_sha"])
		if !shaRE.MatchString(o.MergeCommit) {
			return o, errors.New("merged PR has no valid merge commit")
		}
		if f.LocalRepository != "" {
			err = withForkGitRepository(ctx, f, func(local *forkGitRepository) error {
				if err := local.ensureCommit(ctx, f.Target.Repo, o.MergeCommit); err != nil {
					return err
				}
				return local.ensureCommit(ctx, f.Target.Repo, p.ValidatedHead)
			})
			if err != nil {
				return o, err
			}
		}
		mergeInTarget, err := contains(o.MergeCommit, o.Target)
		if err != nil {
			return o, err
		}
		testedInMerge, err := contains(p.ValidatedHead, o.MergeCommit)
		if err != nil {
			return o, err
		}
		upstreamInMerge := p.SyncMode == adaptedBatches
		if !upstreamInMerge {
			upstreamInMerge, err = contains(p.Upstream, o.MergeCommit)
			if err != nil {
				return o, err
			}
		}
		mergeCommit, err := g.get(ctx, "repos/"+f.Target.Repo+"/git/commits/"+o.MergeCommit)
		if err != nil {
			return o, err
		}
		tree := str(obj(mergeCommit["tree"])["sha"])
		if !shaRE.MatchString(tree) {
			return o, errors.New("invalid commit tree")
		}
		parents, _ := mergeCommit["parents"].([]any)
		parentsMatch := len(parents) == 2 && str(obj(parents[0])["sha"]) == p.ValidatedBase && str(obj(parents[1])["sha"]) == p.ValidatedHead
		o.ContainsValidated = mergeInTarget && testedInMerge
		historyMatches := parentsMatch && testedInMerge && upstreamInMerge
		if p.SyncMode == adaptedBatches {
			// Squash preserves the tested result, not the adapted branch's ancestry.
			// A new merge commit needs an exact operator acceptance; observing a
			// merge alone never waives the configured squash policy.
			squash := len(parents) == 1 && str(obj(parents[0])["sha"]) == p.ValidatedBase
			completedMerge := p.Phase == "synced" && p.LastSuccess == p.Upstream && historyMatches
			acceptedMerge := historyMatches && acceptedForkMerge(g.ForkMergeAcceptances, f, o.PR, o.MergeCommit)
			historyMatches = squash || completedMerge || acceptedMerge
		}
		o.MergeVerified = mergeInTarget && historyMatches && tree == p.ValidatedTree
	}
	if p.Phase == "accounted" && forkCommitProofMatches(p, true) {
		o.ContainsValidated, err = contains(p.ValidatedBase, o.Target)
		if err != nil {
			return o, err
		}
	}
	// Pin all fetched facts to one target revision; CI/reviews are already
	// protected against moving PR heads by the ordinary PR collector.
	if target, err := g.branchHead(ctx, targetRef); err != nil || target != o.Target {
		if err != nil {
			return o, err
		}
		return o, fmt.Errorf("fork target changed during collection; retry")
	}
	if targetRef.Branch != f.Target.Branch {
		if target, err := g.branchHead(ctx, f.Target); err != nil {
			return o, err
		} else if target != o.IntegrationTarget {
			return o, errors.New("integration branch changed during collection; retry")
		}
	}
	return o, nil
}
