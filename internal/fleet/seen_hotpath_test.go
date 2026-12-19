package fleet

// This file pins issue #184's hot-path contract: markSeenKnown assumes the caller
// already holds an identity-table snapshot and verified node registration, so it
// NEVER replays nodes.jsonl; it must still keep all observation-sidecar semantics
// — append, compaction at the last_seen threshold, atomic replace on compaction.
//
// The criterion falsifies via "identity table written as invalid JSON": if the hot
// path really reads the table, it must error.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSeen_MarkSeenKnownSkipsIdentityTableRead is the core criterion: when the
// identity table is unparseable, MarkSeen (with the unregistered check) must
// error while markSeenKnown must succeed and append a line as usual — proving the
// hot path never opens nodes.jsonl.
func TestSeen_MarkSeenKnownSkipsIdentityTableRead(t *testing.T) {
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	// The identity-table snapshot the caller already holds (List's result in Run).
	all := []Node{testNode("n1")}
	if err := os.WriteFile(r.path(), []byte("{这不是合法 JSON}\n"), 0o600); err != nil {
		t.Fatalf("写非法身份表: %v", err)
	}

	if err := r.MarkSeen("n1", 1700000500); err == nil {
		t.Fatal("MarkSeen 仍须读身份表做未注册校验,非法表必须报错")
	}
	if err := r.markSeenKnown("n1", 1700000500, all); err != nil {
		t.Fatalf("markSeenKnown 不得读身份表, got %v", err)
	}
	if got := lineCount(t, r.seenPath()); got != 1 {
		t.Errorf("seen.log 行数 = %d, want 1(热路径照常追加一条观测)", got)
	}
}

// TestSeen_MarkSeenKnownDoesNotValidateRegistration pins the contract's other
// half: the caller already verified, so the hot path does not re-verify — an
// unregistered id does not error and appends a line as usual. Also confirms the
// read side still refuses to resurrect unknown nodes (strange ids in the sidecar
// never become identity rows).
func TestSeen_MarkSeenKnownDoesNotValidateRegistration(t *testing.T) {
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	if err := r.Put(testNode("n1")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	all, err := r.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if err := r.markSeenKnown("ghost", 1700000500, all); err != nil {
		t.Fatalf("markSeenKnown 不做未注册校验, got %v", err)
	}
	if got := lineCount(t, r.seenPath()); got != 1 {
		t.Errorf("seen.log 行数 = %d, want 1", got)
	}
	if _, ok, err := r.Get("ghost"); err != nil || ok {
		t.Errorf("侧车里的陌生 id 不得让节点复活: ok=%v err=%v", ok, err)
	}
	list, err := r.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].NodeID != "n1" {
		t.Errorf("身份表 = %+v, want 只剩 n1", list)
	}
}

// TestSeen_HotPathCompactionStillTriggers pins that the hot path keeps compaction:
// after repeated markSeenKnown appends cross the threshold, the sidecar still
// shrinks to one line per observed node, keeps the last observation, and the
// replace stays atomic (every line parses, no temp files left).
func TestSeen_HotPathCompactionStillTriggers(t *testing.T) {
	root := t.TempDir()
	t.Setenv(FleetDirEnv, root)
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	ids := []string{"n1", "n2"}
	for _, id := range ids {
		if err := r.Put(testNode(id)); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
	}
	all, err := r.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	threshold := r.seenCompactThreshold(len(all))
	last := make(map[string]int64, len(ids))
	for i := 0; i <= threshold; i++ {
		id := ids[i%len(ids)]
		v := int64(1700000000 + i)
		if err := r.markSeenKnown(id, v, all); err != nil {
			t.Fatalf("第 %d 次 markSeenKnown(%s): %v", i, id, err)
		}
		last[id] = v
	}

	if got, want := lineCount(t, r.seenPath()), len(ids); got > want {
		t.Errorf("压实后 seen.log 行数 = %d, want <= %d", got, want)
	}
	for _, id := range ids {
		got, ok, err := r.Get(id)
		if err != nil || !ok {
			t.Fatalf("Get %s: ok=%v err=%v", id, ok, err)
		}
		if got.LastSeenUnix != last[id] {
			t.Errorf("%s 的 LastSeenUnix = %d, want %d(压实不得丢最后一次观测)",
				id, got.LastSeenUnix, last[id])
		}
	}

	raw, err := os.ReadFile(r.seenPath())
	if err != nil {
		t.Fatalf("读侧车: %v", err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e seenEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("压实后第 %d 行不可解析(%v): %q", i+1, err, line)
		}
	}
	leftovers, err := filepath.Glob(filepath.Join(root, ".seen-*.tmp"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(leftovers) != 0 {
		t.Errorf("根目录残留压实临时文件: %v", leftovers)
	}
}
