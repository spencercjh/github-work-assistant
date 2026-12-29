package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ReviewRequests is a scoped observation, never a grant. Keep the raw Stamp
// response (including unrelated people and PR content) out of durable state.
type ReviewRequests struct {
	Repository    string   `json:"repository"`
	PR            int      `json:"pr"`
	Head          string   `json:"head"`
	Base          string   `json:"base"`
	Guide         string   `json:"guide"`
	State         string   `json:"state"`
	MissingGitHub []string `json:"missing_github,omitempty"`
	MissingStamp  []string `json:"missing_stamp,omitempty"`
}

func (r ReviewRequests) object() map[string]any {
	var status map[string]any
	_ = json.Unmarshal(canonical(r), &status)
	return status
}

// Descendants may record preparation while the head awaits a decision.
// Only the oldest unfinished entry can request integration review.
func requiresReviewRequests(w WorkContext) bool {
	p, a := w.Fork, w.Guide.QueueApproval
	return a != nil && p != nil && p.Queue != nil && p.BatchID == queueHead(*p) &&
		p.ParentBatch == "" && p.TargetBranch == a.Branch && slices.Contains(w.Guide.GitHubActions, "request-review")
}

func readStampPR(ctx context.Context, repo string, number int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "stamp", "pr", "view", strconv.Itoa(number), "-R", repo, "--json")
	cmd.WaitDelay = time.Second
	var out limitedBuffer
	// Expose only Write so io.Copy cannot bypass the response limit via ReadFrom.
	cmd.Stdout = struct{ io.Writer }{&out}
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type stampRequest struct {
	Reviewer struct {
		Kind, Handle, ID string
		Principal        struct {
			Kind, Handle, ID string
			Server           struct{ Relation string }
		}
	}
	HeadShaAtRequest, State, RequestedAt string
	NeedsReReview                        *bool
}

func (a QueueApproval) stampPending(raw []byte, p ForkProgress, repo string) (map[string]bool, bool) {
	var view struct {
		Repository, HeadSha, HeadRef, BaseRef, BaseRefHeadSha string
		Number                                                int
		ReviewRequests                                        json.RawMessage
	}
	if json.Unmarshal(raw, &view) != nil || !strings.EqualFold(view.Repository, repo) || view.Number != p.PR ||
		view.HeadSha != p.ValidatedHead || view.HeadRef != p.Branch || view.BaseRef != a.Branch || view.BaseRefHeadSha != p.ValidatedBase {
		return nil, false
	}
	// The CLI omits reviewRequests on an empty PR. An explicit null is
	// ambiguous, as are conflicting entries for a single local identity.
	var rows []stampRequest
	if view.ReviewRequests != nil && (json.Unmarshal(view.ReviewRequests, &rows) != nil || rows == nil) {
		return nil, false
	}
	seen := map[string]bool{}
	pending := map[string]bool{}
	for _, handle := range a.StampReviewers {
		pending[strings.ToLower(handle)] = false
	}
	for _, row := range rows {
		r := row.Reviewer
		if r.Handle == "" || r.Kind == "" {
			return nil, false
		}
		handle := "@" + strings.ToLower(r.Handle)
		if _, configured := pending[handle]; !configured {
			continue
		}
		person := r.Principal
		if r.Kind != "human" || person.Kind != "person" || person.Server.Relation != "this" || r.ID == "" || person.ID != r.ID || !strings.EqualFold(person.Handle, r.Handle) || !shaRE.MatchString(row.HeadShaAtRequest) {
			return nil, false
		}
		if row.HeadShaAtRequest != p.ValidatedHead {
			continue
		}
		when, err := time.Parse(time.RFC3339, row.RequestedAt)
		if err != nil || row.State != "pending" || row.NeedsReReview == nil || seen[handle] {
			return nil, false
		}
		seen[handle] = true
		if !*row.NeedsReReview && when.Unix() >= p.GenerationAt {
			pending[handle] = true
		}
	}
	return pending, true
}

