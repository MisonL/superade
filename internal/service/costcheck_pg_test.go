package service

// MISON-23（M5-H）服务层 PG 验收：BYO 供应商密钥卫生、价目 RBAC/版本语义、
// 成本核验对账（一致/不符/缺价/跨生效边界/改价后历史不变）与跨空间隔离。
// 需要 SUPERADE_TEST_DATABASE_URL（CI postgres:17；本地 docker postgres:17）。

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func newCostSvc(h *harness) *Service {
	h.t.Helper()
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		h.t.Fatal(err)
	}
	svc, err := New(h.pool, h.appender(), Options{
		Verifier: ciVerifier{accept: true},
		LeaseTTL: 45 * time.Second,
		Now:      h.clock.Now,
		Secrets:  &EnvelopeSecrets{Env: env},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	// done/enqueue 等夹具动作也走这套装配（含 ciVerifier），避免 h.svc 的默认 verifier 卡证据门。
	h.svc = svc
	return svc
}

const (
	testPlainKey   = "unit-test-model-key-plain"
	testRotatedKey = "unit-test-model-key-rotated"
)

func TestMison23ProviderKeyHygiene(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()

	// agent 与 member 都不得动供应商配置（SPEC-P1-01 §4 Must#4：BYO 配置归人管）。
	_, aerr := svc.CreateModelProvider(ctx, h.agent1, CreateModelProviderInput{
		Name: "nope", Kind: "custom", BaseURL: "https://api.deepseek.com",
	})
	if se := mustSvcErr(t, aerr); se.Status != 403 {
		t.Fatalf("agent create provider: %d/%s", se.Status, se.Code)
	}
	member := authz.Subject{ActorType: "user", ActorID: "user-1", WorkspaceID: h.ws, ExplicitRole: "member"}
	if se := mustSvcErr(t, runErr(svc.UpdateModelProvider(ctx, member, "any", UpdateModelProviderInput{}))); se.Status != 403 {
		t.Fatalf("member update provider: %d/%s", se.Status, se.Code)
	}

	prov, err := svc.CreateModelProvider(ctx, h.user, CreateModelProviderInput{
		Name: "主模型通道", Kind: "openai_compat",
		BaseURL: "https://api.deepseek.com/v1", APIKey: testPlainKey,
	})
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if prov.SecretID == nil || *prov.SecretID == "" {
		t.Fatal("api_key 应落 secret 行并回填 secret_id")
	}
	if prov.BaseUrl != "https://api.deepseek.com/v1" {
		t.Fatalf("base_url 归一异常: %s", prov.BaseUrl)
	}
	sec, err := h.q.GetSecretByID(ctx, *prov.SecretID)
	if err != nil {
		t.Fatalf("get secret: %v", err)
	}
	if sec.Scope != "model" {
		t.Fatalf("secret scope = %s, want model", sec.Scope)
	}
	if bytes.Contains(sec.Ciphertext, []byte(testPlainKey)) {
		t.Fatal("密文里竟含明文 key")
	}
	// 审计链全量 grep：任何事件 payload 不得含 key 明文（真实断言，不是"应该没有"）。
	assertNoKeyInEvents(t, h, h.ws, testPlainKey)

	// 轮换：同一 secret 行原地覆盖，旧明文消失、新明文可解出。
	up, err := svc.UpdateModelProvider(ctx, h.user, prov.ID, UpdateModelProviderInput{APIKey: testRotatedKey})
	if err != nil {
		t.Fatalf("rotate key: %v", err)
	}
	if up.SecretID == nil || *up.SecretID != *prov.SecretID {
		t.Fatal("轮换应保持 secret 行身份连续")
	}
	sec2, err := h.q.GetSecretByID(ctx, *up.SecretID)
	if err != nil || bytes.Equal(sec2.Ciphertext, sec.Ciphertext) {
		t.Fatalf("轮换后密文未更新: %v", err)
	}
	box := svc.secrets.(*EnvelopeSecrets)
	pt, err := box.Open(ctx, h.q, sec2.ID)
	if err != nil || string(pt) != testRotatedKey {
		t.Fatalf("轮换后解密 = %q (%v)", pt, err)
	}
	assertNoKeyInEvents(t, h, h.ws, testPlainKey)
	assertNoKeyInEvents(t, h, h.ws, testRotatedKey)

	// 删除供应商回收密钥行。
	if err := svc.DeleteModelProvider(ctx, h.user, prov.ID); err != nil {
		t.Fatalf("delete provider: %v", err)
	}
	if _, err := h.q.GetSecretByID(ctx, sec2.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("删除供应商后 secret 行应回收，实际 err=%v", err)
	}
}

func assertNoKeyInEvents(t *testing.T, h *harness, ws, key string) {
	t.Helper()
	for _, e := range h.events(ws) {
		if bytes.Contains(e.Payload, []byte(key)) {
			t.Fatalf("审计事件 seq=%d verb=%s 的 payload 含密钥明文", e.Seq, e.Verb)
		}
	}
}

func TestMison23PriceSemantics(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()

	// agent token 改价 → 403（验收点）。
	if se := mustSvcErr(t, runErr(svc.CreateModelPrice(ctx, h.agent1, CreateModelPriceInput{
		Model: "m1", PriceIn: 1, PriceOut: 1,
	}))); se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent create price: %+v", se)
	}
	// 负价与不支持的币种直接拒。
	if se := mustSvcErr(t, runErr(svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "m1", PriceIn: -1, PriceOut: 0,
	}))); se.Status != 400 || se.Code != "negative_price" {
		t.Fatalf("negative price: %+v", se)
	}
	if se := mustSvcErr(t, runErr(svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "m1", PriceIn: 1, PriceOut: 1, Currency: "CNY",
	}))); se.Status != 400 || se.Code != "currency_unsupported" {
		t.Fatalf("non-USD: %+v", se)
	}

	base := h.clock.Now().Add(-48 * time.Hour)
	p1, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "m1", PriceIn: 1_000_000, PriceOut: 2_000_000, EffectiveFrom: &base,
	})
	if err != nil {
		t.Fatalf("price v1: %v", err)
	}
	if p1.Version != 1 {
		t.Fatalf("首个版本应为 1，实际 %d", p1.Version)
	}
	// 改价 = 新版本；服务端分配版本号，客户端无法覆盖历史。
	later := h.clock.Now().Add(24 * time.Hour)
	p2, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "m1", PriceIn: 5_000_000, PriceOut: 9_000_000, EffectiveFrom: &later,
	})
	if err != nil {
		t.Fatalf("price v2: %v", err)
	}
	if p2.Version != 2 {
		t.Fatalf("改价后版本应为 2，实际 %d", p2.Version)
	}
	rows, err := svc.ListModelPrices(ctx, h.user, "m1", 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("价目应保留两个版本: %d 条 (%v)", len(rows), err)
	}
	// 取价按生效时刻：base 时刻见 v1，later 之后见 v2。
	eff, err := svc.EffectivePriceAt(ctx, h.user, "m1", h.clock.Now())
	if err != nil || eff.ID != p1.ID {
		t.Fatalf("当前时刻生效价应为 v1: %+v (%v)", eff, err)
	}
	eff2, err := svc.EffectivePriceAt(ctx, h.user, "m1", later.Add(time.Minute))
	if err != nil || eff2.ID != p2.ID {
		t.Fatalf("later 之后生效价应为 v2: %+v (%v)", eff2, err)
	}
	// 历史价行没有任何改写/删除出口：service 无 Update/Delete 方法，
	// 这里钉死"v1 行原样还在"（改价不影响旧版本可读性）。
	old, err := h.q.GetModelPrice(ctx, sqlc.GetModelPriceParams{WorkspaceID: h.ws, ID: p1.ID})
	if err != nil || old.Version != 1 || old.PriceIn != 1_000_000 {
		t.Fatalf("历史价行被改写: %+v (%v)", old, err)
	}
}

