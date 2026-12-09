package app

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type queueWorkflowCheck struct {
	id                     float64
	suite                  float64
	replacedOnCancellation bool
}

// Keep canceled runs in the snapshot for audit. Only the same workflow's newer
// run on the same PR and revisions can supersede their cancellation results.
func supersededQueueChecks(ctx context.Context, w Watch, pull map[string]any, checks []map[string]any, policy ForkCommitPolicy, readRun func(context.Context, string, int64) (ciWorkflowRun, error)) map[float64]float64 {
	byRun := map[int64][]queueWorkflowCheck{}
	cancelled := false
	head := str(pull["head"])
	for _, row := range checks {
		runID, check, ok := queueWorkflowCheckRef(w.Repo, head, row, policy)
		if ok {
			cancelled = cancelled || row["conclusion"] == "cancelled"
			byRun[runID] = append(byRun[runID], check)
		}
	}
	if !cancelled || len(byRun) < 2 {
		return nil
	}

	runs := map[int64]ciWorkflowRun{}
	latest := map[int64]ciWorkflowRun{}
	for id, jobs := range byRun {
		run, err := readRun(ctx, w.Repo, id)
		if err != nil || run.ID != id || !queueWorkflowMatchesPR(run, w, pull) ||
			!slices.ContainsFunc(jobs, func(job queueWorkflowCheck) bool { return job.suite == float64(run.CheckSuiteID) }) {
			continue
		}
		runs[id] = run
		if run.RunNumber > latest[run.WorkflowID].RunNumber {
			latest[run.WorkflowID] = run
		}
	}

	superseded := map[float64]float64{}
	for id, run := range runs {
		newer := latest[run.WorkflowID]
		if run.Status != "completed" || run.Conclusion != "cancelled" || run.RunNumber >= newer.RunNumber {
			continue
		}
		running := slices.Contains([]string{"queued", "requested", "waiting", "pending", "in_progress"}, newer.Status)
		if !running && !(newer.Status == "completed" && newer.Conclusion == "success") {
			continue
		}
		for _, job := range byRun[id] {
			if job.suite == float64(run.CheckSuiteID) && job.replacedOnCancellation {
				superseded[job.id] = float64(newer.ID)
			}
		}
	}
	return superseded
}

func queueWorkflowCheckRef(repo, head string, row map[string]any, policy ForkCommitPolicy) (int64, queueWorkflowCheck, bool) {
	var check queueWorkflowCheck
	app := obj(row["app"])
	if row["head_sha"] != head || app["id"] != float64(policy.CheckAppID) || app["slug"] != "github-actions" {
		return 0, check, false
	}
	u, err := url.Parse(str(row["details_url"]))
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return 0, check, false
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 7 || !strings.EqualFold(strings.Join(parts[:2], "/"), repo) ||
		parts[2] != "actions" || parts[3] != "runs" || parts[5] != "job" {
		return 0, check, false
	}
	runID, runErr := strconv.ParseInt(parts[4], 10, 64)
	jobID, jobErr := strconv.ParseInt(parts[6], 10, 64)
	suite, _ := obj(row["check_suite"])["id"].(float64)
	if runErr != nil || jobErr != nil || runID < 1 || jobID < 1 || suite < 1 || row["id"] != float64(jobID) {
		return 0, check, false
	}
	cancelled := row["conclusion"] == "cancelled"
	requiredFailed := row["name"] == policy.RequiredTargetCheck && row["conclusion"] == "failure"
	return runID, queueWorkflowCheck{float64(jobID), suite, cancelled || requiredFailed}, true
}

func queueWorkflowMatchesPR(run ciWorkflowRun, w Watch, pull map[string]any) bool {
	head, branch := str(pull["head"]), str(pull["head_ref"])
	if run.WorkflowID < 1 || run.CheckSuiteID < 1 || run.RunNumber < 1 || run.Head != head || run.Branch != branch ||
		run.Event != "pull_request" || !strings.EqualFold(run.Repository.FullName, w.Repo) ||
		!strings.EqualFold(run.HeadRepository.FullName, w.Repo) {
		return false
	}
	return slices.ContainsFunc(run.PullRequests, func(pr ciPullRequest) bool {
		return pr.Number == w.Number && pr.Head.SHA == head && pr.Head.Ref == branch &&
			pr.Base.SHA == str(pull["base_sha"]) && pr.Base.Ref == str(pull["base"])
	})
}
