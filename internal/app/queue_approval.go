package app

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// QueueApproval limits both review requests and squash merges to one
// coordinator on the configured integration branch.
type QueueApproval struct {
	Branch         string            `json:"branch"`
	Coordinator    string            `json:"coordinator"`
	StampReviewers map[string]string `json:"stamp_reviewers,omitempty"`
	Reviewers      []string          `json:"reviewers"`
}

var reviewerLogin = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

func (a QueueApproval) valid() bool {
	if !validBranch(a.Branch) || !agentHandleRE.MatchString(a.Coordinator) || len(a.Reviewers) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, name := range a.Reviewers {
		key := strings.ToLower(name)
		if !reviewerLogin.MatchString(name) || seen[key] {
			return false
		}
		seen[key] = true
	}
	handles := map[string]bool{}
	for login, handle := range a.StampReviewers {
		key := strings.ToLower(handle)
		if !slices.Contains(a.Reviewers, login) || !agentHandleRE.MatchString(handle) || handles[key] {
			return false
		}
		handles[key] = true
	}
	return true
}

// Resolve the last decision per maintainer across the entire PR before
// applying the revision fence. A push never dismisses a change request.
func (a QueueApproval) decision(objects Objects, head string, generation int64) string {
	var approved, unresolved, rejectedHead bool
	for _, user := range a.Reviewers {
		var last time.Time
		var lastID float64
		var decision, commit string
		for k, r := range objects {
			if !strings.HasPrefix(k, "review:") || !strings.EqualFold(str(r["actor"]), user) {
				continue
			}
			state := str(r["state"])
			if state != "APPROVED" && state != "CHANGES_REQUESTED" && state != "DISMISSED" {
				continue
			}
			id, ok := r["id"].(float64)
			when, err := time.Parse(time.RFC3339, str(r["submitted_at"]))
			if !ok || id <= 0 || id >= 1<<53 || float64(int64(id)) != id || err != nil {
				return "unknown"
			}
			if when.After(last) || (when.Equal(last) && id > lastID) {
				last, lastID, decision, commit = when, id, state, str(r["commit_id"])
			}
		}
		switch decision {
		case "CHANGES_REQUESTED":
			if !shaRE.MatchString(commit) {
				return "unknown"
			}
			unresolved = true
			rejectedHead = rejectedHead || commit == head
		case "APPROVED":
			approved = approved || (commit == head && last.Unix() >= generation)
		}
	}
	// Invite again only after a new fix, and never re-invite a maintainer
	// who already approved this revision while another objection is open.
	if rejectedHead || (unresolved && approved) {
		return "blocked"
	}
	if approved {
		return "approved"
	}
	return "undecided"
}

func (c ForkCollaboration) hasSyncActor(executor string) bool {
	for _, item := range c.Items {
		if item.Kind != "sync" && item.Kind != "coordinate" {
			continue
		}
		for _, actor := range item.Actors {
			if strings.EqualFold(actor, executor) {
				return true
			}
		}
	}
	return false
}

func (a QueueApproval) check(w WorkContext, f ForkSpec, in GitHubActionInput, objects Objects) error {
	p := w.Fork
	if p == nil || p.Queue == nil || p.SyncMode != adaptedBatches || f.Validation == nil || f.Channel == "" ||
		f.Target.Branch != a.Branch || in.Executor != a.Coordinator || w.Collaboration == nil ||
		w.Collaboration.ID != p.BatchID || p.Phase != "awaiting-review" || p.BatchID != queueHead(*p) ||
		p.ParentBatch != "" || in.Ref != a.Branch || objects["pull"]["base_sha"] != in.Base ||
		objects["fork"]["integration_target_sha"] != in.Base {
		return ErrWorkDenied
	}
	item := w.Collaboration.item(in.TaskID)
	if item == nil || item.Revoked || item.Kind != "coordinate" {
		return ErrWorkDenied
	}
	reviewed := false
	for _, i := range w.Collaboration.Items {
		if i.Revoked || i.Kind != "review" || i.Result == nil || !contributionCurrent(w, *i.Result) {
			continue
		}
		if i.Result.Outcome == "changes-requested" {
			return errors.New("resolve the current independent review before proceeding")
		}
		if i.PRDiscussion && i.PR == p.PR && i.Result.Outcome == "approved" && i.Result.Executor != "" && !strings.EqualFold(i.Result.Executor, in.Executor) && !w.Collaboration.hasSyncActor(i.Result.Executor) {
			reviewed = true
		}
	}
	if !reviewed {
		return errors.New("current independent approval required on the tested head and base")
	}
	decision := a.decision(objects, in.Head, p.GenerationAt)
	if in.Action == "request-review" {
		if decision == "approved" {
			return errors.New("already approved; do not request another review")
		}
		if decision != "undecided" {
			return errors.New("resolve the current maintainer decision before inviting reviewers")
		}
		return nil
	}
	if decision != "approved" {
		return errors.New("current maintainer approval required on the tested head")
	}
	return nil
}
