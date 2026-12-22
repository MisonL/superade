# SuperADE

面向超级个人用户与国内企业团队的 AI 数字员工研发协作环境。纯开源、AGPL-3.0、无商业化。
后端 / daemon / CLI 全部使用 Go；Web 端 TypeScript + React + Next；桌面端 MyGo；移动端后置。

## 状态
Phase 1（M1）脚手架。本仓库当前为可编译的骨架：核心领域模型、授权入口、事件脊柱（HMAC 审计链）、
Harness 适配接口、内嵌数据库迁移与迁移执行器。

## 构建与测试
    make build   # 编译 server / daemon / cli
    make test    # 单元测试（审计链哈希链 + run 状态机）
    make vet

## 设计文档
架构决策记录（ADR）与 Phase 1 实施规格见 Multica 工作区文档库：
- SPEC-P1-01 需求 PRD / SPEC-P1-02 数据模型 / SPEC-P1-03 接口·状态机·适配器 / SPEC-P1-04 决策锁定+建表 DDL+后端骨架
- ADR-001..018

## 许可
AGPL-3.0。详见 LICENSE。
