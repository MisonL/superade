package handler_test

// MISON-43：daemon WS pr.created 的协议面验收（原始帧，不经 daemon.Client——
// 要看清服务端在 ack/nack 里到底说什么）：
//   - 首达 ack 带回 pr_id/number/gate 接线；同 seq 重放回 Replayed=true；
//   - 帧里自报状态（"merged": true）严格解码直接 bad_payload——自报合并没有通道；
//   - 旧代次 epoch 上报被 fenced，脊柱留下 run.fenced_reject 痕迹（MISON-27 同款）；
//   - run 进 review 后晚到的新 PR 帧按 run_terminal 拒（晚到帧不翻动已定态记录）；
//   - REST 视图能读到 source=daemon 的来历。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/store/sqlc"
)

// m43Send 发一条带 payload 的上行帧。payload 传 any（可为 map，测未知字段）。
func m43Send(t *testing.T, ws *websocket.Conn, id string, payload any) {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.TypePRCreated, id, 0, payload)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	if err := ws.WriteJSON(env); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// m43WaitReply 读到 ref 匹配的 ack/nack。
func m43WaitReply(t *testing.T, ws *websocket.Conn, ref string) (protocol.Envelope, bool) {
	t.Helper()
	for {
		env := readRawFrame(t, ws, 10*time.Second, "等 pr.created 应答 "+ref)
		if env.Type != protocol.TypeAck && env.Type != protocol.TypeNack {
			continue
		}
		if env.Type == protocol.TypeAck {
			var a protocol.AckPayload
			if json.Unmarshal(env.Payload, &a) == nil && a.Ref == ref {
				return env, true
			}
			continue
		}
		var n protocol.NackPayload
		if json.Unmarshal(env.Payload, &n) == nil && n.Ref == ref {
			return env, false
		}
	}
}

// m43WorkingRun 铺一个被 agent token 的 runtime 持有的 working run（REST claim +
// 原始 WS 连接），返回 run id、租约与已握手的连接。
func m43WorkingRun(t *testing.T, f *fixture) (runID string, epoch int64, ws *websocket.Conn, wsID, user, agentTok, agentID string) {
	t.Helper()
	user, _, wsID = f.bootstrap("owner@m43.cn", "m43-prws")
	agentID = f.seedAgent(wsID, "Ada")
	agentTok = agentToken(t, f, user, wsID, agentID)
	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "daemon 上报 PR 协议面", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
	f.mustStatus(r, http.StatusCreated)
	runID = r.Data["id"].(string)
	if _, err := f.q.UpsertRuntime(context.Background(), sqlc.UpsertRuntimeParams{
		ID: "rt-m43", WorkspaceID: wsID, Name: "rt-m43", Capabilities: []byte(`{"slots":1}`),
	}); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", user, wsID, map[string]any{"runtime_id": "rt-m43"})
	f.mustStatus(r, http.StatusOK)
	lease, err := f.q.GetLease(context.Background(), runID)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	// preparing -> working 由 daemon 面推进：run.prepared 帧（服务端自动下发
	// run.start，我们不需要它，但连接必须走完 hello）。
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	ws = dialRawDaemon(t, f, wsURL, agentTok, wsID, "rt-m43")
	welcome := readRawFrame(t, ws, 10*time.Second, "等 welcome")
	if welcome.Type != protocol.TypeWelcome {
		t.Fatalf("首帧应是 welcome，实际 %s", welcome.Type)
	}
	prep, err := protocol.NewEnvelope(protocol.TypeRunPrepared, "m43-prep-1", 1,
		protocol.RunPreparedPayload{RunID: runID, LeaseEpoch: lease.Epoch})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(prep); err != nil {
		t.Fatal(err)
	}
	// 吃掉 prepared 的 ack 与随后下发的 run.start（本用例不关心 start 内容）。
	readRawFrame(t, ws, 10*time.Second, "等 prepared 应答")
	return runID, lease.Epoch, ws, wsID, user, agentTok, agentID
}

