-- MISON-36（M3-F）飞书回推：出站投递态（发送状态 + 有界重试/退避字段）。
-- 事件在业务事务内落 outbox 行（与状态写、审计同事务，杜绝"状态变了但没人被通知"
-- 的静默中间态）；飞书外呼由 server 进程内的投递循环在事务外执行——失败按
-- attempts/available_at 退避重试，到达上限置 failed 留痕，绝不回压业务事务。
-- target_kind：chat=回推到 issue 的原群/原话题（channel_binding direction=in 的
-- 落点），user=按 user_notify_pref(channel=feishu) 启用的个人提醒（收件人经
-- external_identity 映射，无映射在入队侧即静默回落站内，不落行）。
-- 合并窗口：入队时 available_at = now()+窗口，同 (目标, issue) 的到点行由投递
-- 循环并成一条消息，防同 issue 连续事件刷屏。
-- 留痕：sent/failed/suppressed 行保留（last_error 记末次失败短文本），不做自动清理。
CREATE TABLE feishu_outbound (
  id            TEXT PRIMARY KEY,
  workspace_id  TEXT NOT NULL REFERENCES workspace(id),
  target_kind   TEXT NOT NULL CHECK (target_kind IN ('chat','user')),
  issue_id      TEXT NOT NULL DEFAULT '',
  issue_number  BIGINT NOT NULL DEFAULT 0,
  issue_title   TEXT NOT NULL DEFAULT '',
  run_id        TEXT NOT NULL DEFAULT '',
  user_id       TEXT NOT NULL DEFAULT '',
  chat_id       TEXT NOT NULL DEFAULT '',
  thread_id     TEXT NOT NULL DEFAULT '',
  kind          TEXT NOT NULL CHECK (kind IN
                  ('review','rejected','blocked','merged','budget_warn','budget_over','status')),
  snippet       TEXT NOT NULL DEFAULT '',
  state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN
                  ('pending','inflight','sent','failed','suppressed')),
  attempts      INTEGER NOT NULL DEFAULT 0,
  available_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_error    TEXT,
  sent_at       TIMESTAMPTZ,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 投递循环的到点扫描：只看在途态行，按 available_at 先来先服务。
CREATE INDEX feishu_outbound_due_idx ON feishu_outbound (available_at, id)
  WHERE state IN ('pending','inflight');
-- 排障/对账用的 workspace 维度索引（终态行不在部分索引里，靠这条兜住）。
CREATE INDEX feishu_outbound_ws_idx ON feishu_outbound (workspace_id, created_at DESC);
