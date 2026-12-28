// Package gc 回收 daemon 为 run 创建的隔离工作副本（MISON-40，落实 ADR-010 §1「结束回收（并入 daemon GC）」）。
//
// 口径（证据仍在但工作副本已回收）：run 的转录事件、用量、head_sha、测试退出码、PR 登记在每次上报时
// 已入服务端库，终态之后证据链不再依赖本地文件——log/diff 已入库，工作副本可删。两点据此展开：
//   - 正常终态（daemon 自己上报了 run.done / run.failed）：终态即回收（Release），不留窗口；
//   - 被中断/崩溃留下的孤儿：下一轮 GC 在「租约已过期 + 超过保留窗口（默认 24h，取创建时间与目录
//     mtime 的较大者）」后回收；窗口内保留现场，保住 blocked 续跑复用同一副本、人工排障看现场的语义。
//
// 安全边界（绝不对不属于自己的路径递归删除）：
//   - 只回收 GC 根下、旁边有自己清单（<dir>.superade-workcopy.json 旁车文件）的目录；没有清单的目录
//     一律不动，进报告 kept_unmarked（看得见但不删）；
//   - 「布局里的路径」不等于「自己建的」：准备阶段清理（RemoveCreatedUnit）要求目录为空或带本 run
//     的清单才递归删，隔离布局接管既有目录同样要求「空目录或本 run 清单」——旧版本崩溃留下的同名
//     现场可能没有清单，那是唯一一份未推送的工作；
//   - 根校验拒绝：空值、文件系统根、用户主目录、根本身是 git 检出（仓库根）；守卫跑在解析 symlink
//     之后的路径上（指向 $HOME 的 symlink 不能绕过）；每个删除目标在解析 symlink 后必须严格落在
//     根之下，symlink 目录不跟随；
//   - 临时分支只认清单里记录的 superade/run/<runID> 且必须与 run 标识一致；先摘 worktree 再删分支
//     （分支还被 worktree 占用时 git 拒绝删除），最后 prune 兜底，绝不留悬挂注册。
//     注意 git worktree prune 的作用域是整个所绑仓库的注册表（不只 superade 的）：它只删指向已消失
//     目录的注册，不删任何工作树内容，可能顺带清掉其他来源的悬挂注册（如指向未挂载外置盘的）；
//   - 非终态退出保留现场的副本由 daemon 把租约推到 now+保留窗口（RetainLease）：窗口从进入保留
//     状态起算，而不是从副本创建起算，保证 blocked 现场在答复续跑前不被收掉；占用中的续租单调
//     （只延长不缩短，取 now+TTL 与既有租约的较大者），RetainLease 推长的窗口不会被并发的
//     active 续租改短；
//   - dry-run 先列出完整动作清单再执行；失败逐条落报告与日志，不静默吞。
package gc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// ManifestSuffix 是工作副本旁车清单的后缀：清单路径 = 工作目录路径 + 本后缀。
	ManifestSuffix = ".superade-workcopy.json"
	// manifestSchema 是清单格式版本；读到不认识的版本按无效清单处理（保留，不删）。
	manifestSchema = 1
	// createdBy 是清单归属标记：只有 daemon 自己写的清单才可能被回收。
	createdBy = "superade-daemon"

	// KindWorktree 是 git worktree 形态（从本机已有仓库检出，带 run 分支）。
	KindWorktree = "worktree"
	// KindClone 是独立 clone 形态（按仓库地址深拷）。
	KindClone = "clone"
	// KindPlain 是纯目录形态（无仓库场景，或隔离单元已建、工作副本尚未拉起的中间态）。
	KindPlain = "plain"

	// BranchPrefix 是 run 临时分支的前缀（与 ADR-010 §1 及服务端 workspace_unit 记录一致）。
	BranchPrefix = "superade/run/"

	// DefaultRetention 是孤儿工作副本的默认保留窗口（last activity 起算）。
	DefaultRetention = 24 * time.Hour
	// defaultLeaseTTL 是活跃租约的默认时长（daemon 每轮 GC 续租）。
	defaultLeaseTTL = 5 * time.Minute
	// gitTimeout 是单条 git 命令的上限。
	gitTimeout = 60 * time.Second
)

