package feishu

import (
	"encoding/json"
	"testing"
)

func imMessageEvent(senderOpen, senderUnion, senderUser, senderType, chatType, msgType, content string, mentions []mention) []byte {
	body := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "se_evt_001",
			"event_type": "im.message.receive_v1",
			"app_id":     "cli_testapp",
			"tenant_key": "tk_test",
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id":   map[string]any{"open_id": senderOpen, "union_id": senderUnion, "user_id": senderUser},
				"sender_type": senderType,
			},
			"message": map[string]any{
				"message_id":   "om_msg_001",
				"chat_id":      "oc_chat_001",
				"chat_type":    chatType,
				"message_type": msgType,
				"content":      content,
			},
		},
	}
	if mentions != nil {
		body["event"].(map[string]any)["message"].(map[string]any)["mentions"] = mentions
	}
	raw, _ := json.Marshal(body)
	return raw
}

func TestParseEventTextWithBotMention(t *testing.T) {
	mentions := []mention{
		{Key: "@_user_1", ID: openID{OpenID: "ou_bot", UnionID: "on_bot"}, Name: "研发助手"},
	}
	ev, err := ParseEvent(imMessageEvent("ou_alice", "on_alice", "u_alice", "user", "group", "text",
		`{"text":"@_user_1 帮我修下收银机小票打印机"}`, mentions))
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventID != "se_evt_001" || ev.EventType != "im.message.receive_v1" || ev.AppID != "cli_testapp" {
		t.Fatalf("header = %+v", ev)
	}
	if ev.Sender.ExternalUserKey() != "on_alice" {
		t.Fatalf("identity key should prefer union_id, got %q", ev.Sender.ExternalUserKey())
	}
	if ev.Message.Text != "@研发助手 帮我修下收银机小票打印机" {
		t.Fatalf("text = %q", ev.Message.Text)
	}
	if !ev.Message.BotMentioned("ou_bot") {
		t.Fatal("bot mention should be detected")
	}
	if ev.Message.ChatType != "group" || ev.Message.MessageID != "om_msg_001" || ev.Message.ChatID != "oc_chat_001" {
		t.Fatalf("message = %+v", ev.Message)
	}
}

func TestParseEventSenderOnlyOpenID(t *testing.T) {
	ev, err := ParseEvent(imMessageEvent("ou_only", "", "", "user", "p2p", "text", `{"text":"hi"}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Sender.ExternalUserKey() != "ou_only" {
		t.Fatalf("fallback = %q", ev.Sender.ExternalUserKey())
	}
	if ev.Message.BotMentioned("ou_bot") {
		t.Fatal("no mention, no bot hit")
	}
	// 未知 bot id 时的宽松退化：有 mention 即视为命中。
	withMention := ev
	withMention.Message.MentionOpenIDs = []string{"ou_x"}
	if !withMention.Message.BotMentioned("") {
		t.Fatal("fallback mode should treat any mention as bot hit")
	}
}

func TestParseEventBotSenderAndNonText(t *testing.T) {
	ev, err := ParseEvent(imMessageEvent("ou_bot", "on_bot", "", "app", "group", "image",
		`{"image_key":"img_x"}`, nil))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Sender.SenderType != "app" || ev.Message.Text != "" || ev.Message.Type != "image" {
		t.Fatalf("bot/non-text = %+v / %+v", ev.Sender, ev.Message)
	}
}

func TestParseEventMentionsNonEmployeeFlag(t *testing.T) {
	mentions := []mention{
		{Key: "@_user_1", ID: openID{OpenID: "ou_user", UserID: "u_user"}, Name: "同事"},
		{Key: "@_user_2", ID: openID{OpenID: "ou_bot2"}, Name: "助手"},
	}
	ev, err := ParseEvent(imMessageEvent("ou_a", "", "u_a", "user", "group", "text",
		`{"text":"@_user_1 @_user_2 ok"}`, mentions))
	if err != nil {
		t.Fatal(err)
	}
	if !ev.Message.MentionsNonEmployee {
		t.Fatal("mention without user_id must flag non-employee")
	}
	if len(ev.Message.MentionOpenIDs) != 2 {
		t.Fatalf("mentions = %v", ev.Message.MentionOpenIDs)
	}
}

func TestParseEventV1AndBadPayloads(t *testing.T) {
	if _, err := ParseEvent([]byte(`{"type":"url_verification","challenge":"x"}`)); err != nil {
		t.Fatalf("v1 type fallback: %v", err)
	}
	if _, err := ParseEvent([]byte(`{"header":{}}`)); err == nil {
		t.Fatal("missing event_type must error")
	}
	if _, err := ParseEvent([]byte(`not json`)); err == nil {
		t.Fatal("bad json must error")
	}
	// event 体形状异常不致命：事件名保留，供管道按 allowlist 处置。
	ev, err := ParseEvent([]byte(`{"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"e1"},"event":"broken"}`))
	if err != nil || ev.EventType != "im.message.receive_v1" || ev.Message.MessageID != "" {
		t.Fatalf("broken body tolerance: ev=%+v err=%v", ev, err)
	}
}
