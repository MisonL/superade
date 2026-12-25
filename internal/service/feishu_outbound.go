package service

// MISON-36（M3-F）飞书回推与出站投递：outbox 入队（业务事务内）+ 投递循环（事务外）。
//
// 与 MISON-17 站内通知共用同一组落点（run 进评审/打回/阻塞/合并、issue 状态变更、
// 预算告警），但通道判定互不牵连：
//   - 回推（target=chat）：对存在 channel_binding(direction='in') 的 issue 回原群/原话题。
//     入站把 issue 从群里建出来，群里就该看到它的下文（ADR-013「IM 即工作入口」闭环）；
//   - 私聊提醒（target=user）：按 user_notify_pref(channel='feishu') 显式开启、且
//     external_identity 有映射的收件人才投——默认关（新渠道必须 opt-in），无映射在
//     入队侧就静默回落站内（不落行、不报错）。
//
// 事务边界：入队与业务写同事务（通知写失败即整体回滚，不存在"状态变了却没人知道"的
// 静默中间态）；飞书外呼永远在事务外由 FeishuSender 循环执行——发送失败只退避重试、
// 留痕到 feishu_outbound.last_error，绝不回压主流程，也绝不吞掉（state/last_error/
// 日志/指标四处可见）。
//
// 防刷屏：入队带合并窗口（available_at = now()+窗口），投递侧把同 (目标, issue) 的
// 到点行并成一条消息。防自激：机器人自己发的消息在 M3-E 入站就终态丢弃
// （sender_is_bot），回推不会在群里滚出第二个 issue。
//
// 内容边界：消息只含需求编号/标题、事件中文文案与人工原因摘要（截断），不含密钥、
// token、连接串——tenant_access_token 只进请求头，app_secret 只进取 token 的 body。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/store/sqlc"
)

// feishuOutboundKindStatus 是仅参与回推（chat）的事件 kind，不在站内通知的
// NotifyKinds 里（user_notify_pref 的静音粒度只管通知管道，群回推是 issue 属性）。
const feishuOutboundKindStatus = "status"

// outboundSnippetMaxRunes 与站内 ref.reason 同口径：摘要进消息，不灌长文。
const outboundSnippetMaxRunes = 200

// defaultFeishuCoalesceWindow 是"同 issue 短时间多事件合并为一条"的默认窗口。
const defaultFeishuCoalesceWindow = 15 * time.Second

// ---- 入队侧（业务事务内调用；q 必须是 tx 绑定的 Queries） ----

