package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type blockedCollector struct {
	GitHub
	started chan struct{}
}

func (g blockedCollector) CheckIdentity(ctx context.Context) error {
	close(g.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestLoopDeliversWhileCollectionIsBlocked(t *testing.T) {
	store := freshTestStore(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/agent-api/context":
			io.WriteString(w, `{"agent":{"id":"sender-id","name":"collector","external":true},"server":{"id":"server-id"},"credential":{"capabilities":["read","send"]}}`)
		case "/internal/agent-api/send":
			io.WriteString(w, `{"ok":true,"state":"sent","messageId":"11111111-1111-1111-1111-111111111111"}`)
		default:
			t.Errorf("unexpected Raft endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	watch := Watch{Repo: "example/fixture", Number: 1}
	c := Config{
		Watches: []Watch{watch}, PollSeconds: 60, DeliverySeconds: 1,
		RaftMode: "external", RaftAPI: api.URL, ExternalAgent: "sender-id", ServerID: "server-id",
		DeliveryTarget: "dm:@worker~agent",
	}
	g := blockedCollector{started: make(chan struct{})}
	s := &Service{
		Config: c, Store: store, GH: g,
		Raft: &Raft{Config: c, Credential: "sk_agent_local_fixture", HTTP: api.Client(), Store: store},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Loop(ctx)
	}()
	defer func() { cancel(); <-done }()

	select {
	case <-g.started:
	case <-ctx.Done():
		t.Fatal("collection did not start")
	}
	id, err := store.Observe(ctx, watch.Key(), []byte(`{"title":"generated independently while collecting"}`))
	if err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("independent event did not reach Raft before collection completed")
		case <-ticker.C:
			ev, err := store.Event(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if ev.State == "accepted" {
				return
			}
		}
	}
}

type targetProbeStore struct {
	Persistence
	progress ForkProgress
}

func (s targetProbeStore) ForkProgress(context.Context, string) (ForkProgress, error) {
	return s.progress, nil
}

type targetProbeSource struct {
	GitHub
	target BranchRef
	head   string
	reads  int
}

func (g *targetProbeSource) branchHead(_ context.Context, target BranchRef) (string, error) {
	if target != g.target {
		return "", errors.New("unexpected target branch")
	}
	g.reads++
	return g.head, nil
}

func TestCollectionWakesEarlyWhenQueueIntegrationTargetMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base, squash := strings.Repeat("a", 40), strings.Repeat("b", 40)
		target := BranchRef{Repo: "example/fixture", Branch: "integration"}
		g := &targetProbeSource{target: target, head: base}
		s := &Service{
			Config: Config{
				PollSeconds: 60, ForkTargetPollSeconds: 15,
				Forks: []ForkSpec{{ID: "fixture", Target: target, Queue: &ForkQueueConfig{}}},
			},
			Store: targetProbeStore{progress: ForkProgress{
				BatchID: "selected", Queue: &ForkQueueState{Batches: []ForkQueuedBatch{
					{Progress: ForkProgress{BatchID: "oldest", PR: 286, Phase: "awaiting-review"},
						Observation: ForkObservation{IntegrationTarget: base}},
					{Progress: ForkProgress{BatchID: "selected", Phase: "working"}},
				}},
			}},
			GH: g,
		}
		start := time.Now()
		if !s.waitForCollection(t.Context(), nil) || time.Since(start) != time.Minute || g.reads == 0 {
			t.Fatal("unchanged target did not keep the normal collection cadence")
		}
		g.head = squash
		start = time.Now()
		if !s.waitForCollection(t.Context(), nil) || time.Since(start) != 15*time.Second {
			t.Fatal("integration branch movement did not trigger early collection")
		}
		if p, _ := s.Store.ForkProgress(t.Context(), "fork:fixture"); p.Queue.MergedThrough != "" {
			t.Fatal("a target probe must not verify a merge or move the cursor")
		}
	})
}