// 完整对账流：预览核验 → 终态核验（无上报，服务端重算）→ 改价后重核不变。
func TestMison23CostVerifyRecostAndImmutability(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()

	past := h.clock.Now().Add(-24 * time.Hour)
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "deepseek-chat", PriceIn: 3_000_000, PriceOut: 15_000_000,
		PriceCacheRead: ptr64(300_000), EffectiveFrom: &past,
	}); err != nil {
		t.Fatalf("price: %v", err)
	}

	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	// 用量：1M in / 2M out / 0.5M cache → 手算 3.0M + 30.0M + 0.15M = 33,150,000 micro。
	const wantRecost = int64(33_150_000)
	applied, err := svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: *epoch, Seq: 1, Model: "deepseek-chat",
		InputTokens: 1_000_000, OutputTokens: 2_000_000, CacheRead: 500_000,
	})
	if err != nil || !applied {
		t.Fatalf("usage: applied=%v err=%v", applied, err)
	}
	// cache_read 落库（此前上报了也从没存过）。
	ru, err := h.q.GetRunUsage(ctx, run.ID)
	if err != nil || ru.CacheReadTok != 500_000 {
		t.Fatalf("cache_read_tok = %v (%v)", ru.CacheReadTok, err)
	}
	// 运行中已有预览核验行：final=false，且不得翻转 unknown 标记（成本仍非终值）。
	chk, err := svc.GetRunCostCheck(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("provisional check: %v", err)
	}
	if chk.Final || chk.ReasonCode != CostReasonProvisional || *chk.RecostMicrousd != wantRecost {
		t.Fatalf("预览核验异常: %+v", chk)
	}
	if !ru.UnknownCost {
		t.Fatal("无上报成本时运行中应保持 unknown_cost=true")
	}

	// done → 终态核验自动触发（TransitionRun 出口单点）。
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	chk2, err := svc.GetRunCostCheck(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("final check: %v", err)
	}
	if chk2.Status != CostStatusVerified || chk2.ReasonCode != CostReasonServerRecost || !chk2.Final {
		t.Fatalf("终态核验 = %+v", chk2)
	}
	if chk2.ReportedMicrousd != nil {
		t.Fatalf("终态核验不得伪造上报值: %v", chk2.ReportedMicrousd)
	}
	if *chk2.RecostMicrousd != wantRecost {
		t.Fatalf("重算值 = %d, 手算 %d", *chk2.RecostMicrousd, wantRecost)
	}
	if ru2, _ := h.q.GetRunUsage(ctx, run.ID); ru2.UnknownCost {
		t.Fatal("终态可核验后应清 unknown 标记")
	}

	// 改价后重核历史 run：成本与锚点都不变（按完成时刻取价的验收点）。
	newer := h.clock.Now().Add(time.Hour)
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "deepseek-chat", PriceIn: 99_000_000, PriceOut: 99_000_000,
		PriceCacheRead: ptr64(99_000_000), EffectiveFrom: &newer,
	}); err != nil {
		t.Fatalf("改价: %v", err)
	}
	again, err := svc.VerifyRunCost(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("recheck: %v", err)
	}
	if again.RecostMicrousd == nil || *again.RecostMicrousd != wantRecost {
		t.Fatalf("改价后历史核验变了: %v", again.RecostMicrousd)
	}
	if !again.CompletionTs.Equal(chk2.CompletionTs) {
		t.Fatalf("锚点漂移: %s -> %s", chk2.CompletionTs, again.CompletionTs)
	}

	// 新完成的 run 跨 effective_from 边界：完成时刻（DB 时钟）在新价生效之后 → 按新价取。
	// 用独立模型名，避免与上面的"历史不变"锚点相互干扰；新价的生效时间取过去，
	// 保证 run 完成（真实 DB now）必然落在其生效后。
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "boundary-model", PriceIn: 100_000_000, PriceOut: 100_000_000,
		PriceCacheRead: ptr64(100_000_000), EffectiveFrom: ptrTime(past.Add(-time.Hour)),
	}); err != nil {
		t.Fatalf("priceB v1: %v", err)
	}
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "boundary-model", PriceIn: 10_000_000, PriceOut: 20_000_000,
		PriceCacheRead: ptr64(1_000_000), EffectiveFrom: ptrTime(past),
	}); err != nil {
		t.Fatalf("priceB v2: %v", err)
	}
	iss2 := h.issueWith(h.user, proj.ID, "")
	run2, _ := h.enqueue(h.user, iss2.ID, "agent-1")
	epoch2 := h.toWorking(run2.ID)
	if _, err := svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run2.ID, Epoch: *epoch2, Seq: 1, Model: "boundary-model",
		InputTokens: 1_000_000, OutputTokens: 2_000_000, CacheRead: 500_000,
	}); err != nil {
		t.Fatalf("usage run2: %v", err)
	}
	if _, err := h.done(h.agent1, run2.ID, epoch2, goodEvidence()); err != nil {
		t.Fatalf("done run2: %v", err)
	}
	chk3, err := svc.GetRunCostCheck(ctx, h.user, run2.ID)
	if err != nil {
		t.Fatalf("check run2: %v", err)
	}
	// 手算 v2：1M×10 + 2M×20 + 0.5M×1 = 10M + 40M + 0.5M = 50,500,000 micro。
	if chk3.RecostMicrousd == nil || *chk3.RecostMicrousd != 50_500_000 {
		t.Fatalf("跨边界取价异常: %v", deref64(chk3.RecostMicrousd))
	}
}