// enqueueFeishuChatTx 给 issue 的每条入站群绑定各投一行回推。
// 无绑定的 issue（非 IM 建单）零行返回——"未绑定 issue 不受影响"由此钉死。
func (s *Service) enqueueFeishuChatTx(ctx context.Context, q *sqlc.Queries, wsID string,
	issueID string, issueNumber int64, issueTitle, runID, kind, snippet string,
) error {
	bindings, err := q.ListInboundChatBindings(ctx, sqlc.ListInboundChatBindingsParams{
		WorkspaceID: wsID, IssueID: issueID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return newError(httpStatusInternal, "feishu_list_bindings", err.Error())
	}
	window := int32(s.feishuCoalesce / time.Second)
	for _, b := range bindings {
		if _, err := q.InsertFeishuOutbound(ctx, sqlc.InsertFeishuOutboundParams{
			ID: ids.New(), WorkspaceID: wsID, TargetKind: "chat",
			IssueID: issueID, IssueNumber: issueNumber, IssueTitle: issueTitle,
			RunID: runID, ChatID: b.ChatID, ThreadID: derefStr(b.ThreadID),
			Kind: kind, Snippet: clipRunes(snippet, outboundSnippetMaxRunes),
			AvailableInSecs: window,
		}); err != nil {
			return newError(httpStatusInternal, "feishu_enqueue_chat", err.Error())
		}
	}
	return nil
}

// enqueueFeishuDMsTx 按 user_notify_pref(feishu) + external_identity 判定，
// 为开启且已映射的收件人各投一行私聊提醒。两处不满足都是静默跳过（回落站内）。
func (s *Service) enqueueFeishuDMsTx(ctx context.Context, q *sqlc.Queries, wsID string,
	userIDs []string, issueID string, issueNumber int64, issueTitle, runID, kind, snippet string,
) error {
	window := int32(s.feishuCoalesce / time.Second)
	for _, uid := range userIDs {
		kinds, err := q.ListEnabledFeishuKinds(ctx, sqlc.ListEnabledFeishuKindsParams{
			WorkspaceID: wsID, UserID: uid,
		})
		if err != nil {
			return newError(httpStatusInternal, "feishu_pref_lookup", err.Error())
		}
		if !feishuKindEnabled(kinds, kind) {
			continue
		}
		ext, gerr := q.GetFeishuExternalIDByUser(ctx, sqlc.GetFeishuExternalIDByUserParams{
			WorkspaceID: wsID, UserID: optStr(uid),
		})
		if errors.Is(gerr, pgx.ErrNoRows) {
			continue // 无映射：静默回落站内（偏好留着，绑定后自然恢复投递）
		}
		if gerr != nil {
			return newError(httpStatusInternal, "feishu_identity_lookup", gerr.Error())
		}
		if _, ok := feishu.ExternalIDReceiveType(ext); !ok {
			continue // 身份键判不出型（非 on_/ou_ 前缀）：宁缺毋滥，站内仍在
		}
		if _, err := q.InsertFeishuOutbound(ctx, sqlc.InsertFeishuOutboundParams{
			ID: ids.New(), WorkspaceID: wsID, TargetKind: "user",
			IssueID: issueID, IssueNumber: issueNumber, IssueTitle: issueTitle,
			RunID: runID, UserID: uid,
			Kind: kind, Snippet: clipRunes(snippet, outboundSnippetMaxRunes),
			AvailableInSecs: window,
		}); err != nil {
			return newError(httpStatusInternal, "feishu_enqueue_dm", err.Error())
		}
	}
	return nil
}

// feishuKindEnabled 判 kind 是否在飞书显式开启集合里（'*' 通配整渠道）。
func feishuKindEnabled(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind || k == domain.NotifyKindAll {
			return true
		}
	}
	return false
}

// ---- 渲染（纯函数，投递循环与单测共用） ----

// feishuRenderDeps 是渲染需要的旁证加载器（投递时点取最新事实）。
type feishuRenderDeps struct {
	// StatusLabel 把状态 key 翻成本 workspace 的中文名（取不到时原样回显）。
	StatusLabel func(key string) string
	// OpenQuestion 取该 issue 最新待确认问题摘要（runID 命中的优先；无则空串）。
	OpenQuestion func(issueID, runID string) string
}

// renderFeishuBatch 把同 (目标, issue) 的一批 outbox 行渲染成一条消息。
// 返回 msgType（text|interactive）与 content；msgType 空串表示无可渲染内容。
func renderFeishuBatch(rows []sqlc.FeishuOutbound, d feishuRenderDeps) (string, any) {
	lines := make([]string, 0, len(rows))
	needAttention := false
	var issueLabel string
	var standalones []string // 无 issue 归属的行（预算告警）独立成句
	for _, r := range rows {
		text := feishuEventText(r, d)
		if text == "" {
			continue
		}
		if r.Kind == domain.NotifyReview || r.Kind == domain.NotifyBlocked {
			needAttention = true
		}
		if r.IssueID == "" {
			standalones = append(standalones, text)
			continue
		}
		if issueLabel == "" {
			issueLabel = fmt.Sprintf("需求 #%d「%s」", r.IssueNumber, clipRunes(r.IssueTitle, 60))
		}
		lines = append(lines, "- "+text)
	}
	if len(lines) == 0 && len(standalones) == 0 {
		return "", nil
	}
	if issueLabel == "" {
		return "text", feishu.TextContent(strings.Join(standalones, "\n"))
	}
	header := issueLabel
	if len(lines) > 1 {
		header = fmt.Sprintf("%s（%d 条更新合并）", issueLabel, len(lines))
	}
	body := append(lines, standalones...)
	if needAttention {
		return "interactive", feishu.CardContent("SuperADE · 待你处理", append([]string{header}, body...))
	}
	return "text", feishu.TextContent(header + "\n" + strings.Join(body, "\n"))
}

