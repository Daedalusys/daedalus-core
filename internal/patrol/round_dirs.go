// round_dirs.go creates, prunes, and sorts per-round directories under the round root.
package patrol

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// createRoundDir 建本轮目录 <RoundRoot>/<node>-<ts>;同一秒重跑时加序号后缀。
func (r *Runner) createRoundDir() (string, error) {
	if err := os.MkdirAll(r.Config.RoundRoot, roundDirMode); err != nil {
		return "", fmt.Errorf("创建轮次目录根 %s 失败: %w", r.Config.RoundRoot, err)
	}
	base := filepath.Join(r.Config.RoundRoot, r.Config.NodeID+"-"+r.now().UTC().Format(roundTimeLayout))
	for i := 0; i < roundDirAttempts; i++ {
		dir := base
		if i > 0 {
			dir = fmt.Sprintf("%s-%d", base, i+1)
		}
		err := os.Mkdir(dir, roundDirMode)
		if err == nil {
			pruneRoundDirs(r.Config.RoundRoot, r.Config.NodeID, roundKeep)
			return dir, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("创建轮次目录 %s 失败: %w", dir, err)
		}
	}
	return "", fmt.Errorf("轮次目录 %s 已存在且加序号仍冲突", base)
}

// pruneRoundDirs 只保留最近 keep 个本节点的轮次目录。目录名以 UTC 时间戳结尾,
// 字典序即时间序;别的节点的现场不碰。清理失败不影响本轮 —— 留一堆旧目录比
// 因为清理失败停掉巡检轻得多。
func pruneRoundDirs(root, nodeID string, keep int) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && isRoundDirName(e.Name(), nodeID) {
			names = append(names, e.Name())
		}
	}
	if len(names) <= keep {
		return
	}
	sortRoundDirs(names)
	for _, name := range names[:len(names)-keep] {
		_ = os.RemoveAll(filepath.Join(root, name))
	}
}

// sortRoundDirs 按 (时间戳, 序号) 排序。纯字典序会把同秒的 -10 排到 -2 前面,
// 清理时先删掉的就不是最旧的那批。
func sortRoundDirs(names []string) {
	slices.SortFunc(names, func(a, b string) int {
		ta, sa := roundDirKey(a)
		tb, sb := roundDirKey(b)
		if c := strings.Compare(ta, tb); c != 0 {
			return c
		}
		return cmp.Compare(sa, sb)
	})
}

// roundDirKey 从已通过 isRoundDirName 的目录名里取 (时间戳, 序号)。
func roundDirKey(name string) (string, int) {
	rest, seq := name, 1
	if i := strings.LastIndexByte(rest, '-'); i >= 0 {
		if n, err := strconv.Atoi(rest[i+1:]); err == nil {
			seq, rest = n, rest[:i]
		}
	}
	if len(rest) < len("20060102T150405Z") {
		return rest, seq
	}
	return rest[len(rest)-len("20060102T150405Z"):], seq
}

// isRoundDirName 核对 name 是否真是本节点的轮次目录:<node>-<UTC 时间戳>[-<序号>]。
// 只看字符串前缀不够 —— 节点 A 的 id 可能是节点 B 的 id 加一段后缀,
// 「A-」会连 B 的现场一起算进来,清理时就把别人的证据删了。
func isRoundDirName(name, nodeID string) bool {
	rest, ok := strings.CutPrefix(name, nodeID+"-")
	if !ok {
		return false
	}
	const stampLen = len("20060102T150405")
	if len(rest) < stampLen+1 || rest[stampLen] != 'Z' {
		return false
	}
	if _, err := time.Parse("20060102T150405", rest[:stampLen]); err != nil {
		return false
	}
	tail := rest[stampLen+1:]
	if tail == "" {
		return true
	}
	seq, ok := strings.CutPrefix(tail, "-")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(seq)
	return err == nil && n >= 2 && n <= roundDirAttempts
}