// Manifest 是一个工作副本的旁车清单：归属（CreatedBy/RunID）+ 形态 + 回收所需信息（RepoDir/Branch）
// + 活跃租约（LeaseUntil；daemon 每轮 GC 给占用中的副本续租，只延长不缩短，进程崩溃后自然过期）。
type Manifest struct {
	Schema      int       `json:"schema"`
	CreatedBy   string    `json:"created_by"`
	RunID       string    `json:"run_id"`
	WorkspaceID string    `json:"workspace_id,omitempty"`
	Kind        string    `json:"kind"`
	RepoDir     string    `json:"repo_dir,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	LeaseUntil  time.Time `json:"lease_until,omitempty"`
}

// RunBranch 返回 run 的临时分支名（ADR-010 §1：分支带 run 标识）。
// 服务端 workspace_unit 记录同一命名（internal/service/pr.go ensureUnitForClaim），两侧必须一致。
func RunBranch(runID string) string { return BranchPrefix + runID }

// ManifestPath 返回工作目录对应清单的路径。
func ManifestPath(dir string) string { return dir + ManifestSuffix }

// validRunID 校验 run 标识可安全做目录名：非空、≤128、仅字母数字与 -_、不是 . / ..。
func validRunID(s string) bool {
	if s == "" || len(s) > 128 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// WriteManifest 原子写入旁车清单（0600）。Kind 为空按 plain 记；CreatedAt 为零值取当前时间；
// Schema/CreatedBy 由本函数填死（调用方无需也不能伪造归属）。
func WriteManifest(dir string, m Manifest) error {
	if !validRunID(m.RunID) {
		return fmt.Errorf("gc: 清单 run_id 非法: %q", m.RunID)
	}
	if m.Kind == "" {
		m.Kind = KindPlain
	}
	switch m.Kind {
	case KindWorktree, KindClone, KindPlain:
	default:
		return fmt.Errorf("gc: 清单 kind 非法: %q", m.Kind)
	}
	m.Schema = manifestSchema
	m.CreatedBy = createdBy
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := ManifestPath(dir)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gc-manifest-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// ReadManifest 读工作目录旁的清单：不存在返回 (nil, nil)（目录没清单 = 不是我们的，不碰）；
// 存在但不可解析或缺归属字段返回错误（调用方按「无效清单保留」处理，不删）。
func ReadManifest(dir string) (*Manifest, error) {
	raw, err := os.ReadFile(ManifestPath(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("gc: 清单不可解析 %s: %w", ManifestPath(dir), err)
	}
	if m.Schema != manifestSchema || m.CreatedBy != createdBy {
		return nil, fmt.Errorf("gc: 清单归属/版本不符（schema=%d created_by=%q）", m.Schema, m.CreatedBy)
	}
	if !validRunID(m.RunID) {
		return nil, fmt.Errorf("gc: 清单 run_id 非法: %q", m.RunID)
	}
	if base := filepath.Base(dir); base != m.RunID {
		return nil, fmt.Errorf("gc: 清单 run_id=%q 与目录名 %q 不一致", m.RunID, base)
	}
	return &m, nil
}

// ValidateRoot 校验并规范化 GC 根：拒绝空值、文件系统根、用户主目录、根本身是 git 检出。
// 返回解析 symlink 后的绝对路径（后续所有「是否在根之下」的判定都以它为准）。
//
// 守卫必须跑在解析后的路径上（MISON-40 F2）：先判后解析会让 --workdir 指一个指向 $HOME
// 或仓库根的 symlink 时放行，而返回值却是解析后的真实路径——「拒绝主目录当根」形同虚设。
func ValidateRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("gc: 根目录必须显式指定（拒绝空值）")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("gc: 根路径无法解析: %w", err)
	}
	abs = filepath.Clean(abs)
	// 根不存在时 EvalSymlinks 报错：保留未解析路径继续判（下面的 Stat 会给出「不是目录」）。
	if real, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = filepath.Clean(real)
	}
	if abs == string(filepath.Separator) || filepath.Dir(abs) == abs {
		return "", fmt.Errorf("gc: 拒绝把文件系统根当 GC 根: %s", abs)
	}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		if h := filepath.Clean(home); abs == h {
			return "", fmt.Errorf("gc: 拒绝把用户主目录当 GC 根: %s", abs)
		}
		if hreal, rerr := filepath.EvalSymlinks(home); rerr == nil && abs == filepath.Clean(hreal) {
			return "", fmt.Errorf("gc: 拒绝把用户主目录当 GC 根（symlink 解析后）: %s", abs)
		}
	}
	if info, serr := os.Stat(abs); serr == nil && !info.IsDir() {
		return "", fmt.Errorf("gc: GC 根不是目录: %s", abs)
	}
	if _, gerr := os.Stat(filepath.Join(abs, ".git")); gerr == nil {
		return "", fmt.Errorf("gc: 根目录本身是 git 检出，拒绝当 GC 根（另建 daemon 专属工作目录）: %s", abs)
	}
	return abs, nil
}

// within 报告 target 是否严格位于 root 之下（不含等于）。
func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Options 是一轮 GC 的参数。零值 Root 无意义（用 ValidateRoot 校验）。
type Options struct {
	Ctx       context.Context // nil = context.Background()
	Root      string          // GC 根（daemon 的 Workdir）
	Now       func() time.Time
	Retention time.Duration // 孤儿保留窗口；<=0 表示不等窗口（租约过期即收）
	DryRun    bool          // true = 只列清单不动手
	// Active 报告该 run 在本进程内是否仍占用（daemon 传入当前追踪中的 run；nil = 无）。
	Active func(runID string) bool
	// RefreshActiveLease 为 true 时给占用中的副本续租（daemon 每轮 GC 调；CLI 手动跑不续租）。
	RefreshActiveLease bool
	// LeaseTTL 是续租时长，<=0 取默认 5 分钟。
	LeaseTTL time.Duration
	// Logf 是逐动作日志出口（nil = 不落日志；报告里仍有记录）。
	Logf func(format string, args ...any)
}

// Action 是对一个候选工作副本（或单个清单）的处置记录：dry-run 时是计划，执行后是结果。
type Action struct {
	Dir      string   `json:"dir"`
	RunID    string   `json:"run_id,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Decision string   `json:"decision"` // reclaim | keep_active | keep_leased | keep_young | keep_unmarked | keep_invalid | error
	Steps    []string `json:"steps,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// Report 是一轮 GC 的汇总（进日志与 CLI/运维输出；失败计数非 0 时调用方必须让它是可见的）。
// Reclaimed/Worktrees/Branches/Dirs 在 DryRun 时是计划数（不落盘），执行时是实际完成数。
type Report struct {
	Root         string   `json:"root"`
	DryRun       bool     `json:"dry_run"`
	Scanned      int      `json:"scanned"`
	Reclaimed    int      `json:"reclaimed"`
	Worktrees    int      `json:"worktrees"`
	Branches     int      `json:"branches"`
	Dirs         int      `json:"dirs"`
	KeptActive   int      `json:"kept_active"`
	KeptLeased   int      `json:"kept_leased"`
	KeptYoung    int      `json:"kept_young"`
	KeptUnmarked int      `json:"kept_unmarked"`
	KeptInvalid  int      `json:"kept_invalid"`
	Failed       int      `json:"failed"`
	Actions      []Action `json:"actions,omitempty"`
}

func (r *Report) note(opts Options, a Action) {
	r.Actions = append(r.Actions, a)
	if opts.Logf != nil {
		line := fmt.Sprintf("gc: %s %s", a.Decision, a.Dir)
		if a.RunID != "" {
			line += " run=" + a.RunID
		}
		if a.Reason != "" {
			line += " reason=" + a.Reason
		}
		if len(a.Steps) > 0 {
			line += " steps=[" + strings.Join(a.Steps, "; ") + "]"
		}
		opts.Logf("%s", line)
	}
}

// timed 等秒数便于日志里讲人话。
func durSeconds(d time.Duration) string { return d.Round(time.Second).String() }

// Pass 跑一轮 GC：扫 Root（根下一层 + 隔离分区第二层）→ 逐个候选按清单判定 → dry-run 列清单或执行回收。
// 只有根校验失败才返回 error；单个候选的回收失败进 Report.Failed（不中断整轮，也不静默）。
func Pass(opts Options) (Report, error) {
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	rep := Report{DryRun: opts.DryRun}
	root, err := ValidateRoot(opts.Root)
	if err != nil {
		return rep, err
	}
	rep.Root = root
	if _, serr := os.Stat(root); serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return rep, nil // 根尚未创建 = 没有可回收的东西
		}
		return rep, fmt.Errorf("gc: 根不可读: %w", serr)
	}
	nowT := now()
	// 收集候选：根下一层（平铺布局 Root/<runID>）与第二层（隔离分区布局 Root/<wsID>/<runID>）。
	candidates := collectCandidates(root, &rep)
	for _, c := range candidates {
		decideAndAct(ctx, root, c, opts, nowT, &rep)
	}
	sort.Slice(rep.Actions, func(i, j int) bool { return rep.Actions[i].Dir < rep.Actions[j].Dir })
	return rep, nil
}

// candidate 是一个待判定的候选：目录（dir 还在时）或只有清单没有目录（dir 已不在 → 仅清残留清单/注册）。
type candidate struct {
	dir       string
	manifest  string // 清单文件路径（dir+ManifestSuffix）
	partition string // 非空 = 位于隔离分区目录（Root/<wsID>/<runID> 布局）
}

func hasManifest(dir string) bool {
	_, err := os.Lstat(ManifestPath(dir))
	return err == nil
}

// dirExistsReal 报告路径当前存在且是目录（symlink 不算：候选收集时 symlink 目录交给
// decideAndAct 的「不是真实目录」判定，这里只用于清单文件旁是否还有同名目录的去重）。
func dirExistsReal(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0
}

// collectCandidates 扫根下两层。没有清单的目录不删，计入 KeptUnmarked；symlink 不跟随。
// 支持两种布局：平铺 Root/<runID>（旁车 Root/<runID>+ManifestSuffix）与隔离分区
// Root/<wsID>/<runID>（旁车 Root/<wsID>/<runID>+ManifestSuffix）。
// 清单文件的「无主残留」（对应目录不存在）单独成候选：只清清单/悬挂注册。
func collectCandidates(root string, rep *Report) []candidate {
	var out []candidate
	addStale := func(dir, manifest, partition string) {
		// 目录还在时，候选已由目录扫描加入；这里只收目录不在的残留清单，避免同一候选扫两遍。
		if dirExistsReal(dir) {
			return
		}
		out = append(out, candidate{dir: dir, manifest: manifest, partition: partition})
	}
	level1, err := os.ReadDir(root)
	if err != nil {
		rep.KeptUnmarked++
		return out
	}
	for _, e := range level1 {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(root, name)
		if !e.IsDir() {
			if strings.HasSuffix(name, ManifestSuffix) {
				addStale(strings.TrimSuffix(full, ManifestSuffix), full, "")
			}
			continue
		}
		if strings.HasSuffix(name, ManifestSuffix) {
			continue // 名字像清单的目录：不是我们的布局，不碰也不数
		}
		if hasManifest(full) {
			out = append(out, candidate{dir: full, manifest: ManifestPath(full)})
			continue
		}
		// 一层无清单目录：可能是隔离分区，下钻一层找带清单的子目录/残留清单。
		sub, serr := os.ReadDir(full)
		if serr != nil {
			rep.KeptUnmarked++
			continue
		}
		found := false
		for _, se := range sub {
			if strings.HasPrefix(se.Name(), ".") {
				continue
			}
			child := filepath.Join(full, se.Name())
			if se.IsDir() {
				if strings.HasSuffix(se.Name(), ManifestSuffix) {
					continue
				}
				if hasManifest(child) {
					out = append(out, candidate{dir: child, manifest: ManifestPath(child), partition: name})
					found = true
				} else {
					rep.KeptUnmarked++
				}
				continue
			}
			if strings.HasSuffix(se.Name(), ManifestSuffix) {
				dir := strings.TrimSuffix(child, ManifestSuffix)
				if dirExistsReal(dir) {
					found = true // 候选已（或将）由目录侧收集；不重复
					continue
				}
				out = append(out, candidate{dir: dir, manifest: child, partition: name})
				found = true
			}
		}
		if !found {
			rep.KeptUnmarked++
		}
	}
	return out
}

// decideAndAct 对一个候选做判定并（在非 dry-run 时）执行回收。
func decideAndAct(ctx context.Context, root string, c candidate, opts Options, now time.Time, rep *Report) {
	rep.Scanned++
	// 目录存在时必须仍是根下的真实目录（symlink 不跟随），且不越界。
	dirExists, dirInfo, dirOK := statCandidateDir(root, c.dir)
	if dirExists && !dirOK {
		rep.KeptUnmarked++
		rep.note(opts, Action{Dir: c.dir, Decision: "keep_unmarked", Reason: "候选路径不是根下的真实目录（symlink 或越界），不跟随不删除"})
		return
	}
	// 读清单并且核对与目录名一致。
	m, err := ReadManifest(c.dir)
	if err != nil {
		rep.KeptInvalid++
		rep.note(opts, Action{Dir: c.dir, Decision: "keep_invalid", Reason: err.Error()})
		return
	}
	if m == nil {
		// ReadManifest 对不存在的清单返回 nil,nil——但候选收集阶段确认过清单文件存在；
		// 走到这里说明清单在扫描后被并发删了：目录已无主，按无效保留（下次再扫）。
		rep.KeptInvalid++
		rep.note(opts, Action{Dir: c.dir, Decision: "keep_invalid", Reason: "清单在扫描后消失（并发回收？），本轮不动"})
		return
	}
	if m.WorkspaceID != "" && c.partition != "" && m.WorkspaceID != c.partition {
		rep.KeptInvalid++
		rep.note(opts, Action{Dir: c.dir, RunID: m.RunID, Kind: m.Kind, Decision: "keep_invalid",
			Reason: fmt.Sprintf("清单 workspace=%q 与分区目录 %q 不一致", m.WorkspaceID, c.partition)})
		return
	}
	// 判定顺序：占用中（本进程）→ 租约未过期（其他活着的 daemon）→ 保留窗口内 → 可回收。
	if opts.Active != nil && opts.Active(m.RunID) {
		rep.KeptActive++
		reason := "run 仍在处理中"
		if opts.RefreshActiveLease {
			ttl := opts.LeaseTTL
			if ttl <= 0 {
				ttl = defaultLeaseTTL
			}
			// 续租单调（MISON-54 F6）：占用中续租只把 lease_until 往后推，不缩短既有更长租约。
			// run 非终态退出时 retainWorkcopy 已把租约推到「此刻 + 保留窗口」，而它置位
			// rh.finished / 摘出占用表之前若恰有一轮 gcPass 快照到 active，无条件覆写会把刚承诺
			// 的保留窗口改短成 now+3×GCInterval（blocked 现场提前被收）。取「不短于既有值」后，
			// 无论快照是否撞上退出时刻都不会改短——保留窗口只由 RetainLease 决定。
			next := now.Add(ttl).UTC()
			if next.After(m.LeaseUntil) {
				ref := *m
				ref.LeaseUntil = next
				if werr := WriteManifest(c.dir, ref); werr != nil {
					reason += "；续租写入失败: " + werr.Error()
				} else {
					reason += "；已续租至 " + ref.LeaseUntil.Format(time.RFC3339)
				}
			} else {
				reason += "；既有租约更长（到 " + m.LeaseUntil.Format(time.RFC3339) + "），不改短"
			}
		}
		rep.note(opts, Action{Dir: c.dir, RunID: m.RunID, Kind: m.Kind, Decision: "keep_active", Reason: reason})
		return
	}
	if !m.LeaseUntil.IsZero() && m.LeaseUntil.After(now) {
		rep.KeptLeased++
		rep.note(opts, Action{Dir: c.dir, RunID: m.RunID, Kind: m.Kind, Decision: "keep_leased",
			Reason: "租约未过期（到 " + m.LeaseUntil.Format(time.RFC3339) + "）"})
		return
	}
	lastActive := m.CreatedAt
	if dirExists && dirInfo.ModTime().After(lastActive) {
		lastActive = dirInfo.ModTime()
	}
	if opts.Retention > 0 && now.Sub(lastActive) < opts.Retention {
		rep.KeptYoung++
		rep.note(opts, Action{Dir: c.dir, RunID: m.RunID, Kind: m.Kind, Decision: "keep_young",
			Reason: fmt.Sprintf("距最近活动 %s < 保留窗口 %s", durSeconds(now.Sub(lastActive)), durSeconds(opts.Retention))})
		return
	}
	act := reclaim(ctx, root, c.dir, m, dirExists, opts.DryRun)
	rep.note(opts, act)
	switch act.Decision {
	case "reclaim":
		rep.Reclaimed++
		for _, s := range act.Steps {
			switch {
			case strings.HasPrefix(s, "worktree-removed"):
				rep.Worktrees++
			case strings.HasPrefix(s, "branch-deleted"):
				rep.Branches++
			case strings.HasPrefix(s, "dir-removed"):
				rep.Dirs++
			}
		}
	case "error":
		rep.Failed++
	}
}

// statCandidateDir 确认候选目录是根下的真实目录（非 symlink）：返回是否存在、目录信息、是否安全。
func statCandidateDir(root, dir string) (exists bool, info os.FileInfo, safe bool) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return false, nil, true // 不存在：没有「不安全」问题（仅剩清单，走清残留路径）
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return true, fi, false
	}
	if !fi.IsDir() {
		return true, fi, false // 同名文件：不是我们的布局
	}
	// 解析父目录 + 自身，确认仍严格在根下（防根下路径被换成指向外部的挂载/symlink 组合）。
	real, rerr := filepath.EvalSymlinks(dir)
	if rerr != nil || !within(root, real) {
		return true, fi, false
	}
	return true, fi, true
}

// reclaim 执行（或 dry-run 列出）一个工作副本的回收：先摘 worktree 注册，再删临时分支，再删目录，最后清清单。
func reclaim(ctx context.Context, root, dir string, m *Manifest, dirExists, dryRun bool) Action {
	act := Action{Dir: dir, RunID: m.RunID, Kind: m.Kind}
	add := func(s string) { act.Steps = append(act.Steps, s) }

	repo := resolveRepo(m, dir)
	branch := ""
	if m.Branch != "" && m.Branch == RunBranch(m.RunID) {
		branch = m.Branch
	} else if m.Branch == "" && m.Kind != KindClone && repo != "" {
		// 升级窗口崩溃（清单没记到分支）：worktree 形态副本的分支名可由 run 标识推出
		// （superade/run/<runID> 命名空间归 daemon 专属），不残留孤儿分支；不存在时按已清理。
		branch = RunBranch(m.RunID)
	}
	fail := func(err error) Action {
		act.Decision = "error"
		act.Reason = err.Error()
		return act
	}

	if dryRun {
		act.Decision = "reclaim"
		act.Reason = "dry-run：计划动作，未执行"
		switch {
		case repo != "" && dirExists:
			add("would worktree-remove " + dir + " (repo " + repo + ")")
		case repo != "" && !dirExists:
			add("would worktree-prune (repo " + repo + ")")
		case dirExists:
			add("would dir-remove " + dir)
		default:
			add("would delete stale manifest (dir already gone)")
		}
		if branch != "" && repo != "" {
			add("would branch-delete " + branch + " (repo " + repo + ")")
		} else if branch != "" {
			add("would NOT delete branch " + branch + ": 找不到所属仓库（repo_dir 失效且 .git 指针不可读）")
		}
		add("would delete manifest " + ManifestPath(dir))
		return act
	}

	switch {
	case repo != "" && dirExists:
		// 先摘 worktree：git worktree remove --force 同时删目录与 .git/worktrees 注册。
		if _, err := runGit(ctx, repo, "worktree", "remove", "--force", dir); err == nil {
			add("worktree-removed " + dir)
		} else {
			// 摘注册失败（仓库搬走/目录被外部动过/半成品）：退回「目录删除 + prune」，注册不能留悬挂。
			if rerr := safeRemoveTree(root, dir); rerr != nil {
				return fail(fmt.Errorf("worktree remove 失败(%v) 且目录删除失败: %w", err, rerr))
			}
			add("worktree-remove-failed(" + oneLine(err.Error(), 120) + ")")
			add("dir-removed " + dir)
			if pout, perr := runGit(ctx, repo, "worktree", "prune"); perr != nil {
				return fail(fmt.Errorf("git worktree prune 失败: %v: %s", perr, pout))
			}
			add("worktree-pruned (repo " + repo + ")")
		}
	case repo != "" && !dirExists:
		// 目录已不在，只剩注册残留：prune 清掉（无悬挂注册）。
		if pout, perr := runGit(ctx, repo, "worktree", "prune"); perr != nil {
			return fail(fmt.Errorf("git worktree prune 失败: %v: %s", perr, pout))
		}
		add("worktree-pruned (repo " + repo + ")")
	case dirExists:
		if rerr := safeRemoveTree(root, dir); rerr != nil {
			return fail(fmt.Errorf("目录删除失败: %w", rerr))
		}
		add("dir-removed " + dir)
	default:
		add("stale-manifest-only")
	}

	if branch != "" && repo != "" {
		// 分支删除放在 worktree 摘除之后：分支还在被 worktree 占用时 git 会拒绝。
		out, err := runGit(ctx, repo, "branch", "-D", branch)
		if err == nil {
			add("branch-deleted " + branch)
		} else if isBranchAbsent(out) {
			add("branch-already-absent " + branch)
		} else {
			return fail(fmt.Errorf("git branch -D %s 失败: %v: %s", branch, err, out))
		}
	} else if branch != "" && repo == "" {
		act.Reason = "找不到所属仓库（清单 repo_dir 失效且 .git 指针不可读），临时分支可能残留，请人工核对: " + branch
	}

	// 目录必须确实消失，残留要报错（不假称回收成功）。
	if _, serr := os.Lstat(dir); serr == nil {
		return fail(fmt.Errorf("回收后目录仍存在: %s", dir))
	}
	if rerr := os.Remove(ManifestPath(dir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return fail(fmt.Errorf("清单删除失败: %w", rerr))
	}
	add("manifest-removed " + ManifestPath(dir))
	// 副本摘完顺手收掉空的分区目录（只删空目录，非递归）：否则 Root/<ws> 永久残留（MISON-40 F4）。
	if parent := filepath.Dir(dir); filepath.Dir(parent) == root {
		removeEmptyPartition(root, filepath.Base(parent))
	}

	act.Decision = "reclaim"
	if act.Reason == "" {
		act.Reason = "已回收（log/diff 已入库，工作副本可删）"
	}
	return act
}

// resolveRepo 找回收目标所属的仓库：清单里记录的 repo_dir（仍有效时优先）→ 目录自身 .git 文件指向的
// 主仓库（worktree 链接）。都不可得返回 ""。
func resolveRepo(m *Manifest, dir string) string {
	if m.RepoDir != "" && isGitRepoDir(m.RepoDir) {
		return filepath.Clean(m.RepoDir)
	}
	if repo := repoFromWorktreeDotGit(dir); repo != "" {
		return repo
	}
	return ""
}

// isGitRepoDir 报告路径是否是 git 仓库/检出目录（有 .git 文件或目录）。
func isGitRepoDir(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// repoFromWorktreeDotGit 从 worktree 目录的 .git 文件（gitdir: /repo/.git/worktrees/<name>）
// 反推主仓库路径；clone 目录的 .git 是目录，不适用本函数。
func repoFromWorktreeDotGit(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	gitdir, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gitdir = strings.TrimSpace(gitdir)
	norm := filepath.ToSlash(gitdir)
	idx := strings.LastIndex(norm, "/.git/worktrees/")
	if idx <= 0 {
		return ""
	}
	repo := filepath.FromSlash(norm[:idx])
	if !isGitRepoDir(repo) {
		return ""
	}
	return repo
}

// safeRemoveTree 只删除「根下、真实目录、非 symlink」的树。
func safeRemoveTree(root, dir string) error {
	if !within(root, dir) {
		return fmt.Errorf("拒绝删除根外路径: %s", dir)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("目标不是真实目录（symlink/文件），拒绝递归删除: %s", dir)
	}
	real, rerr := filepath.EvalSymlinks(dir)
	if rerr != nil {
		return rerr
	}
	if !within(root, real) {
		return fmt.Errorf("解析 symlink 后越界，拒绝删除: %s -> %s", dir, real)
	}
	return os.RemoveAll(dir)
}

// runGit 在 dir 执行 git 子命令（带超时），返回合并输出。
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func isBranchAbsent(out string) bool {
	return strings.Contains(out, "not found") || strings.Contains(out, "not a valid branch name")
}

func oneLine(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// ReleaseOptions 是终态即时回收的参数（daemon run 终态用）。
type ReleaseOptions struct {
	Ctx    context.Context
	Root   string // daemon Workdir（做越界校验）
	Dir    string // 该 run 的工作目录
	DryRun bool   // true 只出计划
	Logf   func(format string, args ...any)
}

// resolveTarget 把待处置目录解析成与根同一口径的绝对路径（macOS 临时目录 /var → /private/var），
// 并要求解析后仍严格落在根下：根下路径若被换成指向根外的 symlink，在这里就拒绝（不跟随）。
func resolveTarget(root, dir string) (string, error) {
	dir = filepath.Clean(dir)
	resolved := dir
	if real, rerr := filepath.EvalSymlinks(dir); rerr == nil {
		resolved = real
	} else if real, perr := filepath.EvalSymlinks(filepath.Dir(dir)); perr == nil {
		resolved = filepath.Join(real, filepath.Base(dir))
	}
	if !within(root, resolved) {
		return "", fmt.Errorf("gc: 拒绝处置根外路径: %s（解析为 %s，根 %s）", dir, resolved, root)
	}
	return resolved, nil
}

// Release 立即回收一个终态 run 的工作副本（不再等保留窗口/租约）：只有根下、带归属清单的目录才可回收。
// 目录与其清单都已不存在视为幂等无操作（返回 Decision=noop）。错误即失败可见，由调用方落日志。
func Release(o ReleaseOptions) (Action, error) {
	ctx := o.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	root, err := ValidateRoot(o.Root)
	if err != nil {
		return Action{}, err
	}
	dir, err := resolveTarget(root, o.Dir)
	if err != nil {
		return Action{}, err
	}
	m, rerr := ReadManifest(dir)
	if rerr != nil {
		return Action{Dir: dir, Decision: "error", Reason: rerr.Error()}, rerr
	}
	exists := false
	var info os.FileInfo
	if fi, serr := os.Lstat(dir); serr == nil {
		exists = true
		info = fi
	}
	if m == nil {
		if exists {
			return Action{Dir: dir, Decision: "keep_unmarked", Reason: "目录没有归属清单，拒绝回收"}, nil
		}
		return Action{Dir: dir, Decision: "noop", Reason: "目录与清单都不存在（幂等）"}, nil
	}
	if exists && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return Action{Dir: dir, RunID: m.RunID, Kind: m.Kind, Decision: "keep_unmarked", Reason: "目标不是真实目录"}, nil
	}
	act := reclaim(ctx, root, dir, m, exists, o.DryRun)
	if o.Logf != nil {
		o.Logf("gc: release %s run=%s decision=%s steps=[%s]", dir, m.RunID, act.Decision, strings.Join(act.Steps, "; "))
	}
	if act.Decision == "error" {
		return act, errors.New(act.Reason)
	}
	return act, nil
}

// RetainLeaseOptions 是「现场保留续期」的参数。
type RetainLeaseOptions struct {
	Root   string        // daemon Workdir（越界校验同 Release）
	Dir    string        // 该 run 的工作目录
	Window time.Duration // 从此刻起保留多久；<=0 报错（不静默按 0 立即回收）
	Now    func() time.Time
	Logf   func(format string, args ...any)
}

// RetainLease 把「非终态退出、现场保留」的副本租约推到 now+Window（MISON-40 F3）。
//
// 为什么需要：blocked / 断线退出的 run 已从 daemon 的占用表里移除，之后的 GC 只按
// 「created_at 与目录 mtime 的较大者 + 保留窗口」判定。若窗口从副本创建时刻起算，
// --wall-timeout 大于 --gc-retention（或运维调小窗口）时，blocked 现场可能在人答复续跑之前
// 就被收掉——而 blocked 恰恰是「证据门没过、本地未推送工作还在」的状态，服务端 unit 仍记 active
// （internal/service/run.go 的口径是「blocked 不回收，人答复后续跑复用同一副本」）。
// 本函数把窗口起点改为「进入保留状态的时刻」。返回 applied=false 表示目录没有归属清单
// （不是我们的副本，什么都不做）。
func RetainLease(o RetainLeaseOptions) (bool, error) {
	if o.Window <= 0 {
		return false, errors.New("gc: 现场保留窗口必须为正")
	}
	root, err := ValidateRoot(o.Root)
	if err != nil {
		return false, err
	}
	dir, err := resolveTarget(root, o.Dir)
	if err != nil {
		return false, err
	}
	m, rerr := ReadManifest(dir)
	if rerr != nil {
		return false, rerr
	}
	if m == nil {
		return false, nil
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	ref := *m
	ref.LeaseUntil = now().UTC().Add(o.Window)
	if werr := WriteManifest(dir, ref); werr != nil {
		return false, werr
	}
	if o.Logf != nil {
		o.Logf("gc: 现场保留至 %s: %s（run=%s）", ref.LeaseUntil.Format(time.RFC3339), dir, m.RunID)
	}
	return true, nil
}

// ValidRunID 暴露 run/分区标识的目录名安全判定（daemon 侧建布局前复用同一口径）。
func ValidRunID(s string) bool { return validRunID(s) }

// RemoveCreatedUnit 清理 daemon 刚按 (root, partition, runID) 布局建出、但未能完成初始化的目录
// （prepareUnit 失败路径）：分区键必须通过 validRunID（拒绝 . / .. / 分隔符），路径由
// 校验过的片段拼接并复查越界；symlink 只删链接本身（不跟随）；解析 symlink 后越界则拒绝。
// 目录不存在视为成功（幂等）；顺带尝试删空的分区目录（非递归，删不掉就留着）。
//
// 归属证据（MISON-40 F1）：路径落在本 daemon 布局里不等于目录是本 daemon 建的——旧版本崩溃
// 留下的同名现场可能没有清单。只有「目录为空」或「带本 run 的合法清单」才递归删；两者都不满足
// 就返回错误（调用方落日志），绝不清空既有内容。
func RemoveCreatedUnit(root, partition, runID string) error {
	if !validRunID(runID) {
		return fmt.Errorf("gc: run 标识非法: %q", runID)
	}
	if partition != "" && !validRunID(partition) {
		return fmt.Errorf("gc: 分区键非法: %q", partition)
	}
	abs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return err
	}
	if real, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = real
	}
	dir := filepath.Join(abs, partition, runID)
	if !within(abs, dir) {
		return fmt.Errorf("gc: 清理路径越界: %s（根 %s）", dir, abs)
	}
	fi, lerr := os.Lstat(dir)
	switch {
	case lerr != nil:
		if errors.Is(lerr, os.ErrNotExist) {
			removeEmptyPartition(abs, partition)
			return nil
		}
		return lerr
	case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
		// symlink/非常规节点：可能指向外部或不是本 daemon 建的目录，只删链接本身。
		if rerr := os.Remove(dir); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		removeEmptyPartition(abs, partition)
		return nil
	}
	m, merr := ReadManifest(dir)
	if merr != nil {
		return fmt.Errorf("gc: 目录 %s 的归属清单无效，拒绝递归删除: %w", dir, merr)
	}
	owned := m != nil && m.RunID == runID
	entries, rerr := os.ReadDir(dir)
	empty := rerr == nil && len(entries) == 0
	if !owned && !empty {
		return fmt.Errorf("gc: 目录 %s 非空且没有本 run（%s）的归属清单，拒绝递归删除（可能是崩溃留下的现场）", dir, runID)
	}
	if real, rerr := filepath.EvalSymlinks(dir); rerr == nil && !within(abs, real) {
		return fmt.Errorf("gc: 待清理目录解析后越界，拒绝: %s -> %s", dir, real)
	}
	if rerr := os.RemoveAll(dir); rerr != nil {
		return rerr
	}
	// 旁车清单也要一起清掉，否则留一份指向已不存在目录的残账（Pass 会当 stale-manifest 收，
	// 但既然此刻在收尾同一个单元，没必要把垃圾留给下一轮）。
	if rerr := os.Remove(ManifestPath(dir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return rerr
	}
	removeEmptyPartition(abs, partition)
	return nil
}

func removeEmptyPartition(root, partition string) {
	if partition == "" {
		return
	}
	p := filepath.Join(root, partition)
	if entries, err := os.ReadDir(p); err == nil && len(entries) == 0 {
		_ = os.Remove(p)
	}
}

// ScanOnly 只是给调用方（如 daemon 日志摘要）用的计数格式化辅助：把一轮的结果压成一行。
func (r Report) Summary() string {
	return fmt.Sprintf("scanned=%d reclaimed=%d (worktrees=%d branches=%d dirs=%d) kept[active=%d leased=%d young=%d unmarked=%d invalid=%d] failed=%d",
		r.Scanned, r.Reclaimed, r.Worktrees, r.Branches, r.Dirs,
		r.KeptActive, r.KeptLeased, r.KeptYoung, r.KeptUnmarked, r.KeptInvalid, r.Failed)
}
