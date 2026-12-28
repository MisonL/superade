package daemon

// MISON-43：run 成功收尾后的投递步骤——push 分支 + 上报 pr.created。
//
// 分工（SPEC-P1-03 §2/§4 的可信源口径）：
//   - daemon 负责把 run 分支推到远端（工作副本用本机 git 凭据，分支名带 run 标识，
//     绝不推主分支），并把 PR 身份经 WS pr.created 帧上报——帧进转录流占 seq、带
//     lease_epoch，服务端按围栏与去重受理。
//   - PR 信息由 harness 在工作副本写结构化交接文件 .superade/pr.json（run.start
//     执行约束里声明的契约）。文件内容按外部输入处理：尺寸有界、字段逐个校验，
//     校验不过留痕跳过——伪造的 head/编号在 run.done 的证据门与状态读回处自然露馅，
//     daemon 与这里都不给它第二次机会。
//   - 失败一律可见不静默：无远端 / push 失败 / 文件非法都进转录事件与 daemon 日志，
//     但不阻断 run.done——结论照常上报，核验该拒的由服务端拒。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/superade/superade/internal/daemon/gc"
	"github.com/superade/superade/internal/daemon/protocol"
)

// prReportFile 是工作副本里的 PR 交接文件（相对 workdir 根的固定路径，不接受
// 绝对路径/软链穿越：读之前逐段核对目录项不是 symlink）。
const prReportFile = ".superade/pr.json"

// prReportMaxBytes 是交接文件大小上限（远小于事件上限，防御性有界）。
const prReportMaxBytes = 4 * 1024

