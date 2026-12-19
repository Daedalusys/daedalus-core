// registry.go is the control plane's managed-node registry.
//
// One Node per line in <fleet root>/nodes.jsonl; writes do "read all → replace
// same node_id → temp file + os.Rename atomic replace" with mode 0600 (it
// carries cert fingerprints and is not readable by other users). node_id is the
// control plane's authoritative unique lookup key; agent_id is agent-reported
// reference data only.
//
// Identity and observation are split: nodes.jsonl holds identity only (declared
// fields + registration time), while last_seen refreshes go to an append-only
// seen.log (see seen.go), so markSeen no longer rewrites the whole table. The
// read side folds the sidecar onto the identity table, so Get/List still return
// the folded latest last_seen. Crash semantics: the identity table is atomically
// replaced and never lost; the un-fsynced last_seen may lose recent increments.
package fleet

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/dirs"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

const (
	// FleetDirEnv overrides the fleet root directory; the value must be absolute (relative or empty errors).
	FleetDirEnv = "DAEDALUS_FLEET_DIR"
	// FleetDirSystem is the in-image fleet root directory.
	FleetDirSystem = "/var/lib/daedalus/fleet"
	// FleetDirHomeRel is the $HOME fallback relative path.
	FleetDirHomeRel = ".local/share/daedalus/fleet"

	// nodesFileName is the registry file name.
	nodesFileName = "nodes.jsonl"
)

// Node is the control plane's outward shape for one managed node (node list
// renders it directly without further processing).
type Node struct {
	NodeID           string                   `json:"node_id"`
	AgentID          string                   `json:"agent_id"`
	Kind             objectmodel.MachineKind  `json:"kind"`
	Addr             string                   `json:"addr"`
	Distro           string                   `json:"distro"`
	DistroVersion    string                   `json:"distro_version"`
	Kernel           string                   `json:"kernel"`
	Arch             string                   `json:"arch"`
	Hostname         string                   `json:"hostname"`
	AgentVersion     string                   `json:"agent_version"`
	SnapshotCap      string                   `json:"snapshot_capability"`
	SupportLevel     objectmodel.SupportLevel `json:"support_level"`
	CertFingerprint  string                   `json:"cert_fingerprint"`
	RegisteredAtUnix int64                    `json:"registered_at_unix"`
	LastSeenUnix     int64                    `json:"last_seen_unix"`
}

// Registry is a handle to the node registry: it holds the resolved fleet root.
type Registry struct {
	root string
}

// OpenRegistry resolves the fleet root (env → system probe → $HOME fallback);
// relative paths fail closed.
func OpenRegistry() (*Registry, error) {
	root, err := dirs.Dir(FleetDirEnv, FleetDirSystem, FleetDirHomeRel)
	if err != nil {
		return nil, fmt.Errorf("fleet: 解析 fleet 根目录失败: %w", err)
	}
	return &Registry{root: root}, nil
}

// Root returns the resolved fleet root (plan run records and the registry share
// this root).
func (r *Registry) Root() string {
	return r.root
}

// path returns the registry file path.
func (r *Registry) path() string {
	return filepath.Join(r.root, nodesFileName)
}

// Put writes or overwrites a node: same node_id, last writer wins; the whole
// table is atomically replaced, never appended line-wise. Before writing, the
// observation sidecar is folded into the identity table and cleared afterwards —
// the folded last_seen is already part of the identity table, and keeping the
// sidecar would only make the next read fold it again.
func (r *Registry) Put(n Node) error {
	if n.NodeID == "" {
		return fmt.Errorf("fleet: Node.NodeID 为空:注册表以 node_id 为唯一键")
	}
	existing, err := r.load()
	if err != nil {
		return err
	}
	replaced := false
	for i := range existing {
		if existing[i].NodeID == n.NodeID {
			existing[i] = n
			replaced = true
			break
		}
	}
	if !replaced {
		existing = append(existing, n)
	}
	if err := r.store(existing); err != nil {
		return err
	}
	return r.resetSeen()
}

// Get looks up a node; unregistered returns ok=false with a nil err (callers
// distinguish via ok, not err).
func (r *Registry) Get(nodeID string) (Node, bool, error) {
	all, err := r.load()
	if err != nil {
		return Node{}, false, err
	}
	for _, n := range all {
		if n.NodeID == nodeID {
			return n, true, nil
		}
	}
	return Node{}, false, nil
}

// List returns all nodes sorted by node_id ascending (independent of write
// order); an empty registry returns an empty slice, not nil (downstream consumes
// it as an array).
func (r *Registry) List() ([]Node, error) {
	all, err := r.load()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b Node) int { return strings.Compare(a.NodeID, b.NodeID) })
	return all, nil
}

// Delete removes a node's row (an old row must disappear after a node_id
// rotation, otherwise one machine leaves two registry entries). Deleting a
// missing node errors — silent success would mask a rotation bug.
func (r *Registry) Delete(nodeID string) error {
	all, err := r.load()
	if err != nil {
		return err
	}
	out := make([]Node, 0, len(all))
	found := false
	for _, n := range all {
		if n.NodeID == nodeID {
			found = true
			continue
		}
		out = append(out, n)
	}
	if !found {
		return fmt.Errorf("fleet: 节点 %s 不存在,无法删除", nodeID)
	}
	if err := r.store(out); err != nil {
		return err
	}
	return r.resetSeen()
}

