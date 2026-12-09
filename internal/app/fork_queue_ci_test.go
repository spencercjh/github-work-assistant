package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
)

func TestQueueChecksSupersedeOnlyVerifiedCancelledWorkflow(t *testing.T) {
	const repo = "example/fixture"
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	w := Watch{Repo: repo, Number: 287}
	pr := ciPullRequest{Number: w.Number, Head: ciPRRef{SHA: head, Ref: "sync/batch"}, Base: ciPRRef{SHA: base, Ref: "main"}}
	pull := map[string]any{"head": head, "head_ref": pr.Head.Ref, "base_sha": base, "base": pr.Base.Ref}
	policy := ForkCommitPolicy{NativeCI: true, CheckAppID: 15368, RequiredTargetCheck: "CI Required"}
	run := func(id, suite, number int64, status, conclusion string) ciWorkflowRun {
		return ciWorkflowRun{ID: id, WorkflowID: 7, CheckSuiteID: suite, RunNumber: number, Status: status, Conclusion: conclusion,
			Head: head, Branch: pr.Head.Ref, Event: "pull_request", Repository: ciRepository{FullName: repo},
			HeadRepository: ciRepository{FullName: repo}, PullRequests: []ciPullRequest{pr}}
	}
	oldRun := run(10, 20, 30, "completed", "cancelled")
	newRun := run(11, 21, 31, "in_progress", "")
	check := func(run ciWorkflowRun, id int, name, conclusion string) map[string]any {
		status := "completed"
		if conclusion == "" {
			status = "in_progress"
		}
		return map[string]any{"id": float64(id), "name": name, "status": status, "conclusion": conclusion, "head_sha": head,
			"app":         map[string]any{"id": float64(policy.CheckAppID), "slug": "github-actions"},
			"check_suite": map[string]any{"id": float64(run.CheckSuiteID)},
			"details_url": fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repo, run.ID, id)}
	}
	for _, tc := range []struct {
		name    string
		change  func(map[int64]ciWorkflowRun, []map[string]any)
		ignored map[float64]float64
		failed  bool
	}{
		{"new workflow run in progress", nil, map[float64]float64{100: 11, 101: 11}, false},
		{"new workflow run succeeded", func(runs map[int64]ciWorkflowRun, _ []map[string]any) {
			r := runs[11]
			r.Status, r.Conclusion = "completed", "success"
			runs[11] = r
		}, map[float64]float64{100: 11, 101: 11}, false},
		{"different workflow", func(runs map[int64]ciWorkflowRun, _ []map[string]any) {
			r := runs[11]
			r.WorkflowID++
			runs[11] = r
		}, nil, true},
		{"changed PR base", func(runs map[int64]ciWorkflowRun, _ []map[string]any) {
			r := runs[11]
			pr := pr
			pr.Base.SHA = strings.Repeat("c", 40)
			r.PullRequests = []ciPullRequest{pr}
			runs[11] = r
		}, nil, true},
		{"missing workflow lookup", func(runs map[int64]ciWorkflowRun, _ []map[string]any) {
			delete(runs, 11)
		}, nil, true},
		{"replacement fails", func(runs map[int64]ciWorkflowRun, rows []map[string]any) {
			r := runs[11]
			r.Status, r.Conclusion = "completed", "failure"
			runs[11] = r
			rows[2]["conclusion"] = "failure"
		}, nil, true},
		{"actual lint failure is not cancellation", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[0]["name"] = "lint"
		}, map[float64]float64{101: 11}, true},
		{"same job passed in the replacement run", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[0]["name"], rows[0]["conclusion"] = "cleanup", "cancelled"
			rows[1]["conclusion"] = "failure"
			rows[2]["status"], rows[2]["conclusion"] = "completed", "success"
		}, map[float64]float64{100: 11, 101: 11}, false},
		{"cancelled run with no cancelled job rows", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[1]["conclusion"] = "failure"
			rows[2]["status"], rows[2]["conclusion"] = "completed", "success"
		}, map[float64]float64{100: 11, 101: 11}, false},
		{"same job still running in the replacement run", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[1]["conclusion"] = "failure"
		}, map[float64]float64{100: 11}, true},
		{"different job passed in the replacement run", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[1]["conclusion"] = "failure"
			rows[2]["name"], rows[2]["status"], rows[2]["conclusion"] = "lint", "completed", "success"
		}, map[float64]float64{100: 11}, true},
		{"same job failed in the replacement run", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[1]["conclusion"] = "failure"
			rows[2]["status"], rows[2]["conclusion"] = "completed", "failure"
		}, map[float64]float64{100: 11}, true},
		{"ambiguous job name in the cancelled run", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			rows[0]["name"] = "compile"
			rows[1]["conclusion"] = "failure"
			rows[2]["status"], rows[2]["conclusion"] = "completed", "success"
		}, nil, true},
		{"old job belongs to a completed failed run", func(runs map[int64]ciWorkflowRun, rows []map[string]any) {
			r := runs[10]
			r.Conclusion = "failure"
			runs[10] = r
			rows[1]["conclusion"] = "failure"
			rows[2]["status"], rows[2]["conclusion"] = "completed", "success"
		}, nil, true},
		{"separate app is not a replacement", func(_ map[int64]ciWorkflowRun, rows []map[string]any) {
			obj(rows[2]["app"])["id"] = float64(123)
		}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runs := map[int64]ciWorkflowRun{10: oldRun, 11: newRun}
			rows := []map[string]any{check(oldRun, 100, "CI Required", "failure"), check(oldRun, 101, "compile", "cancelled"), check(newRun, 102, "compile", "")}
			if tc.change != nil {
				tc.change(runs, rows)
			}
			ignored := supersededQueueChecks(t.Context(), w, pull, rows, policy, func(_ context.Context, queriedRepo string, id int64) (ciWorkflowRun, error) {
				if queriedRepo != repo {
					t.Fatalf("unexpected repository lookup: %s", queriedRepo)
				}
				r, ok := runs[id]
				if !ok {
					return r, errors.New("workflow unavailable")
				}
				return r, nil
			})
			if !maps.Equal(ignored, tc.ignored) {
				t.Fatalf("ignored checks = %v, want %v", ignored, tc.ignored)
			}
			objects := Objects{}
			for _, row := range rows {
				k, normalized, _ := normalizeRow("check", row)
				if id := ignored[row["id"].(float64)]; id > 0 {
					normalized["superseded_by_workflow_run"] = id
				}
				objects[k] = normalized
			}
			if failed := queueRemoteFailure(objects); failed != tc.failed {
				t.Fatalf("failed = %v, want %v", failed, tc.failed)
			}
		})
	}
}