// feishuEventText 是一条事件的中文文案（消息的行级素材）。
func feishuEventText(r sqlc.FeishuOutbound, d feishuRenderDeps) string {
	switch r.Kind {
	case domain.NotifyReview:
		return "进入待评审，等待人工拍板"
	case domain.NotifyRejected:
		if r.Snippet != "" {
			return "评审打回：" + r.Snippet + "（返工已开始）"
		}
		return "评审打回，返工已开始"
	case domain.NotifyMerged:
		return "已合并完成，本轮交付闭环"
	case domain.NotifyBlocked:
		if r.Snippet == "inquire_awaiting_human" {
			if q := d.OpenQuestion(r.IssueID, r.RunID); q != "" {
				return "运行阻塞，等待确认：「" + q + "」"
			}
			return "运行阻塞，等待人工确认（澄清问题见需求详情）"
		}
		return "运行阻塞：" + humanizeBlockReason(r.Snippet)
	case domain.NotifyBudgetWarn:
		return "预算预警：" + r.Snippet
	case domain.NotifyBudgetOver:
		return "预算超限：" + r.Snippet
	case feishuOutboundKindStatus:
		from, to, ok := strings.Cut(r.Snippet, "|")
		if !ok {
			return "状态已更新"
		}
		return fmt.Sprintf("状态变更：%s → %s", d.StatusLabel(from), d.StatusLabel(to))
	}
	return ""
}

// humanizeBlockReason 把阻塞原因码翻成人话；未知码原样透出（诚实优于猜错）。
func humanizeBlockReason(code string) string {
	switch code {
	case "":
		return "原因未记录"
	case "inquire_awaiting_human":
		return "等待人工确认"
	case "ci_red":
		return "流水线未通过（证据核验拒绝）"
	case "evidence_unverified", "ci_source_unavailable":
		return "证据缺失或未核验"
	default:
		return code
	}
}

// ---- 投递循环 ----

// 投递节奏与有界重试的边界参数。上限刻意保守：飞书侧故障或误配时，
// 消息最坏迟到数小时而非无限重试烧请求配额。
const (
	feishuSendMaxAttempts  = 5
	feishuSendBackoffBase  = 30 * time.Second
	feishuSendBackoffCap   = 2 * time.Hour
	feishuSendPollDefault  = 5 * time.Second
	feishuSendBatchDefault = int32(100)
	// feishuSendStaleGrace 是 inflight 崩溃恢复宽限：认领进程死在这之内不会
	// 被别的副本重复领取（宁可延迟，不可重发刷屏）。
	feishuSendStaleGrace = 10 * time.Minute
	feishuSendTimeout    = 15 * time.Second
)

// SenderOptions 是 FeishuSender 的装配参数；零值取安全默认。
type SenderOptions struct {
	PollInterval time.Duration
	BatchLimit   int32
	HTTP         *http.Client // 测试缝：注入假开放平台的客户端
}

// FeishuSender 把 feishu_outbound 里到点的行发出去（回推 + 私聊同一循环）。
// 随 server 进程启停（cmd/server），与长连接监督器同侧：出站凭据、事件都在服务端。
type FeishuSender struct {
	s      *Service
	poll   time.Duration
	batch  int32
	http   *http.Client
	logf   func(string, ...any)
	tokens map[string]*feishu.TokenCache // 每个 base_url 一份（内存态）
	// pumpHook 测试缝：每轮 PumpOnce 结束时回调（确定性驱动断言）。
	pumpHook func(int)
}

func NewFeishuSender(s *Service, o SenderOptions) *FeishuSender {
	poll := o.PollInterval
	if poll <= 0 {
		poll = feishuSendPollDefault
	}
	batch := o.BatchLimit
	if batch <= 0 {
		batch = feishuSendBatchDefault
	}
	lg := s.log
	if lg == nil {
		lg = log.Default()
	}
	return &FeishuSender{
		s: s, poll: poll, batch: batch, http: o.HTTP,
		logf:   func(format string, v ...any) { lg.Printf("feishu-sender "+format, v...) },
		tokens: map[string]*feishu.TokenCache{},
	}
}

