package main

// task_observe.go —— `task-observe` 子命令: 只读观测用户域 .timer 单元状态。
//
// 为什么需要它: 上层(tx MCP)按 kind 判定档位时, task / container 两类资源的
// 属性恒为「未知」(known=false), 命中属性未知闸门后恒落最严档(human), 每次变更
// 都要人批准。本子命令把「查不到」变成「查得到」—— 观测得到就 known=true。
//
// 它不做什么: 零副作用 —— 不建事务、不发任何变更动词、不落盘、不写审计链
// (证据层归消费侧); 只读 systemctl is-enabled, 绝不经过 sh -c。
// 退出码三分(单元级查不到 0 + known=false / 进程级故障 1 / 用法错 2)见 usage()。
//
// 观测命令绝不隐式补后缀: 只收 .timer, 观测 / 提议 / 执行必须吃同一个字符串,
// 否则会出现「以为观测 A、实际改 B」。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// taskObserveDoc 是 task-observe 的 stdout 契约(恰一份单行 JSON, 恰五键)。
// 键名即线上契约, 上层按此解析; known=false 的文档同样完整, 不省略任何键。
type taskObserveDoc struct {
	Timer          string `json:"timer"`
	EnabledState   string `json:"enabled_state"`
	UnitFileExists bool   `json:"unit_file_exists"`
	Enabled        bool   `json:"enabled"`
	Known          bool   `json:"known"`
}

// parseObserveTimer 校验 --name: 字符集沿用既有 unitNamePattern(与 task.set 同一道
// 名称门, 注入字符/路径分隔在拼 argv 之前即拒), 但**只接受 .timer 后缀**。
// 观测侧绝不静默补后缀或改名 —— 那样调用方以为观测的是 A、实际查的是 B。
// 故此处不调用 normalizeTimerName(它的隐式 .timer 语义属 task.set 的写入面)。
func parseObserveTimer(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid timer name: %q (仅允许单元名字符集)", name)
	}
	if !strings.HasSuffix(name, ".timer") {
		return "", fmt.Errorf("task-observe 只观测 .timer 单元, 收到 %q", name)
	}
	return name, nil // 原样回显: 合法的 .timer 单元名不做任何改写
}

// cmdTaskObserve 解析 --name 与可选 --unit-dir, 一次 is-enabled 取 enabled 维度,
// 再 stat 单元文件取 unit_file_exists 维度, 打印观测文档。
func cmdTaskObserve(args []string, stdout, stderr io.Writer) int {
	rest, nameArg, ok := extractFlag(args, "--name", "--name 需要跟随非空 <timer> 参数", stdout, stderr)
	if !ok {
		return exitUsage
	}
	rest, unitDir, ok := extractUnitDir(rest, stdout, stderr)
	if !ok {
		return exitUsage
	}
	timer, err := parseObserveTimer(nameArg)
	if err != nil {
		return failUsage(stdout, stderr, err.Error())
	}
	if len(rest) != 0 {
		return failUsage(stdout, stderr,
			fmt.Sprintf("task-observe 不接受位置参数: %s", strings.Join(rest, " ")))
	}

	ctx := withUnitDir(context.Background(), unitDir)

	doc := taskObserveDoc{Timer: timer, EnabledState: serviceObserveUnknown}
	// 状态维度: 「进程级故障」与「查不到该单元」必须分开 —— 前者退出码 1
	// (fail-closed, 半份观测比没有观测更危险), 后者是合法观测结果(退出码 0 +
	// known=false), 上层据此落最严档。
	stateKnown := false
	state, procFailed, err := observeUnitEnabledStateForObserve(ctx, timer)
	switch {
	case procFailed:
		return failRuntime(stdout, stderr,
			fmt.Sprintf("task-observe 观测失败: %s", err))
	case err != nil:
		fmt.Fprintf(stderr, "daedalus-tx: task-observe: %v, 按查不到处理\n", err)
	default:
		doc.EnabledState = state
		// enabled 口径复用 serviceObserveEnabledStates(同 systemd 词表), 不另立第三套。
		doc.Enabled = serviceObserveEnabledStates[state]
		stateKnown = true
	}

	// 单元文件维度: stat 出存在性。不存在是合法事实(exists=false), 不影响 known;
	// 读不出(如权限/IO 错误)才是观测失败 ⇒ known=false。
	statFailed := false
	path, err := resolveUnitFile(ctx, timer)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-tx: task-observe: 解析单元文件失败: %v, 按查不到处理\n", err)
		statFailed = true
	} else if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doc.UnitFileExists = false
		} else {
			fmt.Fprintf(stderr, "daedalus-tx: task-observe: 读取单元文件失败: %v, 按查不到处理\n", err)
			statFailed = true
		}
	} else {
		doc.UnitFileExists = true
	}
	doc.Known = stateKnown && !statFailed

	printJSON(stdout, doc)
	return exitOK
}
