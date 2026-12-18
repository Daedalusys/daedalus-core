package main

// task_set_exec.go —— task.set 的进程与文件助手层。
//
// task_set.go 负责三段生命周期的编排与校验; 本文件只做 timer 单元名归一化与
// is-enabled 观测两件机械事; systemctl 直发与文件读写复用 service_set_exec.go 既有助手
// (readUnitFileSnapshot / restoreUnitFile / systemctlUser / firstNonEmpty)——
// 守卫与解析继续走 unitguard.go。三个文件各守一摊, 互不越界。

import (
	"context"
	"fmt"
	"strings"
)

// normalizeTimerName 名称门(复用 unitguard.go 的 unitNamePattern, 字符类同一)
// + 隐式 .timer 后缀(已带则不重复追加)。service.set 的 normalizeUnitName 以
// .service 为默认后缀;本函数镜像其结构, 是 task.set 名称门唯一出口。
func normalizeTimerName(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid unit name: %q (仅允许单元名字符集)", name)
	}
	if strings.HasSuffix(name, ".timer") {
		return name, nil
	}
	return name + ".timer", nil
}

// observeUnitEnabledState argv 直发 `systemctl --user is-enabled <unit>`, 解析首行输出。
// service.set 与 task.set 共用: 两个适配器的 enabled 维度都靠它取回滚目标值。
//
// rc **不是**判据:`is-enabled` 对 disabled(实机实测 rc=1) / masked 等合法态
// 返回非 0 且 stdout 有单行值。只有拿不到 stdout(unit 不存在 / 进程无法启动 /
// 超时)才算观测失败。
func observeUnitEnabledState(ctx context.Context, unit string) (string, error) {
	res := systemctlUser(ctx, "is-enabled", unit)
	s := strings.TrimSpace(res.Stdout)
	if s == "" {
		return "", fmt.Errorf("is-enabled 观测失败: %s", firstNonEmpty(res.Error, res.Stderr))
	}
	// `is-enabled` 单行输出, 截首行去掉尾随空白。
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s, nil
}

// observeUnitEnabledStateForObserve 是 observeUnitEnabledState 的观测面变体:
// 把「进程级故障」与「查不到该单元」分开 —— 前者让调用方 fail-closed 退非零,
// 后者是合法观测结果(known=false + rc=0)。写入面(task.set / service.set)继续用
// observeUnitEnabledState: 那里两个错误都当失败。
func observeUnitEnabledStateForObserve(ctx context.Context, unit string) (state string, procFailed bool, err error) {
	res := systemctlUser(ctx, "is-enabled", unit)
	if res.Error != "" {
		return "", true, fmt.Errorf("is-enabled 观测失败: %s", res.Error)
	}
	s := strings.TrimSpace(res.Stdout)
	if s == "" {
		return "", false, fmt.Errorf("is-enabled 无输出(查不到该单元)")
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s, false, nil
}