// Run 随 ctx 收尾；每轮 PumpOnce，出错记日志继续下一轮（循环不该死在一次性故障上）。
func (x *FeishuSender) Run(ctx context.Context) {
	t := time.NewTicker(x.poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := x.PumpOnce(ctx); err != nil {
				x.logf("pump: %v", err)
			}
		}
	}
}

// PumpOnce 执行一轮认领+投递（导出给测试确定性驱动）。返回本轮结算的行数。
func (x *FeishuSender) PumpOnce(ctx context.Context) (int, error) {
	q := x.s.q()
	if _, err := q.ReclaimStaleFeishuOutbound(ctx, int32(feishuSendStaleGrace/time.Second)); err != nil {
		return 0, newError(httpStatusInternal, "feishu_reclaim_stale", err.Error())
	}
	x.observeQueue(ctx)

	creds, err := x.s.ActiveFeishuIntegrations(ctx)
	if err != nil {
		return 0, err
	}
	byWS := make(map[string]feishu.IntegrationCreds, len(creds))
	for _, c := range creds {
		byWS[c.WorkspaceID] = c
	}
	settled := 0
	for wsID, cred := range byWS {
		rows, err := q.ClaimFeishuOutboundBatch(ctx, sqlc.ClaimFeishuOutboundBatchParams{
			WorkspaceID: wsID, BatchLimit: x.batch,
		})
		if err != nil {
			x.logf("claim ws=%s: %v", wsID, err)
			continue
		}
		if len(rows) == 0 {
			continue
		}
		settled += x.deliver(ctx, cred, rows)
	}
	if x.pumpHook != nil {
		x.pumpHook(settled)
	}
	return settled, nil
}

// deliver 把一批（同一 workspace）认领到的行按 (目标, issue) 分组渲染并发送。
func (x *FeishuSender) deliver(ctx context.Context, cred feishu.IntegrationCreds, rows []sqlc.FeishuOutbound) int {
	groups := map[string][]sqlc.FeishuOutbound{}
	var order []string
	for _, r := range rows {
		var key string
		if r.TargetKind == "chat" {
			key = "c:" + r.ChatID + "|" + r.ThreadID + "|" + r.IssueID
		} else {
			key = "u:" + r.UserID + "|" + r.IssueID
		}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], r)
	}
	api := feishu.API{BaseURL: cred.BaseURL, HTTP: x.http}
	tokens := x.tokenCache(cred.BaseURL)
	deps := x.renderDeps(ctx, cred.WorkspaceID)
	settled := 0
	for _, key := range order {
		settled += x.sendBatch(ctx, api, tokens, cred, groups[key], deps)
	}
	return settled
}

// tokenCache 每个 base_url 一份（部署级通常一个域名；内存态，绝不落盘）。
func (x *FeishuSender) tokenCache(baseURL string) *feishu.TokenCache {
	if c, ok := x.tokens[baseURL]; ok {
		return c
	}
	c := feishu.NewTokenCache(feishu.API{BaseURL: baseURL, HTTP: x.http})
	x.tokens[baseURL] = c
	return c
}

// renderDeps 单轮缓存：状态名与待确认问题按 workspace 维度取，取不到不缓存失败。
func (x *FeishuSender) renderDeps(ctx context.Context, wsID string) feishuRenderDeps {
	q := x.s.q()
	labels := map[string]string{}
	return feishuRenderDeps{
		StatusLabel: func(key string) string {
			if v, ok := labels[key]; ok {
				return v
			}
			st, err := q.GetIssueStatus(ctx, sqlc.GetIssueStatusParams{WorkspaceID: wsID, Key: key})
			if err != nil {
				return key
			}
			labels[key] = st.Name
			return st.Name
		},
		OpenQuestion: func(issueID, runID string) string {
			if issueID == "" {
				return ""
			}
			ic, err := q.GetIssueContext(ctx, sqlc.GetIssueContextParams{
				WorkspaceID: wsID, IssueID: issueID,
			})
			if err != nil {
				return ""
			}
			var st IssueContextState
			if json.Unmarshal(ic.State, &st) != nil {
				return ""
			}
			any, forRun := "", ""
			for _, qu := range st.OpenQuestions { // 顺序即时间序，取最后命中
				if qu.Status != "open" || qu.Question == "" {
					continue
				}
				if any == "" {
					any = qu.Question
				}
				if runID != "" && qu.RunID == runID {
					forRun = qu.Question
				}
			}
			if forRun != "" {
				return clipRunes(forRun, 160)
			}
			return clipRunes(any, 160)
		},
	}
}

