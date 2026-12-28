-- MISON-49：attempt 归属权威化（回放与度量的时间戳不再跨时钟源比较）。
-- 现状是三个写入时钟混在一条比较链上：事件脊柱 event.ts 用 app 侧 time.Now()
-- （internal/audit/store.go），run_event.created_at 与 review_decision.decided_at
-- 用库侧 DEFAULT now()，run.review_requested_at 用注入的服务时钟 s.now()。
-- app 与 DB 不同机（容器/VM 部署、macOS+Docker）时偏差可达数百毫秒到秒级：
-- 打回决策的 decided_at 一旦越过同事务里刚落的 attempt 边界（host 时钟），
-- RunReplay 的 attemptOf 时间分桶就把 review_rejected 记进下一轮
-- （mison27:211 稳定红），反向偏差则把新一轮转录落回上一轮（a1=0，mison27:205），
-- 评审等待还会因 decided_at < review_requested_at 被判"不可信"静默丢样（mison19:403）。
-- 修法是写侧定号而不是读侧二次推断：本事务已锁 run 行的调用方把当时的
-- run.attempt 原样盖到事件行上，回放直接按列归属。
-- expand-only：两表各加一列 attempt，存量行取 0（发版前无真实多轮历史数据；
-- 迁移前的多轮 run 在回放里显示为"全部归第一轮"，可见而非冒充精确）。
ALTER TABLE run_event ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE review_decision ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