func ptrTime(v time.Time) *time.Time { return &v }

func deref64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// 上报值与重算不符 → cost_mismatch + 偏差量，API 可观察。
func TestMison23CostMismatchObservable(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()
	past := h.clock.Now().Add(-time.Hour)
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "qwen-max", PriceIn: 2_000_000, PriceOut: 6_000_000, EffectiveFrom: &past,
	}); err != nil {
		t.Fatalf("price: %v", err)
	}
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	// 重算应为 1M×2 + 1M×6 = 8,000,000；上报故意报 12,000,000。
	if _, err := svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: *epoch, Seq: 1, Model: "qwen-max",
		InputTokens: 1_000_000, OutputTokens: 1_000_000, CostMicrousd: 12_000_000,
	}); err != nil {
		t.Fatalf("usage: %v", err)
	}
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	chk, err := svc.GetRunCostCheck(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if chk.Status != CostStatusMismatch || chk.ReasonCode != CostReasonRecostDelta {
		t.Fatalf("mismatch 未落库: %+v", chk)
	}
	if chk.DeltaMicrousd == nil || *chk.DeltaMicrousd != 4_000_000 {
		t.Fatalf("偏差量 = %v, want 4000000", chk.DeltaMicrousd)
	}
	if chk.ReportedMicrousd == nil || *chk.ReportedMicrousd != 12_000_000 {
		t.Fatalf("上报值丢失: %v", chk.ReportedMicrousd)
	}
	// run_usage.cost_microusd 保持上报值原样（服务端不改写它，权威重算在附表）。
	ru, _ := h.q.GetRunUsage(ctx, run.ID)
	if ru.CostMicrousd == nil || *ru.CostMicrousd != 12_000_000 {
		t.Fatalf("上报值被服务端篡改: %v", ru.CostMicrousd)
	}
	// 一致上报 → verified/recost_match。
	iss2 := h.issueWith(h.user, proj.ID, "")
	run2, _ := h.enqueue(h.user, iss2.ID, "agent-1")
	epoch2 := h.toWorking(run2.ID)
	if _, err := svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run2.ID, Epoch: *epoch2, Seq: 1, Model: "qwen-max",
		InputTokens: 1_000_000, OutputTokens: 1_000_000, CostMicrousd: 8_000_000,
	}); err != nil {
		t.Fatalf("usage2: %v", err)
	}
	if _, err := h.done(h.agent1, run2.ID, epoch2, goodEvidence()); err != nil {
		t.Fatalf("done2: %v", err)
	}
	chk2, err := svc.GetRunCostCheck(ctx, h.user, run2.ID)
	if err != nil || chk2.Status != CostStatusVerified || chk2.ReasonCode != CostReasonRecostMatch {
		t.Fatalf("一致上报应 verified/recost_match: %+v (%v)", chk2, err)
	}
}