func (x *FeishuSender) sendBatch(ctx context.Context, api feishu.API, tokens *feishu.TokenCache,
	cred feishu.IntegrationCreds, rows []sqlc.FeishuOutbound, deps feishuRenderDeps,
) int {
	rowIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		rowIDs = append(rowIDs, r.ID)
	}
	msgType, content := renderFeishuBatch(rows, deps)
	if msgType == "" {
		// 全是未知 kind 的防御分支：不发不烧重试，直接留痕。
		if _, err := x.s.q().SuppressFeishuOutbound(ctx, sqlc.SuppressFeishuOutboundParams{
			Ids: rowIDs, LastError: optStr("nothing_to_render"),
		}); err != nil {
			x.logf("suppress rows=%d: %v", len(rowIDs), err)
		}
		x.observe(rows, "suppressed")
		return len(rows)
	}
	sctx, cancel := context.WithTimeout(ctx, feishuSendTimeout)
	defer cancel()
	tokenKey := cred.ID + ":" + cred.AppID
	token, terr := tokens.Token(sctx, tokenKey, cred.AppID, cred.AppSecret)
	if terr != nil {
		return x.deferBatch(sctx, rowIDs, rows, "token_fail", terr)
	}
	serr := x.dispatch(sctx, api, token, rows[0], msgType, content)
	if serr != nil {
		var apiErr *feishu.APIError
		if errors.As(serr, &apiErr) && isFeishuTokenError(apiErr.Code) {
			tokens.Invalidate(tokenKey) // token 被吊销/过期：作废缓存，下轮重取再发
		}
		return x.deferBatch(sctx, rowIDs, rows, classifySendErr(serr), serr)
	}
	if _, err := x.s.q().MarkFeishuOutboundSent(ctx, rowIDs); err != nil {
		// 状态没写成：行留在 inflight，由 stale 宽限回收重发（飞书侧最坏重复一次，
		// 群消息重复优于静默丢事件）。
		x.logf("mark sent rows=%d: %v", len(rowIDs), err)
		return 0
	}
	x.observe(rows, "sent")
	return len(rows)
}

