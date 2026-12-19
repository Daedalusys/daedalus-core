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

// createRoundDir creates this round's directory <RoundRoot>/<node>-<ts>; a rerun in the same second gets a numeric suffix.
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

// pruneRoundDirs keeps only the most recent keep round dirs for this node. Directory names
// end in a UTC timestamp, so lexicographic order is time order; other nodes' scenes are
// untouched. Prune failure does not affect the round — keeping a pile of old dirs is much
// lighter than stopping patrol because pruning failed.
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

// sortRoundDirs sorts by (timestamp, sequence). Plain lexicographic order puts same-second
// -10 before -2, so pruning would not delete the oldest batch first.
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

// roundDirKey extracts (timestamp, sequence) from a directory name that already passed isRoundDirName.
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

// isRoundDirName checks that name is really this node's round directory: <node>-<UTC timestamp>[-<sequence>].
// A plain string prefix is not enough — node A's id could be node B's id plus a suffix, and
// "A-" would swallow B's scene too and prune someone else's evidence.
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
