package main

import (
	"log"
	"os"

	"github.com/superade/superade/internal/harness"
)

// daemon 连接 server（WS）、注册运行时能力、认领任务。此处为可编译骨架：
// 打印已探测到的 harness 能力，真实的连接/认领循环/租约编排在 MISON-4。
func main() {
	reg := harness.NewRegistry()
	reg.Register(harness.ClaudeCodeAdapter{})
	for _, name := range reg.Names() {
		a, _ := reg.Get(name)
		caps, err := a.Detect(nilCtx())
		if err != nil {
			log.Printf("harness %s detect: %v", name, err)
			continue
		}
		log.Printf("harness %s: resume=%v steer=%v interrupt=%v usage=%v mcp=%v model=%v",
			name, caps.Resume, caps.SteerInFlight, caps.Interrupt, caps.UsageSchema, caps.MCPSupport, caps.ModelSelect)
	}
	log.Println("daemon skeleton ready (connect/claim loop lands in MISON-4)")
	os.Exit(0)
}
