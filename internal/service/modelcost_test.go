package service

// MISON-23 纯逻辑单测（不依赖 PG）：base_url SSRF/allowlist 判定与成本重算口径。

import (
	"testing"

	"github.com/superade/superade/internal/store/sqlc"
)

func TestValidateProviderBaseURL(t *testing.T) {
	allow := []string{"api.deepseek.com", "dashscope.aliyuncs.com", "example.internal"}
	cases := []struct {
		name, in, wantOK, wantReason string
	}{
		{"https 正常", "https://api.deepseek.com", "https://api.deepseek.com", ""},
		{"带路径归一（去尾斜杠）", "https://dashscope.aliyuncs.com/compatible-mode/v1/", "https://dashscope.aliyuncs.com/compatible-mode/v1", ""},
		{"子域命中 allowlist", "https://eu.api.deepseek.com", "https://eu.api.deepseek.com", ""},
		{"大小写与尾点归一", "https://API.DeepSeek.COM.", "https://api.deepseek.com", ""},
		// https 强制：BYO key 不允许走明文信道。
		{"http 拒绝", "http://api.deepseek.com", "", "scheme_not_https"},
		// 内网/元数据地址（SSRF 拒绝面）。
		{"IPv4 回环", "https://127.0.0.1:8443", "", "internal_address_rejected"},
		{"IPv4 私有段", "https://10.0.0.8", "", "internal_address_rejected"},
		{"链路本地元数据", "https://169.254.169.254/latest/meta-data", "", "internal_address_rejected"},
		{"IPv6 回环", "https://[::1]", "", "internal_address_rejected"},
		{"IPv6 ULA", "https://[fd00::10]", "", "internal_address_rejected"},
		{"localhost 名字", "https://localhost", "", "internal_name_rejected"},
		{"内网名尾缀", "https://llm.internal", "", "internal_name_rejected"},
		{"单标签域名（非 FQDN）", "https://intranet", "", "host_not_qualified"},
		// allowlist 收口：加白了内网名也不放行 IP 字面量（纵深两层）。
		{"加白内网名+IP 仍拒", "https://192.168.1.9", "", "internal_address_rejected"},
		{"未加白的公网域名", "https://evil.example.com/v1", "", "host_not_allowlisted"},
		{"加白的自托管内网名", "https://example.internal:8443/v1", "https://example.internal:8443/v1", ""},
		// 凭据与目标篡改面。
		{"userinfo 注入", "https://user:pass@api.deepseek.com", "", "userinfo_forbidden"},
		{"query 携带目标", "https://api.deepseek.com?x=1", "", "query_fragment_forbidden"},
		{"fragment", "https://api.deepseek.com#a", "", "query_fragment_forbidden"},
		{"空", "   ", "", "base_url_empty"},
		{"非 URL", "not a url", "", "base_url_unparsable"},
		{"无 host", "https://", "", "base_url_unparsable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := ValidateProviderBaseURL(c.in, allow)
			if c.wantReason == "" {
				if reason != "" || got != c.wantOK {
					t.Fatalf("ValidateProviderBaseURL(%q) = (%q, %q), want (%q, ok)", c.in, got, reason, c.wantOK)
				}
				return
			}
			if got != "" || reason != c.wantReason {
				t.Fatalf("ValidateProviderBaseURL(%q) = (%q, %q), want reject %q", c.in, got, reason, c.wantReason)
			}
		})
	}
}

func ptr64(v int64) *int64 { return &v }

func TestRecostRunUsage(t *testing.T) {
	// 单位口径：微美元/每 1M token。逐项 floor 后求和。
	base := sqlc.ModelPrice{Currency: "USD", PriceIn: 3_000_000, PriceOut: 15_000_000, PriceCacheRead: ptr64(300_000)}
	cases := []struct {
		name           string
		in, out, cache int64
		price          sqlc.ModelPrice
		want           int64
		wantReason     string
	}{
		{"整倍数直算", 1_000_000, 2_000_000, 500_000, base, 3_000_000 + 30_000_000 + 150_000, ""},
		{"逐项 floor", 123, 456, 0,
			sqlc.ModelPrice{Currency: "USD", PriceIn: 3_000_000, PriceOut: 15_000_000},
			369 + 6840, ""}, // floor(123×3e6/1e6)=369 + floor(456×15e6/1e6)=6840
		{"零用量零成本", 0, 0, 0, base, 0, ""},
		{"有缓存量但无缓存价 → 不假设免费", 100, 100, 10,
			sqlc.ModelPrice{Currency: "USD", PriceIn: 1_000_000, PriceOut: 1_000_000}, 0, CostReasonCachePriceMissing},
		{"缓存价为 0 视为计费口径 0", 1_000_000, 0, 1_000_000,
			sqlc.ModelPrice{Currency: "USD", PriceIn: 1_000_000, PriceOut: 0, PriceCacheRead: ptr64(0)}, 1_000_000, ""},
		{"非 USD 拒绝核验（聚合是 microusd 口径）", 1, 1, 0,
			sqlc.ModelPrice{Currency: "CNY", PriceIn: 1, PriceOut: 1}, 0, CostReasonNonUSDCurrency},
		{"负价防绕过", 1, 1, 0, sqlc.ModelPrice{Currency: "USD", PriceIn: -1, PriceOut: 0}, 0, CostReasonRecostOverflow},
		// 2^50 tok × 2^50 micro / 1e6 ≈ 1.27e24，远超 int64（9.2e18）——必须报溢出而不是截断成负数。
		{"天文数字不溢出成负数", 1 << 50, 1 << 50, 1 << 50,
			sqlc.ModelPrice{Currency: "USD", PriceIn: 1 << 50, PriceOut: 1 << 50, PriceCacheRead: ptr64(1 << 50)},
			0, CostReasonRecostOverflow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason, ok := recostRunUsage(c.in, c.out, c.cache, c.price)
			if c.wantReason == "" {
				if !ok || got != c.want {
					t.Fatalf("recost(%d,%d,%d) = (%d, %q, %v), want (%d, ok)", c.in, c.out, c.cache, got, reason, ok, c.want)
				}
				return
			}
			if ok || reason != c.wantReason {
				t.Fatalf("recost 应失败为 %s，实际 (%d, %q, %v)", c.wantReason, got, reason, ok)
			}
		})
	}
}

// 钉死逐项 floor 的边界：合成分先除会多算 1 micro。
func TestRecostPerTermFloor(t *testing.T) {
	p := sqlc.ModelPrice{Currency: "USD", PriceIn: 1, PriceOut: 1} // 1 micro / 1M tok
	// in=999999, out=999999 → 逐项 floor = 0+0；若求和后再除会 floor(1999998/1e6)=1。
	got, _, ok := recostRunUsage(999_999, 999_999, 0, p)
	if !ok || got != 0 {
		t.Fatalf("逐项 floor 口径破了：%d ok=%v", got, ok)
	}
}

func TestCostCompleteStates(t *testing.T) {
	for _, st := range []string{"review", "merged", "cancelled", "failed"} {
		if !costCompleteStates(st) {
			t.Fatalf("%s 应按完成态取价", st)
		}
	}
	for _, st := range []string{"queued", "claimed", "preparing", "working", "blocked", "interrupted", "deferred", "cancelling", "orphaned"} {
		if costCompleteStates(st) {
			t.Fatalf("%s 不应是完成态", st)
		}
	}
}
