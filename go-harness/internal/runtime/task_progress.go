package runtime

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type commandAttempt struct {
	task    string
	attempt int64
}

type liveTaskCommands struct {
	progress func() *harness.TaskCommandProgress
}

// The registration lives exactly as long as the worker's command backend.
// A stale attempt cannot remove a newer registration during cleanup.
func (s *Store) TrackTaskCommands(task string, attempt int64, progress func() *harness.TaskCommandProgress) func() {
	key := commandAttempt{task, attempt}
	live := &liveTaskCommands{progress: progress}
	s.taskCommands.Store(key, live)
	return func() { s.taskCommands.CompareAndDelete(key, live) }
}

// Only a standalone status question is answered here. Mixed requests and
// instructions keep their normal durable steering semantics.
const requestWords = `请问|麻烦|可以|能不能|能否|请|帮我|帮忙|告诉我|看看|看一下|看下|查看|检查一下|检查下|查一下|查下|查询|汇报一下|汇报|显示|更新一下|报一下`
const buildWords = `现在|当前|目前|最新|这个|这次|的|一下|后台|子智能体|子任务|任务|构建|编译|打包|项目|android|gradle|apk|安装包|包|产物`
const questionPrefix = `(?:(?:` + requestWords + "|" + buildWords + `)[\s，,]*)*`
const stageQuestion = `(?:进度|进展|状态|情况)(?:如何|怎么样了?|怎样了?|到哪了)?|(?:进行到|跑到|到|卡在)(?:哪(?:里|一步|个阶段)?|什么阶段)了?`
const completionQuestion = `(?:好|完|完成|结束|成功|出来)(?:了没(?:有)?|了吗|了么|没有|没)|(?:是否|是不是)(?:已经)?(?:完成|结束|成功)了?`
const progressSubject = `(?:` + stageQuestion + "|" + completionQuestion + `|怎么样了?|还在(?:跑|运行|构建|编译)吗|(?:跑|运行|构建|编译)多久了|多久了|还要多久|还有多久|有没有(?:新包|产物))`

var chineseProgressQuestion = regexp.MustCompile(`(?i)^` + questionPrefix + progressSubject + `(?:呢|呀|啊|吗|么)?$`)
var englishProgressQuestion = regexp.MustCompile(`(?i)^(?:(?:what(?:'s| is) |(?:check|show) )?(?:the |my )?(?:current )?(?:build |task )?(?:status|progress)|is (?:the |my )?(?:build|task) (?:done|finished|still running)|how(?:'s| is) (?:the |my )?build (?:going|doing)|are we done)$`)

func isProgressQuestion(text string) bool {
	text = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text), "？?。.！!"))
	if len(text) > 512 {
		return false
	}
	switch strings.ToLower(text) {
	case "/status", "/progress", "/进度":
		return true
	}
	return chineseProgressQuestion.MatchString(text) || englishProgressQuestion.MatchString(text)
}

func progressStatus(status string, chinese bool) string {
	if chinese {
		switch status {
		case "starting":
			return "正在启动"
		case "running":
			return "运行中"
		case "pending":
			return "排队中"
		case "waiting_input":
			return "等待输入"
		case "suspended":
			return "已暂停"
		case "completed":
			return "已完成"
		case "failed":
			return "已失败"
		case "cancelling":
			return "正在停止"
		case "cancelled", "canceled":
			return "已停止"
		case "uncertain":
			return "结束状态待确认"
		}
	}
	return status
}

func (s *Store) waitProgress(ctx context.Context, tx *sql.Tx, row executionRow, question string) (string, error) {
	zh := strings.ContainsFunc(question, func(r rune) bool { return r >= 0x3400 && r <= 0x9fff }) || strings.HasPrefix(question, "/")
	label := func(en, cn string) string {
		if zh {
			return cn
		}
		return en
	}
	seen := make(map[string]bool)
	var lines []string
	for _, wait := range row.Manifest.TaskWaits {
		id := wait.Wait.TaskID
		if seen[id] {
			continue
		}
		seen[id] = true
		if len(seen) > 8 {
			continue
		}
		var nodeID string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(json_extract(CAST(payload AS TEXT),'$.InvocationID'),''),'background/'||task_id)
 FROM harness_background_bindings WHERE task_id=?`, id).Scan(&nodeID); err != nil {
			return "", err
		}
		node, err := s.TaskTreeNodeTx(ctx, tx, row.State.SessionID, row.RootBudgetID, nodeID)
		if err != nil {
			return "", err
		}
		name := clipProgress(node.Description, 100)
		if name == "" {
			name = node.Role
		}
		if name == "" {
			name = id
		}
		lines = append(lines, fmt.Sprintf("%s · %s", name, progressStatus(node.Status, zh)))
		if p := node.Command; p != nil {
			elapsed := time.Since(p.StartedAt)
			if p.FinishedAt != nil {
				elapsed = p.FinishedAt.Sub(p.StartedAt)
			}
			lines = append(lines, fmt.Sprintf(label("Command %s · started %s · elapsed %s", "命令%s · 开始于 %s · 用时 %s"), progressStatus(string(p.State), zh), p.StartedAt.Local().Format("15:04:05 MST"), elapsed.Round(time.Second)))
			if p.LastOutputAt != nil && p.Tail != "" {
				lines = append(lines, fmt.Sprintf(label("Latest output (%s)\n%s", "最近输出（%s）\n%s"), p.LastOutputAt.Local().Format("15:04:05"), p.Tail))
			}
			if p.ExitCode != nil {
				lines = append(lines, fmt.Sprintf(label("Exit code %d", "退出码 %d"), *p.ExitCode))
			}
		} else if node.Status == "running" {
			lines = append(lines, label("The worker is active. No live command output is available.", "子智能体正在运行，目前没有可核实的构建输出。"))
		}
		if node.BlockedReason != "" {
			lines = append(lines, clipProgress(node.BlockedReason, 256))
		}
		if node.Result != nil {
			lines = append(lines, clipProgress(node.Result.Text, 460))
		}
		if len(node.Artifacts) > 0 {
			var names []string
			for _, a := range node.Artifacts[:min(len(node.Artifacts), 5)] {
				names = append(names, clipProgress(a.Name, 100))
			}
			lines = append(lines, label("Artifacts: ", "已登记产物：")+strings.Join(names, ", "))
		} else {
			lines = append(lines, label("No artifact registered for this task yet.", "该任务尚无已登记的产物。"))
		}
	}
	if len(seen) > 8 {
		lines = append(lines, fmt.Sprintf(label("%d more tasks", "另有 %d 个任务"), len(seen)-8))
	}
	return strings.Join(lines, "\n"), nil
}

func clipProgress(s string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return string(runes)
}
