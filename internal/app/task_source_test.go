package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSharedTaskSourceSurvivesTaskRetry(t *testing.T) {
	const sourceID = "aa111111-1111-4111-8111-111111111111"
	const taskID = "bb222222-2222-4222-8222-222222222222"
	const title = "同步 PR 101 · Support device B"
	sourceAttempts, taskAttempts := 0, 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/internal/agent-api/context":
			_, _ = w.Write([]byte(`{"agent":{"id":"sender","name":"sender","external":true},"server":{"id":"fixture"},"credential":{"capabilities":["read","send"]}}`))
		case "/internal/agent-api/send":
			sourceAttempts++
			var body map[string]string
			if json.NewDecoder(req.Body).Decode(&body) != nil || body["target"] != "#fixture" ||
				body["content"] != title || body["idempotencyKey"] != "task-key:source" {
				t.Error("unexpected source message request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "state": "sent", "messageId": sourceID})
		case "/internal/agent-api/tasks":
			if req.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []taskState{{
					Number: 7, MessageID: "task:7", ID: taskID, SourceMessageID: sourceID,
					ConversationAnchored: true, Owner: "worker", OwnerType: "agent", Status: "in_progress",
				}}})
				return
			}
			taskAttempts++
			var body sharedTaskRequest
			if json.NewDecoder(req.Body).Decode(&body) != nil || body.Channel != "#fixture" || body.Key != "task-key" ||
				len(body.Tasks) != 1 || body.Tasks[0]["source_message_id"] != sourceID ||
				body.Tasks[0]["description"] != "Stored original description" || body.Tasks[0]["title"] != title {
				t.Error("unexpected sourced task request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if taskAttempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tasks": []TaskDispatch{{Number: 7, MessageID: "task:7", ConversationAnchored: true}},
			})
		default:
			t.Errorf("unexpected Raft endpoint %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()

	raft := Raft{Config: Config{RaftAPI: remote.URL, RaftTaskSources: true}, HTTP: remote.Client(), Credential: "sk_agent_fixture"}
	batch := ForkQueuedBatch{
		Progress:    ForkProgress{PR: 101},
		Observation: ForkObservation{Objects: Objects{"issue": {"title": "Support device B"}}},
	}
	request := sharedTaskRequest{Channel: "#fixture", Key: "task-key", Tasks: []map[string]string{{
		"title": descriptiveProjectPRTitle(t.Context(), ForkSpec{}, batch, false), "description": "Stored original description",
	}}}
	if _, err := raft.postSharedTask(t.Context(), request); err == nil {
		t.Fatal("first create succeeded despite the temporary remote failure")
	}
	task, err := raft.postSharedTask(t.Context(), request)
	if err != nil || task.target() != "#fixture:#7" || task.MessageID != taskID {
		t.Fatalf("recovered task = %+v, err = %v", task, err)
	}
	if err := raft.verifyTaskOwner(t.Context(), "#fixture", 7, taskID, "@worker"); err != nil {
		t.Fatalf("verify stable task owner: %v", err)
	}
	if sourceAttempts != 2 || taskAttempts != 2 || request.Tasks[0]["source_message_id"] != "" {
		t.Fatalf("source attempts = %d, task attempts = %d, frozen request = %+v", sourceAttempts, taskAttempts, request)
	}
}

func TestSharedTaskStopsWhenSourceMessageIsHeld(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/internal/agent-api/send" {
			t.Errorf("unexpected Raft endpoint %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "state": "held"})
	}))
	defer remote.Close()

	raft := Raft{Config: Config{RaftAPI: remote.URL, RaftTaskSources: true}, HTTP: remote.Client()}
	request := sharedTaskRequest{Channel: "#fixture", Key: "task-key", Tasks: []map[string]string{{"title": "Private work"}}}
	if _, err := raft.postSharedTask(t.Context(), request); err == nil {
		t.Fatal("a held source must leave the task pending")
	}
}