// MarkSeen appends a last_seen observation; an unregistered node errors (no
// invented rows).
//
// The identity table is not touched at all: observations go to an append-only
// sidecar (see seen.go), so markSeen is an O(1) append instead of a full
// read-modify-write. A crash may lose recent observations (the sidecar does not
// fsync), but node identity is unaffected.
//
// Reading the identity table here serves only the "unregistered check" (pure
// read, no fsync): reducing this O(n) cost further would require an in-memory
// index / write-behind, which changes the "what does a crash lose" answer and is
// not done opportunistically on this path.
func (r *Registry) MarkSeen(nodeID string, unix int64) error {
	// The identity table is read only for the "unregistered check"; observations do not land in it.
	all, err := r.loadBase()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(all, func(n Node) bool { return n.NodeID == nodeID }) {
		return fmt.Errorf("fleet: 节点 %s 未注册,无法更新 last_seen", nodeID)
	}
	if err := r.appendSeen(nodeID, unix); err != nil {
		return err
	}
	return r.compactSeenIfNeeded(all)
}

// markSeenKnown appends a last_seen observation without reading the identity table.
//
// Contract: the caller must already hold an identity-table snapshot (all) and
// must have verified that nodeID is registered. MarkSeen's "unregistered must
// error" is the public fail-fast boundary (anyone can call it, so it reads the
// table itself); the hot-path caller (Scheduler.Run) already verified every
// machine during one List() before the batch started, so replaying the whole
// table is pure duplicate work — a Plan has 2n markSeen calls, each replaying n
// identity rows, which adds up to quadratic (issue #184).
//
// Observation semantics are unchanged: appends do not fsync (a crash loses only
// recent last_seen values), line count over the threshold still compacts to one
// row per observed node, and compaction still replaces atomically.
func (r *Registry) markSeenKnown(nodeID string, unix int64, all []Node) error {
	if err := r.appendSeen(nodeID, unix); err != nil {
		return err
	}
	return r.compactSeenIfNeeded(all)
}

// compactSeenIfNeeded counts lines and compacts only when the sidecar's byte
// size reaches the compaction threshold.
//
// Each line is at least 1 byte ⇒ lines ≤ bytes, so size < threshold implies
// lines < threshold and compaction cannot trigger. The hot path therefore costs
// one Stat instead of reading the whole sidecar to count lines; when compaction
// is actually due it still goes through compactSeen (same threshold rule, same
// atomic replace).
func (r *Registry) compactSeenIfNeeded(all []Node) error {
	info, err := os.Stat(r.seenPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("fleet: 读取观测侧车 %s 失败: %w", r.seenPath(), err)
	}
	if info.Size() < int64(r.seenCompactThreshold(len(all))) {
		return nil
	}
	return r.compactSeen(all)
}

// load reads all registry nodes (identity table + folded observations); a
// missing file is an empty registry (a valid initial state).
func (r *Registry) load() ([]Node, error) {
	all, err := r.loadBase()
	if err != nil {
		return nil, err
	}
	return r.foldSeen(all)
}

// loadBase reads the identity table only (without folding observations): write
// paths use it to read rows to modify, read paths fold via load.
func (r *Registry) loadBase() ([]Node, error) {
	f, err := os.Open(r.path())
	if err != nil {
		if os.IsNotExist(err) {
			return []Node{}, nil
		}
		return nil, fmt.Errorf("fleet: 读取注册表 %s 失败: %w", r.path(), err)
	}
	defer f.Close()

	out := []Node{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var n Node
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			return nil, fmt.Errorf("fleet: 注册表 %s 第 %d 行非法: %w", r.path(), line, err)
		}
		out = append(out, n)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("fleet: 读取注册表 %s 失败: %w", r.path(), err)
	}
	return out, nil
}

// store atomically writes the whole registry: temp file in the same directory →
// fsync → rename over the target.
func (r *Registry) store(nodes []Node) error {
	if err := os.MkdirAll(r.root, 0o755); err != nil {
		return fmt.Errorf("fleet: 建 fleet 根目录 %s 失败: %w", r.root, err)
	}
	tmp, err := os.CreateTemp(r.root, ".nodes-*.tmp")
	if err != nil {
		return fmt.Errorf("fleet: 建注册表临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	w := bufio.NewWriter(tmp)
	for _, n := range nodes {
		b, err := json.Marshal(n)
		if err != nil {
			tmp.Close()
			return fmt.Errorf("fleet: 序列化节点 %s 失败: %w", n.NodeID, err)
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			tmp.Close()
			return fmt.Errorf("fleet: 写注册表失败: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return fmt.Errorf("fleet: 刷注册表失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("fleet: 同步注册表失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("fleet: 关闭注册表临时文件失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("fleet: 设置注册表权限失败: %w", err)
	}
	if err := os.Rename(tmpName, r.path()); err != nil {
		return fmt.Errorf("fleet: 原子替换注册表失败: %w", err)
	}
	return nil
}
