package harness

// StandardRegistry 是 daemon/doctor 共用的产品装配点（MISON-31）：
// 注册全部一等公民 harness 适配器，注册顺序即 `--harness auto` 的选择优先级
// （P1a 首发 Claude Code 在前，P1b 国产 Qwen Code 次之）。
// 可执行路径一律参数注入（空 = 走 PATH 查找），无硬编码依赖。
func StandardRegistry(claudeBin, qwenBin string) *Registry {
	r := NewRegistry()
	r.Register(ClaudeCodeAdapter{ExecPath: claudeBin})
	r.Register(QwenCodeAdapter{ExecPath: qwenBin})
	return r
}
