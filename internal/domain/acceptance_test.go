package domain

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// MISON-39（ADR-019）：关键路径判定目录必须逐类可测——每类给命中与不命中样本，
// 且验证"任一命中即 critical""多命中去重升序"的口径。
func TestGateCategoriesCatalog(t *testing.T) {
	tests := []struct {
		name  string
		paths []string
		want  []string
	}{
		// MISON-48 起 internal/handler/issue.go（issue.source 服务端收口）是指名信任根，
		// 不能再当"常规"样本——常规示例换成不含任何模式的 dashboard.go。
		{"常规业务代码不误伤", []string{"internal/handler/dashboard.go", "web/app/dashboard/page.tsx"}, nil},
		{"治理写面文件算关键路径（MISON-48）", []string{"internal/handler/issue.go"}, []string{CategoryAuthzTenancy}},
		{"authz 矩阵", []string{"internal/authz/gate.go"}, []string{CategoryAuthzTenancy, CategoryStateMachineGate}},
		{"tenancy 作用域", []string{"internal/tenancy/scope.go"}, []string{CategoryAuthzTenancy}},
		{"身份与密钥", []string{"internal/identity/jwt.go", "internal/keystore/keys.go"}, []string{CategoryAuthzTenancy}},
		{"迁移 DDL", []string{"migrations/0017_x.up.sql"}, []string{CategoryMigrationDDL}},
		{"run 状态机", []string{"internal/domain/runstatemachine.go"}, []string{CategoryStateMachineGate}},
		{"验收门自身", []string{"internal/service/acceptance.go"}, []string{CategoryStateMachineGate}},
		{"入站验签", []string{"internal/service/inbound.go"}, []string{CategoryInboundVerify}},
		{"webhook 配置", []string{"internal/vcs/gitee_webhook.go"}, []string{CategoryInboundVerify}},
		{"发版流程", []string{"docs/release-process.md"}, []string{CategoryRelease}},
		{"release workflow", []string{".github/workflows/release.yml"}, []string{CategoryRelease}},
		{"大小写归一", []string{"internal/VCS/GitLab_Webhook.go"}, []string{CategoryInboundVerify}},
		{"多命中去重", []string{"internal/authz/authz.go", "internal/tenancy/x.go"}, []string{CategoryAuthzTenancy}},
		{"混合大 PR", []string{"internal/handler/dashboard.go", "migrations/0002_x.up.sql"}, []string{CategoryMigrationDDL}},
		// 返修 P1-1：真实门实现面不吃目录前缀，按文件名/路径形态点名。
		{"认证中间件", []string{"internal/handler/middleware.go"}, []string{CategoryAuthzTenancy}},
		{"合并门与 run 编排", []string{"internal/service/pr.go", "internal/service/run.go"}, []string{CategoryStateMachineGate}},
		{"门回归用例改名旧路径也算（rename 场景由 service 传两侧路径）",
			[]string{"internal/handler/cleaned.go"}, nil},
		// MISON-52（Verifier 分级口径盲区）：纯 go.mod/go.sum 的版本跳变不进任何目录模式，
		// pgx 5.13.0（带 4 条未修公告、1 条 high）就是这样以 standard 合入的（MISON-42 #6
		// → 返工出 MISON-53）。清单变更一律 critical；口径是本类按文件收紧前的超集，理由见
		// acceptance.go 目录注释。
		{"关键依赖清单变更", []string{"go.mod", "go.sum"}, []string{CategoryCriticalDependency}},
		{"单独 go.sum 也命中", []string{"go.sum"}, []string{CategoryCriticalDependency}},
		// 用例路径用根目录 package-lock.json：web/package-lock.json 在 MISON-50 的
		// 前端树豁免合入后同样判 nil，但成因会从「无模式命中」漂成「命中 web/ 豁免」，
		// 本用例要钉的是前者（MISON-52 Verifier P3-4 登记）。
		{"npm 清单不在本口径内（后续评估，见 MISON-52）", []string{"package-lock.json"}, nil},
		// MISON-50 P3-2：前端代码树是巧合命名不是信任根落点，逐类补反向用例。
		{"P3-2 反向·authz_tenancy", []string{"web/pages/auth/login.tsx", "web/app/settings/identity/page.tsx"}, nil},
		{"P3-2 反向·migration_ddl", []string{"web/app/data/schema.sql"}, nil},
		{"P3-2 反向·statemachine_gate",
			[]string{"web/app/dashboard/gateway/page.tsx", "web/components/verdict-badge.tsx", "web/lib/acceptance.spec.ts"}, nil},
		{"P3-2 反向·inbound_verify", []string{"web/lib/useCallback.ts", "web/hooks/webhook.ts"}, nil},
		{"P3-2 反向·release", []string{"web/components/changelog.tsx", "web/pages/release-notes.tsx"}, nil},
		{"P3-2 反向·desktop 树", []string{"desktop/pages/auth/login.tsx", "desktop/ui/gate_view.tsx"}, nil},
		{"P3-2 混合 PR 不因前端豁免漏放",
			[]string{"web/pages/auth/login.tsx", "internal/authz/gate.go"},
			[]string{CategoryAuthzTenancy, CategoryStateMachineGate}},
		{"P3-2 豁免只按仓库根前缀，服务端同名照旧宁误严",
			[]string{"internal/gateway/proxy.go"}, []string{CategoryStateMachineGate}},
		{"P3-2 发版载体不在前端树下仍命中",
			[]string{".github/workflows/release.yml", "docs/release-process.md"}, []string{CategoryRelease}},
		// MISON-50 P3-2 × MISON-52 接缝：豁免只让路给关键词类别，依赖清单按文件名
		// 在任何树下都算 critical（desktop/ 是 Go 原生客户端，见 acceptance.go）。
		{"P3-2 关键依赖清单不让位前端树豁免",
			[]string{"desktop/go.mod", "web/go.sum"}, []string{CategoryCriticalDependency}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GateCategories(tt.paths)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("GateCategories(%v) = %v, want %v", tt.paths, got, tt.want)
			}
		})
	}
}

