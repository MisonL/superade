package domain

import (
	"reflect"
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
		{"常规业务代码不误伤", []string{"internal/handler/issue.go", "web/app/dashboard/page.tsx"}, nil},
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
		{"混合大 PR", []string{"internal/handler/issue.go", "migrations/0002_x.up.sql"}, []string{CategoryMigrationDDL}},
		// 返修 P1-1：真实门实现面不吃目录前缀，按文件名/路径形态点名。
		{"认证中间件", []string{"internal/handler/middleware.go"}, []string{CategoryAuthzTenancy}},
		{"合并门与 run 编排", []string{"internal/service/pr.go", "internal/service/run.go"}, []string{CategoryStateMachineGate}},
		{"门回归用例改名旧路径也算（rename 场景由 service 传两侧路径）",
			[]string{"internal/handler/cleaned.go"}, nil},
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
	// 目录本身就是"明确清单"：五个类别必须都在表里，少一类即口径漂移。
	want := map[string]bool{
		CategoryAuthzTenancy: false, CategoryMigrationDDL: false,
		CategoryStateMachineGate: false, CategoryInboundVerify: false, CategoryRelease: false,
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