// dispatch 执行一次外呼：chat 目标优先回原话题（业务失败降级发群），user 目标按
// 投递时点的最新身份键私聊发；入队后有映射被解绑走 suppressed 终局。
func (x *FeishuSender) dispatch(ctx context.Context, api feishu.API, token string,
	head sqlc.FeishuOutbound, msgType string, content any,
) error {
	if head.TargetKind == "chat" {
		if head.ThreadID != "" {
			_, err := api.Reply(ctx, token, head.ThreadID, msgType, content)
			if err == nil {
				return nil
			}
			var apiErr *feishu.APIError
			if !errors.As(err, &apiErr) {
				return err // 网络类失败：整批退避（降级发群同链路，大概率同败，不双写）
			}
			// 原消息被删/撤回等业务失败：降级发群，再失败按降级结果退避。
			_, ferr := api.Send(ctx, token, feishu.ReceiveChatID, head.ChatID, msgType, content)
			return ferr
		}
		_, err := api.Send(ctx, token, feishu.ReceiveChatID, head.ChatID, msgType, content)
		return err
	}
	q := x.s.q()
	ext, err := q.GetFeishuExternalIDByUser(ctx, sqlc.GetFeishuExternalIDByUserParams{
		WorkspaceID: head.WorkspaceID, UserID: optStr(head.UserID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errFeishuIdentityGone // 入队后有映射被解绑：终局，不再重试
	}
	if err != nil {
		return err
	}
	rt, ok := feishu.ExternalIDReceiveType(ext)
	if !ok {
		return errFeishuIdentityGone
	}
	_, err = api.Send(ctx, token, rt, ext, msgType, content)
	return err
}

// errFeishuIdentityGone 是投递时点身份已失效的哨兵（走 suppressed 而非退避）。
var errFeishuIdentityGone = errors.New("feishu identity unbound")

func (x *FeishuSender) deferBatch(ctx context.Context, rowIDs []string, rows []sqlc.FeishuOutbound,
	reason string, err error,
) int {
	if errors.Is(err, errFeishuIdentityGone) {
		if _, serr := x.s.q().SuppressFeishuOutbound(ctx, sqlc.SuppressFeishuOutboundParams{
			Ids: rowIDs, LastError: optStr(reason),
		}); serr != nil {
			x.logf("suppress (identity gone) rows=%d: %v", len(rowIDs), serr)
		}
		x.observe(rows, "suppressed")
		return len(rows)
	}
	backoff := feishuSendBackoff(int(rows[0].Attempts))
	if _, derr := x.s.q().DeferFeishuOutbound(ctx, sqlc.DeferFeishuOutboundParams{
		Ids: rowIDs, MaxAttempts: feishuSendMaxAttempts,
		BackoffSecs: int32(backoff / time.Second),
		LastError:   optStr(truncateRunes(reason+": "+err.Error(), 160)),
	}); derr != nil {
		// 连"记失败"都写不进（库坏了）：行留在 inflight，stale 宽限后自然重试。
		x.logf("defer rows=%d: %v", len(rowIDs), derr)
		return 0
	}
	x.observe(rows, "error")
	return len(rows)
}

// feishuSendBackoff 是 30s 起指数退避、封顶 2h 的有界重试节奏。
func feishuSendBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return feishuSendBackoffBase
	}
	d := feishuSendBackoffBase
	for i := 1; i < attempts && d < feishuSendBackoffCap; i++ {
		d *= 2
	}
	return min(d, feishuSendBackoffCap)
}

// classifySendErr 把外呼错误归到有界枚举（指标标签绝不容纳远端原文）。
func classifySendErr(err error) string {
	var apiErr *feishu.APIError
	if errors.As(err, &apiErr) {
		return "api_biz"
	}
	return "net_fail"
}

// isFeishuTokenError 识别开放平台的鉴权类业务码（token 无效/过期），
// 命中即作废 token 缓存。码表来自公开文档 authen 系列。
func isFeishuTokenError(code int) bool {
	switch code {
	case 99991661, 99991663, 99991664, 99991665, 99991668:
		return true
	}
	return false
}

func (x *FeishuSender) observe(rows []sqlc.FeishuOutbound, result string) {
	for _, r := range rows {
		x.s.metrics.ObserveFeishuOutbound(r.TargetKind, result)
	}
}

func (x *FeishuSender) observeQueue(ctx context.Context) {
	counts := map[string]float64{"pending": 0, "inflight": 0, "failed": 0}
	rows, err := x.s.q().CountFeishuOutboundByState(ctx)
	if err != nil {
		x.logf("queue gauge: %v", err)
		return
	}
	for _, r := range rows {
		counts[r.State] = float64(r.N)
	}
	for state, n := range counts {
		x.s.metrics.SetFeishuOutboundQueue(state, n)
	}
}

// ---- 集成页：发送测试消息（管理员验证出站通路） ----

