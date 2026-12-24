package harness

import (
	"context"
	"sort"
)

// Registry 持有已安装适配器，供调度按能力选择（能力协商）。
// Register 记录注册顺序：`--harness auto` 与 hello 上报都按该顺序表达优先级。
type Registry struct {
	byName map[string]Adapter
	order  []string
}

func NewRegistry() *Registry {
	return &Registry{byName: map[string]Adapter{}}
}

func (r *Registry) Register(a Adapter) {
	if _, seen := r.byName[a.Name()]; !seen {
		r.order = append(r.order, a.Name())
	}
	r.byName[a.Name()] = a
}

func (r *Registry) Get(name string) (Adapter, bool) {
	a, ok := r.byName[name]
	return a, ok
}

func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.byName))
	for n := range r.byName {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// OrderedAdapters 按注册顺序返回适配器（优先级序；重名注册替换实现但保留位次）。
func (r *Registry) OrderedAdapters() []Adapter {
	out := make([]Adapter, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n])
	}
	return out
}

// Versioner 是适配器可选实现的自报版本接口（daemon hello 上报 harness 版本用）。
type Versioner interface {
	Version(ctx context.Context) string
}

// VersionOf 尽力取适配器 CLI 版本串；未实现 Versioner 时返回空串。
func VersionOf(ctx context.Context, a Adapter) string {
	if v, ok := a.(Versioner); ok {
		return v.Version(ctx)
	}
	return ""
}
