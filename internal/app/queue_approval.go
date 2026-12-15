package app

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// QueueApproval limits both review requests and squash merges to one
// coordinator on the configured integration branch.
type QueueApproval struct {
	Branch      string   `json:"branch"`
	Coordinator string   `json:"coordinator"`
	Reviewers   []string `json:"reviewers"`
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
	return true
}

// Only a current, non-dismissed decision on this commit counts. Comments,
// requested reviewers and successful checks are not human decisions.
func (a QueueApproval) approved(objects Objects, head string, generation int64) bool {
	approved := false
	for _, user := range a.Reviewers {
		var last time.Time
		var lastID float64
		var decision string
		for k, r := range objects {
			if !strings.HasPrefix(k, "review:") || !strings.EqualFold(str(r["actor"]), user) || r["commit_id"] != head {
				continue
			}
			state := str(r["state"])
			if state != "APPROVED" && state != "CHANGES_REQUESTED" && state != "DISMISSED" {
				continue
			}
			id, ok := r["id"].(float64)
			if !ok || id <= 0 || id >= 1<<53 || float64(int64(id)) != id {
				return false
			}
			when, err := time.Parse(time.RFC3339, str(r["submitted_at"]))
			if err != nil || when.Unix() < generation {
				continue
			}
			if when.After(last) || (when.Equal(last) && id > lastID) {
				last, lastID, decision = when, id, state
			}
		}
		if decision == "CHANGES_REQUESTED" {
			return false
		}
		approved = approved || decision == "APPROVED"
	}
	return approved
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
		if i.PRDiscussion && i.PR == p.PR && i.Result.Outcome == "approved" && i.Result.Executor != "" && !strings.EqualFold(i.Result.Executor, in.Executor) {
			reviewed = true
		}
	}
	if !reviewed {
		return errors.New("current independent approval required on the tested head and base")
	}
	approved := a.approved(objects, in.Head, p.GenerationAt)
	if in.Action == "request-review" {
		if approved {
			return errors.New("already approved; do not request another review")
		}
		return nil
	}
	if !approved {
		return errors.New("current maintainer approval required on the tested head")
	}
	return nil
}
