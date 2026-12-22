-- 逆序删除（骨架级；真实项目用 expand/contract 分批）。
DROP TABLE IF EXISTS model_price, model_provider, secret, encryption_key;
DROP TABLE IF EXISTS notification, user_notify_pref, audit_checkpoint, chain_head, event;
DROP TABLE IF EXISTS run_usage, run_event, lease, run;
DROP TABLE IF EXISTS pr_ref, review_decision, trigger_outcome, comment;
DROP TABLE IF EXISTS blocker, sub_issue, issue_context, issue;
DROP TABLE IF EXISTS unit_reference, workspace_unit, runtime_secret, runtime;
DROP TABLE IF EXISTS agent_reach_policy, agent_skill_binding, skill, agent;
DROP TABLE IF EXISTS channel_binding, external_identity, pending_claim, external_event_dedup, integration;
DROP TABLE IF EXISTS repo_webhook, project_repo, repo, project_member, project;
DROP TABLE IF EXISTS issue_status, invitation, membership, credential, users, workspace;
