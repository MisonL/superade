// Package version 是发布版本的单一来源。
//
// 真相源是 git tag（见 docs/versioning.md）：打标签时由 CI 用 -ldflags -X 注入，
// 仓库里不维护版本号常量，避免"代码里的版本"和"实际发布的版本"各说各话。
// 没注入时按两条回退路径兜底：
//   - go install github.com/superade/superade/cmd/superade@v0.1.0 —— 模块版本由
//     runtime/debug 带进来，用户直接 go install 也能拿到正确版本；
//   - 源码裸构建（go build ./...）—— 报 dev，明确告诉使用者这不是发布产物。
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// 构建期注入（Makefile 的 LDFLAGS / release 工作流）。
var (
	Version = "" // 语义化版本，可带或不带前导 v
	Commit  = "" // git 短 SHA
	Date    = "" // 构建时间（UTC，RFC3339）
)

// DevVersion 是未注入版本时的占位值。
const DevVersion = "dev"

// Info 是一次构建的完整版本标识。
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
	Dirty     bool   `json:"dirty"`
}

// Get 返回当前构建的版本信息。
func Get() Info {
	info := Info{
		Version:   strings.TrimSpace(Version),
		Commit:    strings.TrimSpace(Commit),
		Date:      strings.TrimSpace(Date),
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		info.fillFromBuild(bi)
	}
	if info.Version == "" {
		info.Version = DevVersion
	}
	return info
}

// fillFromBuild 用模块构建信息补齐缺失字段：go install @vX.Y.Z 与带 VCS 信息的
// 本地构建都能在这里落到 Version/Commit/Dirty，而不是只能依赖 ldflags。
func (i *Info) fillFromBuild(bi *debug.BuildInfo) {
	if (i.Version == "" || i.Version == DevVersion) && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		i.Version = bi.Main.Version
	}
	if i.Commit == "" || i.Date == "" {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if i.Commit == "" && len(s.Value) >= 7 {
					i.Commit = s.Value[:7]
				}
			case "vcs.time":
				if i.Date == "" {
					i.Date = s.Value
				}
			case "vcs.modified":
				i.Dirty = s.Value == "true"
			}
		}
	}
}

// Tag 返回可直接用于 git tag / Release 的名字（补上前导 v）。
func (i Info) Tag() string {
	if i.Version == DevVersion || i.Version == "" {
		return DevVersion
	}
	return "v" + strings.TrimPrefix(i.Version, "v")
}

// String 是人读的一行版本。
func (i Info) String() string {
	out := fmt.Sprintf("superade %s", i.Tag())
	if i.Commit != "" {
		out += " commit=" + i.Commit
	}
	if i.Dirty {
		out += " (工作区有未提交改动)"
	}
	if i.Date != "" {
		out += " built=" + i.Date
	}
	return out + " " + i.GoVersion + " " + i.Platform
}

// UserAgent 给 daemon / CLI 的 HTTP 客户端标识用，便于服务端按版本排查兼容问题。
func (i Info) UserAgent() string {
	v := i.Version
	if v == DevVersion {
		v = "0.0.0-dev"
	}
	return fmt.Sprintf("superade/%s (%s; %s)", strings.TrimPrefix(v, "v"), i.GoVersion, i.Platform)
}
