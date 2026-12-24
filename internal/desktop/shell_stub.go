//go:build !superade_mygo

package desktop

import (
	"context"
	"errors"
)

// boundShell 默认绑定：未编译 WebView 窗口的桩实现。
// auto 决策因此天然走「系统浏览器」降级路径——这正是默认二进制的行为，
// 且在 CI 完整可测。需要原生窗口时用 `-tags superade_mygo` 构建
// （`make desktop`，Go >= 1.27）。
func boundShell() Shell { return stubShell{} }

type stubShell struct{}

func (stubShell) Name() string { return "none" }

func (stubShell) Available() (bool, string) {
	return false, "本桌面二进制未编译 WebView 绑定（默认构建不含窗口壳；需 go build -tags superade_mygo，见 Makefile desktop 目标）"
}

func (stubShell) Show(context.Context, string) error {
	return errors.New("desktop: 窗口壳未绑定（构建时缺 -tags superade_mygo）")
}

func (stubShell) Run(context.Context) error {
	return errors.New("desktop: 窗口壳未绑定（构建时缺 -tags superade_mygo）")
}