func terminalPollFixture(t *testing.T, pull bool) (*Service, string, func() int) {
	t.Helper()
	g, fixture := fakeGH(t, strings.Repeat("a", 40), strings.Repeat("b", 40))
	data := readFixture(t, fixture)
	issue := obj(data["repos/example/fixture/issues/1"])
	issue["state"], issue["updated_at"] = "closed", "2026-10-01T00:00:00Z"
	if pull {
		pr := obj(data["repos/example/fixture/pulls/1"])
		pr["state"], pr["merged"] = "closed", true
	} else {
		delete(issue, "pull_request")
	}
	writeFixture(t, fixture, data)
	log := filepath.Join(t.TempDir(), "requests")
	t.Setenv("GHRAFT_REQUEST_LOG", log)
	s := &Service{Config: Config{Watches: []Watch{{"example/fixture", 1}}, PollSeconds: 120}, GH: g, Store: freshTestStore(t)}
	if err := s.reconcileWatches(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, fixture, func() int {
		b, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

func TestTerminalPollingStopsUntilNotificationOrExplicitRefresh(t *testing.T) {
	for _, pull := range []bool{false, true} {
		name, fullRequests := "issue", 4
		if pull {
			name, fullRequests = "pull", 10
		}
		t.Run(name, func(t *testing.T) {
			s, fixture, requests := terminalPollFixture(t, pull)
			ctx, w := t.Context(), s.Config.Watches[0]
			// Seed an old collector snapshot with no polling metadata. Upgrades
			// must also stop existing terminal watches immediately.
			if err := s.collectWatch(ctx, w); err != nil {
				t.Fatal(err)
			}
			body, version, _ := s.Store.Snapshot(ctx, w.Key())
			observed, _ := s.Store.ObservedAt(ctx, w.Key())
			for range 30 {
				if attempted, err := s.pollWatch(ctx, w); err != nil || attempted {
					t.Fatal("terminal work was polled without a trigger", attempted, err)
				}
			}
			s = &Service{Config: s.Config, GH: s.GH, Store: openTestStore(t)}
			if attempted, err := s.pollWatch(ctx, w); err != nil || attempted || requests() != fullRequests {
				t.Fatal("restart resumed terminal polling", err, requests())
			}
			after, afterVersion, _ := s.Store.Snapshot(ctx, w.Key())
			afterObserved, _ := s.Store.ObservedAt(ctx, w.Key())
			events, _ := s.Store.Events(ctx, true)
			if string(body) != string(after) || version != afterVersion || observed != afterObserved || len(events) != 1 {
				t.Fatal("suspending polling changed evidence or discarded pending work")
			}
			// Reopening without a personal notification is intentionally not
			// detected in the background. An explicit refresh resumes polling.
			data := readFixture(t, fixture)
			obj(data["repos/example/fixture/issues/1"])["state"] = "open"
			pr := obj(data["repos/example/fixture/pulls/1"])
			pr["state"], pr["merged"] = "open", false
			writeFixture(t, fixture, data)
			if attempted, err := s.pollWatch(ctx, w); err != nil || attempted {
				t.Fatal(err)
			}
			if err := s.collectWatch(ctx, w); err != nil {
				t.Fatal(err)
			}
			if attempted, err := s.pollWatch(ctx, w); err != nil || !attempted || requests() != 3*fullRequests {
				t.Fatal("explicitly discovered reopen did not resume active polling", err, requests())
			}
		})
	}
}

type pollingSource struct {
	GH
	notifications []Notification
	failure       error
	discoveryErr  error
	polled        []Watch
}

func (g *pollingSource) Discover(context.Context, string) ([]Notification, string, error) {
	return g.notifications, time.Now().UTC().Format(time.RFC3339), g.discoveryErr
}
func (g *pollingSource) Collect(ctx context.Context, w Watch) ([]byte, error) {
	g.polled = append(g.polled, w)
	if g.failure != nil {
		return nil, g.failure
	}
	return g.GH.Collect(ctx, w)
}

func TestNotificationWakeSurvivesOverlapFailureAndRestart(t *testing.T) {
	s, fixture, _ := terminalPollFixture(t, true)
	ctx, w := t.Context(), s.Config.Watches[0]
	g := &pollingSource{GH: s.GH.(GH), notifications: []Notification{{Watch: w, UpdatedAt: 100, Version: "first"}}}
	s.GH, s.Config.Discover = g, true
	if err := s.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Collect(ctx); err != nil || len(g.polled) != 1 {
		t.Fatal("overlapping notification response retriggered a terminal refresh", err)
	}
	// Persist a fresh trigger, fail its refresh, then return no notifications.
	// The cursor has advanced, but the work must survive and retry on restart.
	g.notifications[0].UpdatedAt, g.notifications[0].Version = 101, "second"
	g.failure = ErrGitHubRateLimited
	s.Config.Watches = append(s.Config.Watches, Watch{w.Repo, 2})
	if err := s.Collect(ctx); !errors.Is(err, ErrGitHubRateLimited) || len(g.polled) != 2 {
		t.Fatal("rate limit did not stop the rest of the watch scan", err)
	}
	applied, _ := s.Store.Meta(ctx, appliedNotificationKey(w.Key()), "")
	if applied != "first" {
		t.Fatal("failed refresh consumed its durable trigger")
	}
	s.Config.Watches = s.Config.Watches[:1]
	g.notifications, g.failure = nil, nil
	data := readFixture(t, fixture)
	data["repos/example/fixture/issues/1/comments?per_page=100"] = []any{[]any{map[string]any{"id": 9, "body": "new after close"}}}
	writeFixture(t, fixture, data)
	// Use a fresh DB handle as well as a fresh service instance.
	s = &Service{Config: s.Config, GH: g, Store: openTestStore(t)}
	// The explicit second watch is no longer authorized after configuration removal.
	if err := s.Collect(ctx); err != nil || len(g.polled) != 3 {
		t.Fatal("restart did not retry the unsatisfied notification", err)
	}
	body, _, _ := s.Store.Snapshot(ctx, w.Key())
	if !strings.Contains(string(body), "new after close") {
		t.Fatal("notification-triggered update was lost")
	}
	// Old overlap data may not roll the watermark back and trigger another read.
	g.notifications = []Notification{{Watch: w, UpdatedAt: 100, Version: "first"}}
	if err := s.Collect(ctx); err != nil || len(g.polled) != 3 {
		t.Fatal("old notification replaced a newer watermark", err)
	}
	// A new notification discovers reopening, after which independent CI
	// changes must still be collected even without another notification.
	g.notifications = []Notification{{Watch: w, UpdatedAt: 102, Version: "third"}}
	data = readFixture(t, fixture)
	obj(data["repos/example/fixture/issues/1"])["state"] = "open"
	pr := obj(data["repos/example/fixture/pulls/1"])
	pr["state"], pr["merged"] = "open", false
	writeFixture(t, fixture, data)
	if err := s.Collect(ctx); err != nil || len(g.polled) != 4 {
		t.Fatal("notification did not discover reopening", err)
	}
	g.notifications = nil
	data["repos/example/fixture/commits/"+strings.Repeat("a", 40)+"/check-runs?per_page=100"] = []any{map[string]any{"check_runs": []any{map[string]any{"id": 7, "name": "regression", "status": "completed", "conclusion": "failure"}}}}
	writeFixture(t, fixture, data)
	if err := s.Collect(ctx); err != nil || len(g.polled) != 5 {
		t.Fatal("reopening did not resume active polling", err)
	}
	body, _, _ = s.Store.Snapshot(ctx, w.Key())
	if !strings.Contains(string(body), "regression") || !strings.Contains(string(body), "failure") {
		t.Fatal("CI changes after reopening were not collected")
	}
	g.discoveryErr = ErrGitHubRateLimited
	if err := s.Collect(ctx); !errors.Is(err, ErrGitHubRateLimited) || len(g.polled) != 5 {
		t.Fatal("discovery rate limit did not stop subsequent resource queries", err)
	}
}