// SendFeishuTestMessage 给调用者本人的飞书身份发一条固定文案测试消息（同步外呼，
// 30s 总预算）。绝不经 outbox——测试语义要当场给出成败，而不是"稍后可能收到"。
func (s *Service) SendFeishuTestMessage(ctx context.Context, sub authz.Subject) (map[string]any, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbIntegrationManage, "integration", ""); err != nil {
		return nil, err
	}
	row, gerr := s.q().GetIntegrationByWorkspace(ctx, sqlc.GetIntegrationByWorkspaceParams{
		WorkspaceID: wsID, Provider: "feishu",
	})
	if errors.Is(gerr, pgx.ErrNoRows) {
		return nil, errNotFound("integration", "feishu")
	}
	if gerr != nil {
		return nil, newError(httpStatusInternal, "get_integration", gerr.Error())
	}
	if row.Status != "active" {
		return nil, errInvalid("integration_inactive", "集成未激活（先完成连通性自检）")
	}
	cfg, cerr := parseFeishuConfig(row.Config)
	if cerr != nil || cfg.AppID == "" || row.SecretRef == nil || *row.SecretRef == "" || s.secrets == nil {
		return nil, errInvalid("integration_unconfigured", "app_id/app_secret 尚未配置完整")
	}
	ext, ierr := s.q().GetFeishuExternalIDByUser(ctx, sqlc.GetFeishuExternalIDByUserParams{
		WorkspaceID: wsID, UserID: optStr(sub.ActorID),
	})
	if errors.Is(ierr, pgx.ErrNoRows) {
		return nil, errInvalid("feishu_identity_unbound", "你还未绑定飞书身份（到认领队列认领后再试）")
	}
	if ierr != nil {
		return nil, newError(httpStatusInternal, "feishu_identity_lookup", ierr.Error())
	}
	rt, ok := feishu.ExternalIDReceiveType(ext)
	if !ok {
		return nil, errInvalid("feishu_identity_invalid", "飞书身份键无法判型（需 union_id/open_id）")
	}
	secret, oerr := s.secrets.Open(ctx, s.q(), *row.SecretRef)
	if oerr != nil {
		return nil, newError(httpStatusInternal, "open_integration_secret", "集成密钥不可解出")
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	api := feishu.API{BaseURL: s.feishuAPIBase()}
	token, terr := api.TenantToken(vctx, cfg.AppID, string(secret))
	if terr != nil {
		return nil, newError(http.StatusUnprocessableEntity, "feishu_send_failed",
			"取 tenant_access_token 失败（见 details.reason）").
			withDetails("reason", feishuFailureText(terr))
	}
	msgID, serr := api.Send(vctx, token, rt, ext, "text",
		feishu.TextContent("【SuperADE】出站测试消息：飞书发送通道已接通。"))
	if serr != nil {
		return nil, newError(http.StatusUnprocessableEntity, "feishu_send_failed",
			"发送失败（见 details.reason）").
			withDetails("reason", feishuFailureText(serr))
	}
	if aerr := s.writeAuditTxStyle(vctx, wsID, sub, "integration.test_message",
		"integration", row.ID, map[string]any{"message_id": msgID}); aerr != nil {
		return nil, aerr
	}
	return map[string]any{"ok": true, "message_id": msgID}, nil
}

// ChannelsStatus 是通知设置页的渠道可用性视图（"映射可用性可见"）：
// inapp 恒可用；feishu 看本空间集成激活态 + 本人映射；email 本期未接通（诚实报）。
func (s *Service) ChannelsStatus(ctx context.Context, sub authz.Subject) ([]map[string]any, error) {
	wsID, err := s.requireInboxScope(sub)
	if err != nil {
		return nil, err
	}
	feishuConnected := false
	if it, gerr := s.q().GetIntegrationByWorkspace(ctx, sqlc.GetIntegrationByWorkspaceParams{
		WorkspaceID: wsID, Provider: "feishu",
	}); gerr == nil {
		feishuConnected = it.Status == "active"
	} else if !errors.Is(gerr, pgx.ErrNoRows) {
		return nil, newError(httpStatusInternal, "feishu_channel_lookup", gerr.Error())
	}
	mapped := false
	if _, gerr := s.q().GetFeishuExternalIDByUser(ctx, sqlc.GetFeishuExternalIDByUserParams{
		WorkspaceID: wsID, UserID: optStr(sub.ActorID),
	}); gerr == nil {
		mapped = true
	} else if !errors.Is(gerr, pgx.ErrNoRows) {
		return nil, newError(httpStatusInternal, "feishu_identity_lookup", gerr.Error())
	}
	return []map[string]any{
		{"channel": "inapp", "connected": true, "mapped": true},
		{"channel": "feishu", "connected": feishuConnected, "mapped": mapped},
		{"channel": "email", "connected": false, "mapped": false},
	}, nil
}