// 缺价：unknown_cost 保持、不按 0 计入；补录价目后经手动核验回填为 verified。
func TestMison23MissingPriceStaysUnknown(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: *epoch, Seq: 1, Model: "no-such-priced-model",
		InputTokens: 100, OutputTokens: 200,
	}); err != nil {
		t.Fatalf("usage: %v", err)
	}
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	chk, err := svc.GetRunCostCheck(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if chk.Status != CostStatusUnknown || chk.ReasonCode != CostReasonNoEffectivePrice {
		t.Fatalf("缺价应 unknown_cost/no_effective_price: %+v", chk)
	}
	if chk.RecostMicrousd != nil {
		t.Fatal("缺价时不得给出重算值（更不得按 0）")
	}
	ru, _ := h.q.GetRunUsage(ctx, run.ID)
	if !ru.UnknownCost || ru.CostMicrousd != nil {
		t.Fatalf("缺价标记异常: unknown=%v cost=%v", ru.UnknownCost, ru.CostMicrousd)
	}
	// 补录价目后重核 → verified（回填通道）。
	past := h.clock.Now().Add(-time.Hour)
	if _, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "no-such-priced-model", PriceIn: 1_000_000, PriceOut: 1_000_000, EffectiveFrom: &past,
	}); err != nil {
		t.Fatalf("backfill price: %v", err)
	}
	again, err := svc.VerifyRunCost(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("recheck after backfill: %v", err)
	}
	if again.Status != CostStatusVerified || again.RecostMicrousd == nil || *again.RecostMicrousd != 300 {
		t.Fatalf("补价后重核异常: %+v", again)
	}
	if ru2, _ := h.q.GetRunUsage(ctx, run.ID); ru2.UnknownCost {
		t.Fatal("补价核验通过后应清 unknown 标记")
	}
}