func TestClassGateFromPaths(t *testing.T) {
	if class, cats := ClassGateFromPaths([]string{"internal/service/dashboard.go"}); class != GateClassStandard || len(cats) != 0 {
		t.Fatalf("standard path got %s/%v", class, cats)
	}
	if class, _ := ClassGateFromPaths([]string{"migrations/0018_x.up.sql"}); class != GateClassCritical {
		t.Fatalf("migration path got class %s, want critical", class)
	}
	// 空清单不是 standard 的证据；调用方应显式落 unknown（service 侧口径）。
	if class, _ := ClassGateFromPaths(nil); class != GateClassStandard {
		t.Fatalf("empty paths got %s", class)
	}
}

func TestCatalogIsEnumerable(t *testing.T) {
	// 目录本身就是"明确清单"：六个类别必须都在表里，少一类即口径漂移
	// （critical_dependency 为 MISON-52 增补的第六类）。
	want := map[string]bool{
		CategoryAuthzTenancy: false, CategoryMigrationDDL: false,
		CategoryStateMachineGate: false, CategoryInboundVerify: false, CategoryRelease: false,
		CategoryCriticalDependency: false,
	}
	for _, r := range CriticalPathCatalog {
		if _, ok := want[r.Category]; !ok {
			t.Fatalf("catalog has unknown category %q", r.Category)
		}
		if len(r.Patterns) == 0 {
			t.Fatalf("category %q has no patterns", r.Category)
		}
		want[r.Category] = true
	}
	for c, seen := range want {
		if !seen {
			t.Fatalf("catalog missing critical-path category %q", c)
		}
	}
}

func TestGateVerdictAndFindingValidation(t *testing.T) {
	for _, v := range []string{GateVerdictMergeable, GateVerdictMergeAfterFixes, GateVerdictNotMergeable} {
		if !ValidGateVerdict(v) {
			t.Fatalf("verdict %q should be valid", v)
		}
	}
	if ValidGateVerdict("approved") || ValidGateVerdict("") {
		t.Fatal("unknown verdict strings must stay invalid")
	}
	if !BlocksMerge(GateFindingP0) || !BlocksMerge(GateFindingP1) {
		t.Fatal("P0/P1 must block merge (ADR-019 decision 5)")
	}
	if BlocksMerge(GateFindingP2) || BlocksMerge(GateFindingP3) || BlocksMerge(GateFindingNone) {
		t.Fatal("P2/P3/none must not block merge")
	}
	if !ValidGateFinding(GateFindingNone) || ValidGateFinding("P4") || ValidGateFinding("blocker") {
		t.Fatal("finding enum drifted")
	}
}

func TestContainsCategory(t *testing.T) {
	cats := []string{CategoryMigrationDDL, CategoryRelease}
	if !ContainsCategory(cats, CategoryRelease) || ContainsCategory(cats, CategoryAuthzTenancy) {
		t.Fatal("ContainsCategory wrong")
	}
}

