package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestGetFallsBackToDev(t *testing.T) {
	// 裸构建（go test ./...）没有注入任何值，必须明确报 dev 而不是空串或假版本号。
	Version, Commit, Date = "", "", ""
	info := Get()
	if info.Version != DevVersion {
		t.Fatalf("Version = %q, want %q", info.Version, DevVersion)
	}
	if info.Platform != runtime.GOOS+"/"+runtime.GOARCH {
		t.Fatalf("Platform = %q", info.Platform)
	}
	if !strings.Contains(info.String(), DevVersion) {
		t.Fatalf("String = %q", info.String())
	}
}

func TestGetWithLdflags(t *testing.T) {
	defer func() { Version, Commit, Date = "", "", "" }()
	Version, Commit, Date = "0.2.1", "a1b2c3d", "2026-12-23T00:00:00Z"
	info := Get()
	if info.Tag() != "v0.2.1" {
		t.Fatalf("Tag = %s, want v0.2.1", info.Tag())
	}
	for _, want := range []string{"superade v0.2.1", "commit=a1b2c3d", "built=2026-12-23T00:00:00Z"} {
		if !strings.Contains(info.String(), want) {
			t.Fatalf("String %q 缺少 %q", info.String(), want)
		}
	}
}

func TestTagNormalizesLeadingV(t *testing.T) {
	Version = "v1.0.0-rc.1"
	defer func() { Version = "" }()
	if got := Get().Tag(); got != "v1.0.0-rc.1" {
		t.Fatalf("Tag = %s", got)
	}
}

func TestUserAgentShape(t *testing.T) {
	Version, Commit, Date = "0.3.0", "", ""
	defer func() { Version = "" }()
	ua := Get().UserAgent()
	if !strings.HasPrefix(ua, "superade/0.3.0 (") || !strings.HasSuffix(ua, ")") {
		t.Fatalf("UserAgent = %q", ua)
	}
	// dev 构建也要给出可解析的三段版本，别把 "dev" 塞进版本位
	Version = ""
	if ua := Get().UserAgent(); !strings.HasPrefix(ua, "superade/0.0.0-dev (") {
		t.Fatalf("dev UserAgent = %q", ua)
	}
}