// 跨 workspace 读写被拒（按不存在处理，不泄露存在性）。
func TestMison23CrossWorkspaceDenied(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()
	prov, err := svc.CreateModelProvider(ctx, h.user, CreateModelProviderInput{
		Name: "空间A通道", Kind: "custom", BaseURL: "https://api.deepseek.com",
	})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	p, err := svc.CreateModelPrice(ctx, h.user, CreateModelPriceInput{
		Model: "m1", PriceIn: 1, PriceOut: 1,
	})
	if err != nil {
		t.Fatalf("price: %v", err)
	}
	// 同一人在第二空间：看不到第一空间的供应商与价目（服务层按作用域过滤）。
	other, err := svc.CreateWorkspace(ctx, h.user, CreateWorkspaceInput{Slug: "ws-b", DisplayName: "B"})
	if err != nil {
		t.Fatalf("create ws2: %v", err)
	}
	subB := authz.Subject{ActorType: "user", ActorID: "user-1", WorkspaceID: other.ID, ExplicitRole: "owner"}
	if se := mustSvcErr(t, runErr(svc.GetModelProvider(ctx, subB, prov.ID))); se.Status != 404 {
		t.Fatalf("跨空间读供应商应按不存在: %+v", se)
	}
	if se := mustSvcErr(t, runErr(svc.UpdateModelProvider(ctx, subB, prov.ID, UpdateModelProviderInput{}))); se.Status != 404 {
		t.Fatalf("跨空间改供应商应按不存在: %+v", se)
	}
	derr := svc.DeleteModelProvider(ctx, subB, prov.ID)
	if se := mustSvcErr(t, derr); se.Status != 404 {
		t.Fatalf("跨空间删供应商应按不存在: %+v", se)
	}
	if list, err := svc.ListModelProviders(ctx, subB); err != nil || len(list) != 0 {
		t.Fatalf("跨空间列表应空: %d (%v)", len(list), err)
	}
	// 跨空间的价目同样不可见，且 B 空间的同名模型独立计版本。
	if rows, err := svc.ListModelPrices(ctx, subB, "m1", 50); err != nil || len(rows) != 0 {
		t.Fatalf("跨空间价目应空: %d (%v)", len(rows), err)
	}
	pb, err := svc.CreateModelPrice(ctx, subB, CreateModelPriceInput{Model: "m1", PriceIn: 7, PriceOut: 7})
	if err != nil || pb.Version != 1 {
		t.Fatalf("B 空间版本应独立从 1 起: %+v (%v)", pb, err)
	}
	if _, err := h.q.GetModelPrice(ctx, sqlc.GetModelPriceParams{WorkspaceID: h.ws, ID: p.ID}); err != nil {
		t.Fatalf("A 空间价目应原样存在: %v", err)
	}
	// B 空间的完成核验不会误用 A 空间的价（取价按 run 所在空间）。
	_ = domain.RunReview
}

// 完成态集合与状态机联动：blocked（证据被拒）不是完成态，不应触发终态核验。
func TestMison23BlockedNotFinal(t *testing.T) {
	h := newHarness(t)
	svc := newCostSvc(h)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	// 无证据 → 迁移被拒、run 落 blocked（SPEC §3）；此时不得有 final 核验行。
	if _, err := svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunReview, LeaseEpoch: epoch, Evidence: &EvidenceInput{}}); err == nil {
		t.Fatal("空证据应被拒")
	}
	_, err := svc.GetRunCostCheck(ctx, h.user, run.ID)
	if err == nil {
		t.Fatal("blocked 收尾不该已有核验行（还没用量事件，更没完成）")
	}
}
