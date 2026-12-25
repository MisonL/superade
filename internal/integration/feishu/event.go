package feishu

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Event 是飞书事件帧 payload 的规范化投影（v2 schema；v1 老格式仅保留事件名与 id，
// 供管道按 allowlist 处置，不做业务映射）。payload 属外部不可信数据：所有字段
// 只作数据用，任何下游拼接前必须按不可信输入处理。
type Event struct {
	EventID   string
	EventType string
	AppID     string
	TenantKey string
	Sender    Sender
	Message   Message
	Raw       json.RawMessage
}

// Sender 是消息发送者身份（飞书 im.message.receive_v1 的 sender 投影）。
type Sender struct {
	UnionID    string
	UserID     string
	OpenID     string
	SenderType string // "user" | "app"
}

// ExternalUserKey 是身份映射键：优先 union_id（同开发者跨应用稳定），
// 回落 open_id（同应用内稳定）。两者皆空返回空串（机器/未知主体）。
func (s Sender) ExternalUserKey() string {
	if s.UnionID != "" {
		return s.UnionID
	}
	return s.OpenID
}

// Message 是群聊/单聊消息的最小投影。
type Message struct {
	MessageID string
	ChatID    string
	ChatType  string // "p2p" | "group"
	Type      string // text|post|image|file|audio|media|sticker|share_chat|...
	// Text 是去掉 @ 占位符后的纯文本（仅 text 类型解析；其它类型为空）。
	Text string
	// MentionOpenIDs 是被 @ 成员的 open_id 列表（含被 @ 的机器人）。
	MentionOpenIDs []string
	// MentionsNonEmployee 标记存在 user_id 为空的 mention——企业成员必有
	// user_id，为空即机器人/外部主体（第三方客户端通行判定）。
	MentionsNonEmployee bool
}

// BotMentioned 判定消息是否 @ 了本机器人：
//   - 知道 bot open_id（verify 时经 bot 信息接口落进 config）→ 精确匹配；
//   - 未知时退化为启发式：存在任何 mention 即视为命中——飞书默认「被 @ 才收」
//     的群消息语义下，事件能到达本应用本身就意味着被 @。宁可保守命中后由
//     建单路径复核，不因缺 bot id 静默丢弃全部来件。
func (m Message) BotMentioned(botOpenID string) bool {
	if botOpenID == "" {
		return len(m.MentionOpenIDs) > 0 || m.MentionsNonEmployee
	}
	for _, id := range m.MentionOpenIDs {
		if id == botOpenID {
			return true
		}
	}
	return false
}

const (
	maxMentions  = 200
	maxTextRunes = 65536
)

type openID struct {
	UnionID string `json:"union_id"`
	UserID  string `json:"user_id"`
	OpenID  string `json:"open_id"`
}

type mention struct {
	Key  string `json:"key"`
	ID   openID `json:"id"`
	Name string `json:"name"`
}

type eventEnvelope struct {
	Schema string `json:"schema"`
	Header struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
		AppID     string `json:"app_id"`
		TenantKey string `json:"tenant_key"`
		Token     string `json:"token"`
	} `json:"header"`
	// v1 老格式字段（长连接一般不下发，兼容解析避免误报非法）。
	Type  string          `json:"type"`
	UUID  string          `json:"uuid"`
	Event json.RawMessage `json:"event"`
}

type messageBody struct {
	MessageID   string    `json:"message_id"`
	ChatID      string    `json:"chat_id"`
	ChatType    string    `json:"chat_type"`
	MessageType string    `json:"message_type"`
	Content     string    `json:"content"`
	Mentions    []mention `json:"mentions"`
}

type eventBody struct {
	Sender struct {
		SenderID   openID `json:"sender_id"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Message messageBody `json:"message"`
}

// ParseEvent 解析事件帧 payload。事件名取不到即报错（调用方记脊柱后丢弃），
// 不做任何「猜一个」的兜底。
func ParseEvent(payload []byte) (Event, error) {
	var env eventEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return Event{}, fmt.Errorf("feishu: event json: %w", err)
	}
	ev := Event{
		EventID:   strings.TrimSpace(env.Header.EventID),
		EventType: strings.TrimSpace(env.Header.EventType),
		AppID:     strings.TrimSpace(env.Header.AppID),
		TenantKey: strings.TrimSpace(env.Header.TenantKey),
		Raw:       append(json.RawMessage(nil), payload...),
	}
	if ev.EventType == "" {
		ev.EventType = strings.TrimSpace(env.Type) // v1: {"type":"url_verification",...}
	}
	if ev.EventID == "" {
		ev.EventID = strings.TrimSpace(env.UUID)
	}
	if ev.EventType == "" {
		return Event{}, fmt.Errorf("feishu: event missing event_type")
	}
	if len(env.Event) == 0 {
		return ev, nil
	}
	var body eventBody
	// event 体解析失败不致命：保留事件名/身份缺省，管道会按 allowlist/身份规则处置。
	if err := json.Unmarshal(env.Event, &body); err != nil {
		return ev, nil
	}
	ev.Sender = Sender{
		UnionID:    strings.TrimSpace(body.Sender.SenderID.UnionID),
		UserID:     strings.TrimSpace(body.Sender.SenderID.UserID),
		OpenID:     strings.TrimSpace(body.Sender.SenderID.OpenID),
		SenderType: strings.TrimSpace(body.Sender.SenderType),
	}
	msg := Message{
		MessageID: strings.TrimSpace(body.Message.MessageID),
		ChatID:    strings.TrimSpace(body.Message.ChatID),
		ChatType:  strings.TrimSpace(body.Message.ChatType),
		Type:      strings.TrimSpace(body.Message.MessageType),
	}
	// 对端可控的工作量上限（评审 P1）：mentions 数量与文本长度先夹界再做
	// O(n×m) 的占位符替换；截断是有界降级，不是静默丢事件。
	if len(body.Message.Mentions) > maxMentions {
		body.Message.Mentions = body.Message.Mentions[:maxMentions]
	}
	for _, mt := range body.Message.Mentions {
		if id := strings.TrimSpace(mt.ID.OpenID); id != "" {
			msg.MentionOpenIDs = append(msg.MentionOpenIDs, id)
		}
		if strings.TrimSpace(mt.ID.UserID) == "" {
			msg.MentionsNonEmployee = true
		}
	}
	if msg.Type == "text" {
		msg.Text = extractText(body.Message.Content, body.Message.Mentions)
	}
	ev.Message = msg
	return ev, nil
}

// extractText 解析 text 消息 content（{"text":"..."}），并把 "@_user_N" 占位符
// 替换为可读的 "@name"。解析失败返回空串（不猜测原文）。
func extractText(content string, mentions []mention) string {
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(content), &c); err != nil {
		return ""
	}
	if r := []rune(c.Text); len(r) > maxTextRunes {
		c.Text = string(r[:maxTextRunes])
	}
	out := c.Text
	for _, m := range mentions {
		if m.Key == "" {
			continue
		}
		repl := "@人"
		if strings.TrimSpace(m.Name) != "" {
			repl = "@" + strings.TrimSpace(m.Name)
		}
		out = strings.ReplaceAll(out, m.Key, repl)
	}
	return strings.TrimSpace(out)
}
