-- MISON-35（M3-E）飞书入站：群消息 -> issue 的幂等终防线。
-- 入站管道按 event_id 在 external_event_dedup 去重，但飞书长连接重连后可能以
-- 不同的 event_id 重推同一条消息（om_x）；以入站绑定的落库约定
-- thread_id = 飞书 message_id，用 (workspace, provider, chat_id, thread_id) 的
-- 部分唯一键保证"同消息重放不重复建 issue"可执行、可回滚（见 down）。
-- 出站（direction='out'，回推）归 M3-F，不受本索引约束。
CREATE UNIQUE INDEX channel_binding_in_msg_uq ON channel_binding
  (workspace_id, provider, chat_id, thread_id)
  WHERE direction = 'in' AND thread_id IS NOT NULL;