// Verifier 二轮 P2-B：信任根的实现面不止 authz 包。`gate.trust_config` 的授权判定
// 散落在 service/handler 的点名文件里，这些文件单独变更必须判 critical，否则
// 「新挂一条 agent 可写 agent.harness / project.verifier_agent_id 的路由」能被判
// standard 自合并，ADR-019 决策 2 的异构第二路就此由实现方自己签发。
func TestCatalogCoversNamedTrustRootFiles(t *testing.T) {
	paths := []string{
		"internal/service/config.go",    // 带 harness 建 agent / harness 更新的授权
		"internal/service/workspace.go", // project.verifier_agent_id 重绑授权
		"internal/handler/preview.go",   // PATCH /agents/{id} 的 guard 挂载
		"internal/handler/resources.go", // 项目更新入参里的 verifier_agent_id
		"internal/handler/routes.go",    // 路由表：新的无 guard 入口从这里进来
		"internal/handler/daemonws.go",  // daemon 上报 harness 能力与下发口径
		"/service/issue_context.go",     // gate 来源标签的服务端专用收口
		// MISON-46：第二路评审者的输入面（绑定写面与 steer 主体判定）。
		"internal/service/skills.go",          // skill.bind_manage 判定 + 已绑定正文收紧
		"internal/handler/register_skills.go", // PUT /agents/{id}/skills 的 guard 挂载
		"internal/service/comment.go",         // live_note 注入的主体边界
		"internal/service/preview.go",         // 预览与写路径的同口径镜像
		"internal/domain/trigger.go",          // SteerActorAllowed 判定本身
		"internal/service/daemonio_steer.go",  // 注入投递的归属与降级
		// MISON-48：治理写面 agent 可达收口（project.visibility_manage /
		// workspace.config_manage / run.dispatch 的挂载与判定，跨项目移动升级判定）。
		"internal/service/issue.go",  // 跨项目移动的 gate.trust_config 升级判定
		"internal/handler/domain.go", // workspace 写侧与 POST /runs 的 guard 挂载
		"internal/handler/issue.go",  // issue.source 不再从请求体收
	}
	for _, p := range paths {
		class, cats := ClassGateFromPaths([]string{p})
		if class != GateClassCritical {
			t.Fatalf("%s 必须判 critical（got %s %v）", p, class, cats)
		}
		if !ContainsCategory(cats, CategoryAuthzTenancy) {
			t.Fatalf("%s 应归入 authz/tenancy 类别，got %v", p, cats)
		}
	}
}

// 同一批路径的守门用例：源码里凡是引用信任根符号（`authz.VerbGate*`、MISON-46 的
// `authz.VerbSkillBind` 与 `domain.SteerActorAllowed`）的非测试文件，都必须被目录认成
// critical。以后新增信任根站点而没进目录，这条测试立刻变红，而不是静默落在
// 目录外——这是 P2-B 唯一能自我维持的修法（点名清单本身会被绕过）。
//
// 已知边界（MISON-50 P3-3，按现状接受）：守卫防的是「顺手漏登记」，不是蓄意规避。
// 实测别名导入绕不过——符号字面量仍留在文件文本里，注入未登记站点时本用例立刻变红；
// 能绕的是刻意间接化：在已覆盖文件里 `const v = authz.VerbGateVerdict`，再到未覆盖
// 站点用 v 调用——第二个文件不含任何标记字面量，grep 看不见。要防蓄意间接化得改成
// 扫 `authoriz(e|s)?\.authorize(` 调用点并逐点核动词常量，成本明显更高，暂不做：
// 蓄意规避改变体本身必须落在点名的信任根文件里（目录已覆盖），服务端分级判定、
// MISON-45 只读受信源与人终审才是防蓄意的防线，本 grep 不是信任根。日后确有需求
// 再按上述调用点扫描升级守卫。
func TestCatalogCoversTrustRoots(t *testing.T) {
	// MISON-48：治理写面的三个新动词进标记词表——以后哪个文件引用它们而没被目录
	// 认成 critical，这条测试立刻变红。（integration.manage 一族还差 feishu 挂载点
	// 入目录才能加进标记，口径缺口随 MISON-50 的守卫盲区一并跟进。）
	trustRootMarkers := []string{"VerbGate", "VerbSkillBind", "SteerActorAllowed",
		"VerbProjectVisibility", "VerbWorkspaceConfig", "VerbRunDispatch"}
	refsTrustRoot := func(text string) bool {
		for _, m := range trustRootMarkers {
			if strings.Contains(text, m) {
				return true
			}
		}
		return false
	}
	root := filepath.Join("..", "..")
	var checked, missed []string
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" || d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		blob, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if !refsTrustRoot(string(blob)) {
			return nil
		}
		rel, perr := filepath.Rel(root, path)
		if perr != nil {
			return perr
		}
		rel = filepath.ToSlash(rel)
		checked = append(checked, rel)
		if class, _ := ClassGateFromPaths([]string{rel}); class != GateClassCritical {
			missed = append(missed, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	// 至少要有几个真实站点，否则说明这段 grep 什么都没扫到（守卫本身失效）。
	if len(checked) < 4 {
		t.Fatalf("只扫到 %d 个信任根引用文件，守卫用例没起作用: %v", len(checked), checked)
	}
	if len(missed) > 0 {
		t.Fatalf("以下信任根文件未被 CriticalPathCatalog 认成 critical，需补进目录: %v", missed)
	}
}
