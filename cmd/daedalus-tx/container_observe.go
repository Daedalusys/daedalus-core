package main

// container_observe.go —— `container-observe` 子命令: 只读观测容器状态。
//
// 为什么需要它: 上层(tx MCP)按 kind 判定档位时, task / container 两类资源的
// 属性恒为「未知」(known=false), 命中属性未知闸门后恒落最严档(human), 每次变更
// 都要人批准。本子命令把「查不到」变成「查得到」—— 观测得到就 known=true。
//
// 它不做什么: 零副作用 —— 不建事务、不发任何变更动词(只 inspect)、不落盘、
// 不写审计链(证据层归消费侧); podman argv 直发, 绝不经过 sh -c。
// 退出码三分(容器级查不到 0 + known=true / 进程级故障 1 / 用法错 2)见 usage()。
//
// 观测命令绝不隐式改名: 容器名逐字透传给 podman, 观测 / 提议 / 执行必须吃
// 同一个字符串, 否则会出现「以为观测 A、实际改 B」。

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// containerObserveDoc 是 container-observe 的 stdout 契约(恰一份单行 JSON, 恰六键)。
// 键名即线上契约, 上层按此解析; known=false 的文档同样完整, 不省略任何键。
type containerObserveDoc struct {
	Container    string `json:"container"`
	Exists       bool   `json:"exists"`
	StateRunning bool   `json:"state_running"`
	Image        string `json:"image"`
	Status       string `json:"status"`
	Known        bool   `json:"known"`
}

// cmdContainerObserve 解析 --name, 一次 podman inspect 取齐存在性/运行态/镜像/状态,
// 打印观测文档。
func cmdContainerObserve(args []string, stdout, stderr io.Writer) int {
	rest, nameArg, ok := extractFlag(args, "--name", "--name 需要跟随非空 <name> 参数", stdout, stderr)
	if !ok {
		return exitUsage
	}
	if len(rest) != 0 {
		return failUsage(stdout, stderr,
			fmt.Sprintf("container-observe 不接受位置参数: %s", strings.Join(rest, " ")))
	}
	// 名称门复用写入面的 podmanNameGate(逐字同一道门, 错误串也逐字一致):
	// 观测面与写入面必须吃同一个名字集合, 否则会出现「观测得到 A、改的是 B」。
	if err := podmanNameGate(nameArg); err != nil {
		return failUsage(stdout, stderr, err.Error())
	}

	running, _, image, status, exists, err := observeContainerState(context.Background(), nameArg)
	if err != nil {
		// 进程级故障(podman 起不来 / socket 连不上): 这不是该容器的回答 ⇒ exit 1。
		return failRuntime(stdout, stderr,
			fmt.Sprintf("container-observe 观测失败: %s", err))
	}

	doc := containerObserveDoc{
		Container: nameArg,
		Exists:    exists,
		// 容器不存在是合法事实(不是观测失败): known 仍为 true, 上层据此知道
		//「容器确实不在场」而不是「属性未知」。
		Known: true,
	}
	if exists {
		doc.StateRunning = running
		doc.Image = image
		doc.Status = status
	}

	printJSON(stdout, doc)
	return exitOK
}