func (a QueueApproval) observeRequests(ctx context.Context, repo string, p ForkProgress, objects Objects) *ReviewRequests {
	r := &ReviewRequests{Repository: repo, PR: p.PR, Head: p.ValidatedHead, Base: p.ValidatedBase, Guide: p.ValidatedGuide, State: "unknown"}
	switch decision := a.decision(objects, r.Head, p.GenerationAt); decision {
	case "approved", "blocked":
		r.State = decision
		return r
	case "unknown":
		return r
	}
	var users []string
	if json.Unmarshal(canonical(objects["pull"]["requested_reviewers"]), &users) != nil || users == nil {
		return r
	}
	pending := map[string]bool{}
	for _, login := range users {
		if login == "" || strings.TrimSpace(login) != login {
			return r
		}
		pending[strings.ToLower(login)] = true
	}
	for _, login := range a.Reviewers {
		if !pending[strings.ToLower(login)] {
			r.MissingGitHub = append(r.MissingGitHub, login)
		}
	}
	if len(a.StampReviewers) > 0 {
		raw, err := readStampPR(ctx, repo, p.PR)
		if err != nil {
			return r
		}
		stamp, ok := a.stampPending(raw, p, repo)
		if !ok {
			return r
		}
		for _, login := range a.Reviewers {
			if handle := a.StampReviewers[login]; handle != "" && !stamp[strings.ToLower(handle)] {
				r.MissingStamp = append(r.MissingStamp, handle)
			}
		}
	}
	r.State = "pending"
	if len(r.MissingStamp)+len(r.MissingGitHub) > 0 {
		r.State = "missing"
	}
	return r
}

// An in-flight queue collection can be shared with a caller that started
// after a write. Re-read just the head before issuing a grant or accepting
// review_only. A changed decision or invitation requires a fresh snapshot.
func (s *Service) currentRequests(ctx context.Context, w WorkContext, f ForkSpec) (*ReviewRequests, error) {
	p := w.Fork
	if p.Queue == nil || p.BatchID != queueHead(*p) {
		return nil, ErrWorkDenied
	}
	i := queueIndex(*p, p.BatchID)
	if i < 0 {
		return nil, ErrStaleWork
	}
	r := p.Queue.Batches[i].Observation.ReviewRequests
	if r == nil || r.Repository != f.Target.Repo || r.Guide != w.Guide.Version || r.PR != p.PR || r.Head != p.ValidatedHead || r.Base != p.ValidatedBase {
		return nil, ErrStaleWork
	}
	if r.State != "pending" && r.State != "missing" {
		return nil, errors.New("review request state unresolved or no longer actionable; refresh and notify the coordinator")
	}
	source, ok := s.GH.(ForkSource)
	if !ok {
		return nil, ErrWorkDenied
	}
	live, err := source.CollectFork(ctx, f, unqueuedProgress(*p))
	if err != nil {
		return nil, err
	}
	if live.Classification != p.Queue.Batches[i].Observation.Classification || live.PR != p.PR || live.IntegrationTarget != p.ValidatedBase || live.Objects["pull"]["base_sha"] != p.ValidatedBase ||
		!queueReviewReady(ForkQueuedBatch{Progress: *p, Observation: live}, w.Guide.Version) || live.Objects["pull"]["draft"] != false ||
		!reflect.DeepEqual(w.Guide.QueueApproval.observeRequests(ctx, f.Target.Repo, *p, live.Objects), r) {
		return nil, ErrStaleWork
	}
	return r, nil
}

// Stamp may also invite on GitHub. Issue only one platform's scope per
// check so the executor must read back before filling remaining gaps.
func (r ReviewRequests) action(in GitHubActionInput, p *ForkProgress) GitHubActionCheck {
	result := GitHubActionCheck{GitHubActionInput: in, ReviewRequestState: r.State, Repository: r.Repository, Number: r.PR, Branch: p.Branch, TargetBranch: p.TargetBranch, Verification: "All required invitations are pending. Do not resend."}
	if r.State != "missing" {
		return result
	}
	if len(r.MissingStamp) > 0 {
		result.StampReviewers = r.MissingStamp
		result.Verification = "Use your own Stamp session to request only the listed Stamp reviewers. Refresh and check again before any GitHub invitations."
	} else {
		result.Reviewers = r.MissingGitHub
		result.Verification = "Request only the listed GitHub reviewers. Refresh to confirm each pending invitation."
	}
	result.Permitted = len(result.Reviewers)+len(result.StampReviewers) > 0
	return result
}
