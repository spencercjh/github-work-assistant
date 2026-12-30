package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The CLI fixture only supports a read of the exact card. A test must
// never invoke a developer's live Raft CLI or send a question.
func decisionCLI(t *testing.T, target string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$#" = 4 ] && [ "$1 $2 $3 $4" = "action view ` + fixtureReport + ` --json" ] || exit 1
[ -n "$TEST_CARD" ] || exit 1
printf '%s' "$TEST_CARD"
`
	if err := os.WriteFile(filepath.Join(dir, "raft"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_CARD", `{"ok":true,"messageId":"`+fixtureReport+`","readable":true,"state":"open","open":true,"type":"question:ask","conversation":"`+target+`","waitsOn":"@owner",
 "metadata":{"kind":"action-card","sourceServerId":"server-id","state":"prepared","action":{"type":"question:ask","addressee":{"kind":"user","handle":"owner"},"questions":[{"kind":"single","required":true,"text":"Preserve the old API?","options":[{"value":"keep","label":"Keep"},{"value":"remove","label":"Remove"}]}]}}}`)
}

func decisionFixture(t *testing.T) (*Service, *taskAPI, WorkResult) {
	t.Helper()
	decisionCLI(t, "#github-work:"+fixtureTask[:8])
	f := &taskAPI{owner: "worker", status: "in_progress", reportID: fixtureReport, reportAuthor: "worker", reportKind: "agent", reportContent: "@owner Should we preserve the old API? I recommend preserving it until clients migrate."}
	s, ev := sharedFixture(t, f)
	s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = "@owner", "@owner"
	deliverEvent(t, s, ev)
	in := lifecycleInput(t, s, ev.ID)
	if _, err := s.LinkTask(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	return s, f, WorkResult{WorkInput: in, ReportID: fixtureReport, Outcome: "needs-decision", Summary: "Choose whether to preserve the old API; recommend preserving it during migration."}
}

func TestDecisionRequiresPublishedCardInOriginalDiscussion(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*taskAPI)
	}{
		{"wrong executor", func(f *taskAPI) { f.reportAuthor = "someone" }},
		{"human author", func(f *taskAPI) { f.reportKind = "user" }},
		{"different discussion", func(f *taskAPI) { f.historyTarget = "#github-work:00000000" }},
		{"no published report", func(f *taskAPI) { f.reportID = "" }},
		{"different message", func(f *taskAPI) { f.reportID = fixtureTask }},
		{"history unavailable", func(f *taskAPI) { f.historyStatus = 503 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, in := decisionFixture(t)
			tc.edit(f)
			if err := s.RecordWorkResult(t.Context(), in); err == nil {
				t.Fatal("unaddressed decision accepted")
			}
			w, err := s.WorkContext(t.Context(), in.EventID)
			if err != nil || len(w.History) != 0 {
				t.Fatal("failed request was recorded as handled", err)
			}
		})
	}
}

func TestDecisionRejectsPlainMentionAndUnverifiedCards(t *testing.T) {
	s, _, in := decisionFixture(t)
	raw := os.Getenv("TEST_CARD")
	for name, pair := range map[string][2]string{
		"plain mention only": {raw, ""},
		"invalid response":   {raw, "{"},
		"wrong message":      {fixtureReport, fixtureTask},
		"wrong server":       {"server-id", "other-server"},
		"wrong discussion":   {"#github-work:" + fixtureTask[:8], "#github-work:#17"},
		"unreadable":         {`"readable":true`, `"readable":false`},
		"not a question":     {"question:ask", "request:prepare"},
		"anyone":             {`"kind":"user"`, `"kind":"anyone"`},
		"wrong addressee":    {`"handle":"owner"`, `"handle":"owner-other"`},
		"wrong recipient":    {"@owner", "@other"},
		"answered":           {"prepared", "executed"},
		"withdrawn":          {`"state":"open"`, `"state":"withdrawn"`},
		"closed":             {`"open":true`, `"open":false`},
		"optional only":      {`"required":true`, `"required":false`},
		"no choice":          {"single", "text"},
		"same values":        {`"value":"remove"`, `"value":" keep "`},
		"blank value":        {`"value":"keep"`, `"value":" "`},
		"same labels":        {"Remove", "Keep"},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.ReplaceAll(raw, pair[0], pair[1])
			if changed == raw {
				t.Fatal("fixture did not change")
			}
			t.Setenv("TEST_CARD", changed)
			if err := s.RecordWorkResult(t.Context(), in); err == nil {
				t.Fatal("invalid decision accepted")
			}
			w, err := s.WorkContext(t.Context(), in.EventID)
			if err != nil || len(w.History) != 0 {
				t.Fatal("rejected card marked work handled", err)
			}
		})
	}
}

func TestDecisionCardInTaskConversation(t *testing.T) {
	decisionCLI(t, "#github-work:#17")
	t.Setenv("TEST_CARD", strings.Replace(os.Getenv("TEST_CARD"), "single", "multiple", 1))
	f := &taskAPI{owner: "worker", status: "in_progress", anchored: true, reportID: fixtureReport, reportAuthor: "worker", reportKind: "agent"}
	s, ev := sharedFixture(t, f)
	s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = "@owner", "@owner"
	deliverEvent(t, s, ev)
	in := lifecycleInput(t, s, ev.ID)
	if _, err := s.LinkTask(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	report := WorkResult{WorkInput: in, ReportID: fixtureReport, Outcome: "needs-decision", Summary: "Select supported clients."}
	if err := s.RecordWorkResult(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_CARD", strings.Replace(os.Getenv("TEST_CARD"), "prepared", "executed", 1))
	if err := s.RecordWorkResult(t.Context(), report); err == nil {
		t.Fatal("answered card still reusable")
	}
}

func TestDecisionCardOutsideSharedDelivery(t *testing.T) {
	s := Service{Config: Config{ServerID: "server-id"}}
	var w WorkContext
	w.Guide.TaskTarget, w.Guide.DecisionMaker = "dm:@owner", "@owner"
	decisionCLI(t, "dm:@owner:"+fixtureTask[:8])
	in := WorkResult{WorkInput: WorkInput{TaskID: fixtureTask}, ReportID: fixtureReport}
	if err := s.verifyDecisionReport(t.Context(), w, in); err != nil {
		t.Fatal(err)
	}
	w.Guide.TaskTarget = "dm:@owner~human"
	if err := s.verifyDecisionReport(t.Context(), w, in); err != nil {
		t.Fatal(err)
	}
	raw := os.Getenv("TEST_CARD")
	w.Guide.TaskTarget = "dm:@owner"
	t.Setenv("TEST_CARD", strings.Replace(raw, "dm:@owner:", "dm:@owner~human:", 1))
	if err := s.verifyDecisionReport(t.Context(), w, in); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []string{"dm:@owner~agent:" + fixtureTask[:8], "dm:@other:" + fixtureTask[:8], "dm:@owner:abcdef12"} {
		t.Setenv("TEST_CARD", strings.Replace(raw, "dm:@owner:"+fixtureTask[:8], wrong, 1))
		if err := s.verifyDecisionReport(t.Context(), w, in); err == nil {
			t.Fatal("wrong DM accepted", wrong)
		}
	}
	t.Setenv("TEST_CARD", "")
	if err := s.verifyDecisionReport(t.Context(), w, in); err == nil {
		t.Fatal("missing card accepted")
	}
}

func TestDecisionReportReuseDoesNotSendOrMentionAgain(t *testing.T) {
	s, f, in := decisionFixture(t)
	for _, alternate := range []bool{false, true} {
		f.alternateHistoryFields = alternate
		if err := s.RecordWorkResult(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	// A new event still blocked on the same unanswered question can reuse the
	// report. The collector must not generate another human notification.
	if _, err := s.Store.Observe(t.Context(), "example/fixture#1", []byte(`{"title":"new checks"}`)); err != nil {
		t.Fatal(err)
	}
	work, err := s.WorkContext(t.Context(), in.EventID)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := s.Store.Event(t.Context(), work.CurrentEventID)
	if err != nil {
		t.Fatal(err)
	}
	deliverEvent(t, s, ev)
	in.WorkInput = lifecycleInput(t, s, ev.ID)
	if _, err := s.LinkTask(t.Context(), in.WorkInput); err != nil {
		t.Fatal(err)
	}
	writes := f.updateWrites
	if err := s.RecordWorkResult(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if f.updateWrites != writes || f.creates != 1 || f.historyReads != 3 {
		t.Fatal("recording a decision sent another message or omitted verification")
	}
	if strings.Contains(f.first, "@owner") || !strings.Contains(f.first, "guide.decision_maker") || !strings.Contains(f.first, "question:ask") {
		t.Fatal("routine task did not give decision instructions or mentioned the human")
	}
	for _, raw := range f.updates {
		if strings.Contains(raw, "@owner") || !strings.Contains(raw, "guide.decision_maker") {
			t.Fatal("routine update unexpectedly mentioned the human or lost instructions")
		}
	}
}

func TestDecisionConfigurationAndOwnershipRemainRequired(t *testing.T) {
	s, f, in := decisionFixture(t)
	// A changed decision-maker is trusted guidance: the old input must be
	// refreshed/rebound, and an arbitrary or agent handle is not a human member.
	s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = "@worker", "@worker"
	if err := s.RecordWorkResult(t.Context(), in); !errors.Is(err, ErrStaleWork) {
		t.Fatal("decision configuration did not invalidate the old guide", err)
	}
	for _, who := range []string{"@worker", "@missing", ""} {
		s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = who, who
		in.WorkInput = lifecycleInput(t, s, in.EventID)
		if _, err := s.LinkTask(t.Context(), in.WorkInput); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordWorkResult(t.Context(), in); err == nil {
			t.Fatal("missing human decision-maker accepted", who)
		}
	}
	s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = "@owner", "@owner"
	in.WorkInput = lifecycleInput(t, s, in.EventID)
	if _, err := s.LinkTask(t.Context(), in.WorkInput); err != nil {
		t.Fatal(err)
	}
	f.owner = "successor"
	if err := s.RecordWorkResult(t.Context(), in); !errors.Is(err, ErrClaimUnavailable) {
		t.Fatal("old owner recorded a decision after handoff", err)
	}
	if f.historyReads != 0 {
		t.Fatal("denied caller read a report")
	}
}

func TestWaitingDoesNotRequireDecisionOrHistoryAccess(t *testing.T) {
	s, f, in := decisionFixture(t)
	s.Config.DecisionMaker, s.Raft.Config.DecisionMaker = "", ""
	in.WorkInput = lifecycleInput(t, s, in.EventID)
	if _, err := s.LinkTask(t.Context(), in.WorkInput); err != nil {
		t.Fatal(err)
	}
	in.Outcome, in.Summary = "waiting", "Waiting for CI; no human action needed."
	f.historyStatus = 403
	if err := s.RecordWorkResult(t.Context(), in); err != nil || f.historyReads != 0 {
		t.Fatal("ordinary waiting required a human mention", err)
	}
	w, _ := s.WorkContext(t.Context(), in.EventID)
	if len(w.History) != 1 || !json.Valid(w.History[0]) {
		t.Fatal("waiting result was not preserved")
	}
}

func TestQueueChannelDecision(t *testing.T) {
	s, _, _, after := newQueueFixture(t)
	s.Config.Forks[0].Channel = "#github-work"
	s.Config.DecisionMaker = "@owner"
	api := newProjectAPI(t, s)
	api.reportTask, api.reportAuthor, api.channelCard = fixtureTask, "worker", true
	appendQueue(t, s, after)
	in, w := queueInput(t, s)
	route := w.DecisionCard
	if route == nil || route.Target != "#github-work" || route.ReplyTo != w.Discussion.target() || !strings.HasPrefix(route.Ref, "sync-") {
		t.Fatalf("missing channel decision route: %+v", route)
	}
	decisionCLI(t, route.Target)
	raw := os.Getenv("TEST_CARD")
	card := strings.Replace(raw, `"action":{`, `"action":{"ref":"`+route.Ref+`",`, 1)
	report := WorkResult{WorkInput: in, ReportID: fixtureReport, Outcome: "needs-decision", Summary: "Decide which API to keep."}
	for name, bad := range map[string]string{
		"missing reference":       raw,
		"other batch":             strings.Replace(card, route.Ref, "another", 1),
		"wrong channel":           strings.Replace(card, route.Target, "#another", 1),
		"task instead of channel": strings.Replace(card, route.Target, route.ReplyTo, 1),
		"wrong recipient":         strings.Replace(card, `"handle":"owner"`, `"handle":"other"`, 1),
		"answered":                strings.Replace(card, `"open":true`, `"open":false`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEST_CARD", bad)
			if err := s.RecordWorkResult(t.Context(), report); err == nil {
				t.Fatal("accepted unrelated channel card")
			}
		})
	}
	t.Setenv("TEST_CARD", card)
	api.reportAuthor = "another"
	if err := s.RecordWorkResult(t.Context(), report); err == nil {
		t.Fatal("wrong author accepted")
	}
	api.reportAuthor = "worker"
	if err := s.RecordWorkResult(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	saved, err := s.WorkContextFor(t.Context(), in.EventID, w.Fork.BatchID, in.TaskID)
	if err != nil || saved.DecisionCard == nil || *saved.DecisionCard != *route || saved.Fork.Phase != "needs-decision" || saved.Fork.WorkStatus == nil || saved.Fork.WorkStatus.Result.ReportID != fixtureReport {
		t.Fatal("lost card or original task association", err)
	}
	for _, field := range []*string{&w.Fork.BatchID, &w.Fork.Round, &w.Discussion.MessageID} {
		old := *field
		*field = hash([]byte(old))
		if field == &w.Discussion.MessageID {
			*field = fixtureReport
		}
		changed := s.Config.decisionCardRoute(w)
		if changed == nil || changed.Ref == route.Ref {
			t.Fatal("reference reused across scopes")
		}
		*field = old
	}
}

func TestQueueCardFollowsBatchSelection(t *testing.T) {
	s, q, _, after := newQueueFixtureMode(t, false)
	s.Config.Forks[0].Channel = "#github-work"
	s.Config.DecisionMaker = "@owner"
	newProjectAPI(t, s)
	appendQueue(t, s, after)
	first := publishQueue(t, s, q)
	pr := prDiscussionItem(t, s, first)
	appendQueue(t, s, "")
	in, second := queueInput(t, s)
	one, err := s.WorkContextFor(t.Context(), in.EventID, first.BatchID, in.TaskID)
	if err != nil || one.DecisionCard == nil || second.DecisionCard == nil || one.DecisionCard.Ref == second.DecisionCard.Ref {
		t.Fatal("wrong batch route", err)
	}
	participant, err := s.WorkContextFor(t.Context(), in.EventID, first.BatchID, pr.Task.MessageID)
	if err != nil || participant.DecisionCard != nil {
		t.Fatal("review item received coordination route", err)
	}
}
