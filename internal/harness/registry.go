package harness

import "sort"

// Registry 持有已安装适配器，供调度按能力选择（能力协商）。
type Registry struct {
	byName map[string]Adapter
}

func NewRegistry() *Registry { return &Registry{byName: map[string]Adapter{}} }

func (r *Registry) Register(a Adapter) { r.byName[a.Name()] = a }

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