func TestMison43PRCreatedWSProtocol(t *testing.T) {
	f := newFixture(t)
	runID, epoch, ws, wsID, user, _, _ := m43WorkingRun(t, f)

	report := protocol.PRCreateMsg{
		RunID: runID, LeaseEpoch: epoch, Seq: 7,
		Provider: "gitlab", Repo: "g/p", Number: 7,
		URL:     "https://gitlab.example.com/g/p/-/merge_requests/7",
		HeadSHA: "aabbccddeeff0011", Title: "feat: x",
	}
	m43Send(t, ws, "pc-1", report)
	env, ok := m43WaitReply(t, ws, "pc-1")
	if !ok {
		var n protocol.NackPayload
		_ = json.Unmarshal(env.Payload, &n)
		t.Fatalf("首达应 ack，实际 nack %+v", n)
	}
	var ack protocol.AckPayload
	if err := json.Unmarshal(env.Payload, &ack); err != nil {
		t.Fatal(err)
	}
	var data protocol.PRCreatedAckData
	if err := json.Unmarshal(ack.Data, &data); err != nil {
		t.Fatalf("ack data: %v (%s)", err, ack.Data)
	}
	if data.PRID == "" || data.Number != 7 || data.Replayed {
		t.Fatalf("首达 ack 不符: %+v", data)
	}
	// vcs 未装配：分级 fail closed 成 unknown，接线 deferred（绝不当 standard 放过）。
	if data.GateClass != "unknown" || data.GateRequest != "deferred" {
		t.Fatalf("无 VCS 时应 unknown/deferred: %+v", data)
	}

	// 同 seq 重放：Replayed=true、同一行。
	m43Send(t, ws, "pc-2", report)
	env2, ok2 := m43WaitReply(t, ws, "pc-2")
	if !ok2 {
		var n protocol.NackPayload
		_ = json.Unmarshal(env2.Payload, &n)
		t.Fatalf("重放应 ack，实际 nack %+v", n)
	}
	var ack2 protocol.AckPayload
	_ = json.Unmarshal(env2.Payload, &ack2)
	var data2 protocol.PRCreatedAckData
	_ = json.Unmarshal(ack2.Data, &data2)
	if !data2.Replayed || data2.PRID != data.PRID {
		t.Fatalf("重放没有幂等回放: %+v", data2)
	}

	// 自报状态：帧里没有 merged 字段的位置——严格解码直接 bad_payload。
	raw := `{"run_id":"` + runID + `","lease_epoch":` + itoa(epoch) + `,"seq":8,` +
		`"url":"https://gitlab.example.com/g/p/-/merge_requests/7",` +
		`"head_sha":"aabbccddeeff0011","merged":true,"ci":"success"}`
	m43Send(t, ws, "pc-3", json.RawMessage(raw))
	env3, ok3 := m43WaitReply(t, ws, "pc-3")
	if ok3 {
		t.Fatal("带自报状态字段的帧必须被拒")
	}
	var n3 protocol.NackPayload
	_ = json.Unmarshal(env3.Payload, &n3)
	if n3.Code != "bad_payload" || !strings.Contains(n3.Message, "merged") {
		t.Fatalf("应 bad_payload 并点名未知字段，实际 %+v", n3)
	}

	// 旧代次：fenced + 脊柱痕迹。
	old := report
	old.Seq = 9
	old.LeaseEpoch = epoch - 1
	m43Send(t, ws, "pc-4", old)
	env4, ok4 := m43WaitReply(t, ws, "pc-4")
	if ok4 {
		t.Fatal("旧 epoch 必须被拒")
	}
	var n4 protocol.NackPayload
	_ = json.Unmarshal(env4.Payload, &n4)
	if n4.Code != "fenced" {
		t.Fatalf("应 fenced，实际 %+v", n4)
	}
	rejects := 0
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM event WHERE workspace_id=$1 AND run_id=$2 AND verb='run.fenced_reject'`,
			wsID, runID).Scan(&rejects); err != nil {
			t.Fatal(err)
		}
		if rejects > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rejects == 0 {
		t.Fatal("围栏拒绝必须留脊柱痕迹（回放可查）")
	}

	// REST 视图能看到来历与状态快照列。
	r := f.call("GET", "/api/v1/runs/"+runID+"/prs", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("应一条 PR，实际 %v", r.Data)
	}
	view := items[0].(map[string]any)
	if view["source"] != "daemon" || view["gate_class"] != "unknown" {
		t.Fatalf("PR 视图缺来历/分级字段: %v", view)
	}

	// 首条转录事件把 run 推进到 working（preparing 直接 done 是非法迁移）。
	evEnv, err := protocol.NewEnvelope(protocol.TypeRunEvent, "m43-ev-1", 2, protocol.RunEventMsg{
		RunID: runID, LeaseEpoch: epoch, Seq: 20, Kind: "assistant",
		Payload: json.RawMessage(`{"text":"改动完成"}`), At: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(evEnv); err != nil {
		t.Fatal(err)
	}
	if _, ok := m43WaitReply(t, ws, "m43-ev-1"); !ok {
		t.Fatal("run.event 应被受理")
	}
	// 进 review 后晚到的新 PR 帧：按 run_terminal 拒（不翻动已定态记录）。
	// ci_mode=none：done 带隔离测试证据即进 review。
	doneEnv, err := protocol.NewEnvelope(protocol.TypeRunDone, "m43-done-1", 3, protocol.RunDoneMsg{
		RunID: runID, LeaseEpoch: epoch, Seq: 21,
		Summary: "done", HeadSHA: "aabbccddeeff0011",
		TestCmd: "go test ./...", TestExit: 0, HasTest: true, LogHash: "sha256:l",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(doneEnv); err != nil {
		t.Fatal(err)
	}
	doneFrame, okd := m43WaitReply(t, ws, "m43-done-1")
	if !okd {
		var nd protocol.NackPayload
		_ = json.Unmarshal(doneFrame.Payload, &nd)
		t.Fatalf("ci_mode=none 的 done 应被受理: %+v", nd)
	}
	late := report
	late.Seq = 30
	late.Number = 88
	late.URL = "https://gitlab.example.com/g/p/-/merge_requests/88"
	m43Send(t, ws, "pc-5", late)
	env5, ok5 := m43WaitReply(t, ws, "pc-5")
	if ok5 {
		t.Fatal("review 后的晚到帧不该新登记 PR")
	}
	var n5 protocol.NackPayload
	_ = json.Unmarshal(env5.Payload, &n5)
	if n5.Code != "run_terminal" {
		t.Fatalf("应 run_terminal，实际 %+v", n5)
	}
}

func mustFramePayload(t *testing.T, ws *websocket.Conn) json.RawMessage {
	t.Helper()
	env := readRawFrame(t, ws, 10*time.Second, "读一帧")
	return env.Payload
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