// prReport 是交接文件的白名单结构（未知字段报错：契约漂移当场显式，不静默兼容）。
type prReport struct {
	Provider string `json:"provider,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Number   int64  `json:"number,omitempty"`
	URL      string `json:"url"`
	HeadSHA  string `json:"head_sha"`
	BaseSHA  string `json:"base_sha,omitempty"`
	Title    string `json:"title,omitempty"`
}

func (r prReport) validate() error {
	if err := parseHTTPURL(r.URL); err != nil {
		return err
	}
	if !isSHALike(r.HeadSHA) {
		return errors.New("head_sha 不是 7~64 位十六进制")
	}
	if r.Number < 0 {
		return errors.New("number 不能为负")
	}
	return nil
}

// deliverPRReport 在 run.done 上报之前执行 push + pr.created 上报。
// emit 把过程事实写进转录流（kind=push / pr_created / pr_report），与主流程共用
// 同一个 seq 源；上报失败不重试到死——服务端未确认时 REST 登记路径仍然可用，
// 这里把失败喊出来就够了。
func (c *Client) deliverPRReport(ctx context.Context, rh *runHandle, emit func(kind, text string), headSHA string) {
	if strings.TrimSpace(headSHA) == "" {
		c.log.Printf("daemon: run %s 无本地 head（非 git 工作副本？），跳过投递步骤", rh.runID)
		return
	}
	branch := gc.RunBranch(rh.runID)

	// 1) push run 分支。
	pushOut, pushErr := c.pushRunBranch(ctx, rh.workdir, branch)
	switch {
	case pushErr == nil:
		emit("push", fmt.Sprintf("run 分支已推送：%s（%s）", branch, pushOut))
	case errors.Is(pushErr, errNoRemote):
		emit("push", "无远端 origin（代码不出本机场景），跳过 push；PR 上报仅在交接文件存在时进行")
		c.log.Printf("daemon: run %s 工作目录无远端 origin，跳过 push", rh.runID)
	default:
		emit("push", fmt.Sprintf("push 失败（不阻断结论上报，证据门会如实拒绝）：%s", clip(pushOut, 300)))
		c.log.Printf("daemon: run %s push 失败: %v: %s", rh.runID, pushErr, clip(pushOut, 300))
	}

	// 2) 读交接文件并上报 pr.created。
	rep, found, ferr := readPRReport(rh.workdir)
	if ferr != nil {
		emit("pr_report", fmt.Sprintf("PR 交接文件无效，已跳过上报：%v", ferr))
		c.log.Printf("daemon: run %s pr.json 无效: %v", rh.runID, ferr)
		return
	}
	if !found {
		c.log.Printf("daemon: run %s 无 PR 交接文件（REST 登记路径仍可用），跳过 pr.created", rh.runID)
		return
	}
	pctx, pcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer pcancel()
	env, err := c.callWithReconnect(pctx, protocol.TypePRCreated, protocol.PRCreateMsg{
		RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Seq: rh.seq.Add(1),
		Provider: rep.Provider, Repo: rep.Repo, Number: rep.Number,
		URL: rep.URL, HeadSHA: rep.HeadSHA, BaseSHA: rep.BaseSHA, Title: rep.Title,
	})
	if err != nil {
		emit("pr_created", fmt.Sprintf("pr.created 上报失败（服务端未接通该 PR；可 REST 补登记）：%v", err))
		c.log.Printf("daemon: run %s pr.created 上报失败: %v", rh.runID, err)
		return
	}
	var ack protocol.PRCreatedAckData
	_ = json.Unmarshal(env.Payload, &ack)
	emit("pr_created", fmt.Sprintf("pr.created 已受理：PR !%d %s（gate=%s, 评审=%s）",
		ack.Number, ack.URL, ack.GateClass, ack.GateRequest))
	c.log.Printf("daemon: run %s 的 PR !%d 已上报并被服务端登记（replayed=%v）", rh.runID, ack.Number, ack.Replayed)
}

// errNoRemote 区分"没有远端"与"推送失败"：前者是代码不出本机的正常形态，
// 不该按失败刷转录事件。
var errNoRemote = errors.New("daemon: no remote origin")

func (c *Client) pushRunBranch(ctx context.Context, workdir, branch string) (string, error) {
	if workdir == "" {
		return "", errNoRemote
	}
	if out, err := c.gitRun(ctx, workdir, "remote", "get-url", "origin"); err != nil {
		return out, errNoRemote
	}
	out, err := c.gitRun(ctx, workdir, "push", "origin", "HEAD:refs/heads/"+branch)
	if err != nil {
		return out, fmt.Errorf("git push: %w", err)
	}
	return firstLine(out), nil
}

// readPRReport 有界读取并校验交接文件。路径要求：workdir 存在、目录链不含 symlink
// （防 .superade 被替换成指向 workdir 外文件的软链）。
func readPRReport(workdir string) (prReport, bool, error) {
	if strings.TrimSpace(workdir) == "" {
		return prReport{}, false, nil
	}
	root, err := filepath.Abs(workdir)
	if err != nil {
		return prReport{}, false, err
	}
	dirPart := filepath.Join(root, ".superade")
	if fi, serr := os.Lstat(dirPart); serr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return prReport{}, true, errors.New(".superade 是 symlink，拒绝读取")
	}
	path := filepath.Join(dirPart, "pr.json")
	if fi, serr := os.Lstat(path); serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return prReport{}, false, nil
		}
		return prReport{}, true, serr
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return prReport{}, true, errors.New("pr.json 是 symlink，拒绝读取")
	} else if fi.Size() > prReportMaxBytes {
		return prReport{}, true, fmt.Errorf("pr.json 超过 %d 字节上限", prReportMaxBytes)
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return prReport{}, true, rerr
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var rep prReport
	if derr := dec.Decode(&rep); derr != nil {
		return prReport{}, true, fmt.Errorf("JSON 解析失败: %w", derr)
	}
	if verr := rep.validate(); verr != nil {
		return prReport{}, true, verr
	}
	rep.URL = strings.TrimSpace(rep.URL)
	rep.HeadSHA = strings.ToLower(strings.TrimSpace(rep.HeadSHA))
	return rep, true, nil
}

// parseHTTPURL / isSHALike 与 service 侧的受理校验同口径（两端各自有界校验，
// daemon 不替服务端"预洗"数据，但绝不把明显垃圾塞进上报帧）。
func parseHTTPURL(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return errors.New("必填 url 为空")
	}
	if !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
		return errors.New("必须是 http(s) 绝对地址")
	}
	rest := v[strings.Index(v, "://")+3:]
	if rest == "" || strings.ContainsAny(rest, " \t\n") {
		return errors.New("host 段非法")
	}
	return nil
}

func isSHALike(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) < 7 || len(v) > 64 {
		return false
	}
	for _, ch := range v {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}
