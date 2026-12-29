package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// Routine delivery must not mention the human itself: the executor asks only
// when there is a concrete decision, after reading the trusted configuration.
func (c Config) decisionInstruction(key string) string {
	const decision = "需要用户决策时，在本讨论用 raft action prepare 向 guide.decision_maker 定向发 question:ask 选择卡，简写问题、建议和影响。用待答卡片的完整消息 UUID 记录 needs-decision，文字提及无效。"
	const notification = "普通进展不提醒用户，同一未决问题复用原卡，已答复就继续处理。"
	if f, ok := c.Fork(key); ok && f.Queue != nil {
		return decision + "完成本地验证并发布 Ready PR 后，按指引核对 CI。CI 已启动且暂无失败时，记录 changes-ready 并继续准备下一批。已知失败或未解决的正确性问题阻止后续批次。合入仍须通过当前 CI 和评审。" + notification
	}
	return decision + "等待 CI 用 waiting。" + notification
}

// Read the card as its creator. The collector can confirm who posted a
// message, but only the executor can inspect its own card via action view.
// Never accept a caller-supplied receipt or parse a question out of prose.
func (s *Service) verifyDecisionReport(ctx context.Context, w WorkContext, in WorkResult) error {
	maker := w.Guide.DecisionMaker
	if !agentHandleRE.MatchString(maker) {
		return errors.New("configure decision_maker before recording needs-decision")
	}
	target := w.Guide.TaskTarget + ":" + in.TaskID[:8]
	if s.Config.SharedTasksFor(w.Event.Key) {
		root, err := s.fixedTask(ctx, w)
		if err != nil {
			return err
		}
		if err := s.verifyDecisionAuthor(ctx, root, in); err != nil {
			return err
		}
		target = root.target()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "raft", "action", "view", in.ReportID, "--json")
	cmd.WaitDelay = time.Second
	raw, err := cmd.Output()
	if err != nil {
		return errors.New("cannot verify decision card: run raft action view <report UUID> --json as the executor; check the original discussion before retrying")
	}
	return verifyQuestionCard(raw, s.Config.ServerID, target, in.ReportID, maker)
}

// The CLI adds ~human only to disambiguate a handle. Never normalize
// an agent DM, another recipient, a different thread or a channel.
func decisionConversation(got, target, maker string) bool {
	if !strings.HasPrefix(target, "dm:") {
		return got == target
	}
	peer, thread, ok := strings.Cut(strings.TrimPrefix(target, "dm:"), ":")
	if !ok || (peer != maker && peer != maker+"~human") {
		return false
	}
	return got == "dm:"+maker+":"+thread || got == "dm:"+maker+"~human:"+thread
}

func verifyQuestionCard(raw []byte, server, target, id, maker string) error {
	var card struct {
		OK, Readable, Open                            bool
		MessageID, State, Type, Conversation, WaitsOn string
		Metadata                                      struct {
			Kind, State, SourceServerID string
			Action                      struct {
				Type      string
				Addressee struct{ Kind, Handle string }
				Questions []struct {
					Kind, Text string
					Required   *bool
					Options    []struct{ Value, Label string }
				}
			}
		}
	}
	if json.Unmarshal(raw, &card) != nil || !card.OK || !card.Readable || card.MessageID != id || card.Metadata.SourceServerID != server || !decisionConversation(card.Conversation, target, maker) {
		return errors.New("Raft did not confirm the decision card in the original discussion")
	}
	action := card.Metadata.Action
	if card.Type != "question:ask" || card.Metadata.Kind != "action-card" || action.Type != "question:ask" || action.Addressee.Kind != "user" || "@"+action.Addressee.Handle != maker {
		return errors.New("needs-decision requires a question:ask card addressed to guide.decision_maker")
	}
	if !card.Open || card.State != "open" || card.Metadata.State != "prepared" || card.WaitsOn != maker {
		return errors.New("decision card is no longer awaiting the decision maker; check for an answer before continuing")
	}
	for _, q := range action.Questions {
		if (q.Kind != "single" && q.Kind != "multiple") || (q.Required != nil && !*q.Required) || strings.TrimSpace(q.Text) == "" {
			continue
		}
		labels, values := map[string]bool{}, map[string]bool{}
		for _, opt := range q.Options {
			label, value := strings.TrimSpace(opt.Label), strings.TrimSpace(opt.Value)
			if label == "" || value == "" || labels[label] || values[value] {
				return errors.New("decision options must have distinct non-empty labels and values")
			}
			labels[label], values[value] = true, true
		}
		if len(labels) >= 2 {
			return nil
		}
	}
	return errors.New("decision card requires a choice with at least two distinct options")
}

// Confirm authorship in the fixed discussion without consuming unread messages.
func (s *Service) verifyDecisionAuthor(ctx context.Context, root TaskDispatch, in WorkResult) error {
	if err := s.Raft.checkTaskChannel(ctx, root.Channel); err != nil {
		return err
	}
	query := url.Values{"channel": {root.target()}, "around": {in.ReportID}, "limit": {"10"}, "consume": {"false"}}
	raw, _, err := s.Raft.request(ctx, "/internal/agent-api/history?"+query.Encode(), nil, s.Raft.Credential, false)
	if err != nil {
		return err
	}
	var history struct {
		Target   string `json:"target"`
		Messages []struct {
			ID          string `json:"id"`
			MessageID   string `json:"message_id"`
			SenderName  string `json:"senderName"`
			SenderName2 string `json:"sender_name"`
			SenderType  string `json:"senderType"`
			SenderType2 string `json:"sender_type"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &history) != nil || (history.Target != "" && history.Target != root.target() && history.Target != root.Channel+":"+root.MessageID) {
		return errors.New("Raft did not confirm decision report history in the original discussion")
	}
	for _, message := range history.Messages {
		if message.ID != in.ReportID && message.MessageID != in.ReportID {
			continue
		}
		name, kind := message.SenderName, message.SenderType
		if name == "" {
			name = message.SenderName2
		}
		if kind == "" {
			kind = message.SenderType2
		}
		if "@"+strings.TrimPrefix(name, "@") != in.Executor || kind != "agent" {
			return errors.New("decision report must be sent by the current executor")
		}
		return nil
	}
	return errors.New("decision report not found in the original discussion; check the question card UUID before recording needs-decision")
}
