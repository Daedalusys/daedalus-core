// Transaction (tx) lifecycle and journal primitives.
//
// Responsibility boundary (division of labour with consumers):
//   - This package only does the state machine, persistence and rollback plan
//     generation; it executes no adapter actions (service.set snapshot/apply/
//     rollback live on the adapter side), writes no audit entries (owned by the
//     daedalus-tx CLI), does no network I/O and spawns no child processes.
//   - The daedalus-tx CLI consumes this package's Begin/Load/Append/Mark*/
//     BuildRollbackPlan; the JSON shapes (OpResult four keys, Step six keys,
//     Transaction five keys) are wire contracts locked for JSON consumers —
//     changing them breaks downstream parsing.
//
// Persistence model: one JSON file per transaction at `<root>/<tx-id>.json`; root
// is resolved by daedalus-sdk/dirs.TxRoot() (env DAEDALUS_TX_DIR →
// /var/lib/daedalus/tx → $HOME/.local/share/daedalus/tx) and this package never
// duplicates any path literal. The whole Transaction serializes to one JSON
// document and is rewritten as a whole under flock(LOCK_EX) (mirroring audit.go's
// locking discipline: open O_RDWR|O_CREATE → LOCK_EX → defer registered after
// Close so LIFO releases LOCK_UN before Close, keeping chained writes race-free
// and the file content always a complete document, never a torn partial).
//
// Compare-and-swap (CAS) on write-back: after taking the lock, re-read the file and
// byte-compare it with the in-memory baseline (the full text of the last successful
// read/write); any mismatch is ErrConcurrentModify and **refuses to write**. flock
// only serializes the instant of the write; without CAS two processes each Load an
// old snapshot and the later writer overwrites the former (read-modify-write lost
// update), and invalid state-machine transitions would only be checked against
// stale in-memory state. A missing baseline (first save after in-memory
// construction) is refused too — there is no proof the on-disk document was not
// modified by another process.
//
// Path safety (three defenses in order):
//  1. Shape gate: tx-id must match ^[a-f0-9]{16}$ (crypto/rand 8 bytes lowercase hex).
//     Begin uses its own generator plus the same regex self-check (defense in depth:
//     even a broken generator is still caught by the regex); Load/journalPath run
//     CLI-supplied arbitrary ids through the same gate and **only after passing is
//     filepath.Join allowed to build the path** — `../`, absolute paths, null bytes
//     and uppercase hex are rejected before concatenation, and the regex itself
//     excludes any path separator.
//  2. realpath containment gate: the journal file's realpath must lie under root's
//     realpath (directory components byte-equal). Asserted before writing/reading;
//     never trust the literal join result: a root swapped through a symlink or an
//     existing log file replaced by a symlink pointing outside is rejected here,
//     before any filesystem write.
//  3. Filename uniqueness gate: Begin creates the log with O_CREATE|O_EXCL (a second
//     create with the same id → ErrAlreadyExists, never overwrite an existing tx);
//     combined with a 16-hex-digit random id this keeps collision probability below
//     any practical attack window.
package tx

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/Daedalusys/daedalus-sdk/dirs"
)

// Status is the transaction lifecycle state; lowercase wire tokens are byte-identical
// to JSON consumers.
type Status string

// The full status set. Semantics:
//   - proposed   : initial state after Begin, may still Append; no side effects yet.
//   - applying   : apply in progress (steps frozen; only transitions to applied/failed allowed).
//   - applied    : all steps succeeded; rollback plan is frozen, only legal move is rolled_back.
//   - rolled_back: rollback plan executed, terminal.
//   - failed     : a step failed during applying (or abandoned during proposed), terminal.
const (
	StatusProposed   Status = "proposed"
	StatusApplying   Status = "applying"
	StatusApplied    Status = "applied"
	StatusRolledBack Status = "rolled_back"
	StatusFailed     Status = "failed"
)

// State transition table (single authority; new states must also update this table
// and the full-table test in tx_test):
//
//	from \ to      applying  applied  rolled_back  failed
//	proposed         ✔        ✘        ✘          ✔   (proposed→failed = abandon before apply)
//	applying         ✘        ✔        ✘          ✔   (a step failed)
//	applied          ✘        ✘        ✔          ✘   (rollback)
//	rolled_back      ✘        ✘        ✘          ✘   (terminal)
//	failed           ✘        ✘        ✘          ✘   (terminal)
//
// Any transition outside the table (including MarkApplied skipping applying) is ErrInvalidTransition.
var legalTransitions = map[Status]map[Status]bool{
	StatusProposed: {StatusApplying: true, StatusFailed: true},
	StatusApplying: {StatusApplied: true, StatusFailed: true},
	StatusApplied:  {StatusRolledBack: true},
}

// Sentinel errors: the CLI uses errors.Is to map exit codes (invalid id → exit 2
// usage error; not found → exit 1; invalid transition / concurrent conflict / corrupt
// journal → exit 1, all state conflicts).
var (
	// ErrInvalidID means tx-id failed the ^[a-f0-9]{16}$ shape gate (path safety defense 1).
	ErrInvalidID = errors.New("tx: 事务 ID 非法")
	// ErrNotFound means the log file does not exist (CLI reports "transaction <id> not found").
	ErrNotFound = errors.New("tx: 事务日志不存在")
	// ErrAlreadyExists means a log with the same id already exists (Begin idempotency defense: never overwrite).
	ErrAlreadyExists = errors.New("tx: 事务日志已存在")
	// ErrInvalidTransition means the transition is not in the state transition table.
	ErrInvalidTransition = errors.New("tx: 非法状态迁移")
	// ErrConcurrentModify means the on-disk log was rewritten by another process (byte
	// comparison after locked re-read failed) and this write-back is refused; callers
	// must Load the latest document before deciding and must never assume they still hold
	// authoritative write ownership.
	ErrConcurrentModify = errors.New("tx: 事务日志已被并发修改")
	// ErrJournalCorrupt means the on-disk document was empty or unparseable on locked
	// re-read (torn/manual edit/truncated); fail-closed and never overwrite.
	ErrJournalCorrupt = errors.New("tx: 事务日志内容损坏")
)

// txIDPattern locks the tx-id shape: crypto/rand 8 bytes → 16 lowercase hex digits.
// The regex also excludes `/`, `\`, null bytes, `..`, uppercase and extra prefix
// characters — journalPath runs this gate before concatenating any path.
var txIDPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

// journalFileMode is the log file mode, consistent with the audit log convention
// (content is not secret, 0644).
const journalFileMode = 0o644

// OpResult is the normalized step execution result; JSON keys are the wire contract
// (integration tests assert OpResult.returncode; copilot exec.ts parses returncode/error).
type OpResult struct {
	Returncode int    `json:"returncode"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Step is one adapter step in a transaction. Args/BeforeState/AfterState belong to
// the adapter domain (the tx layer does not interpret them, only persists and orders
// them); Append sets Index to the current step count.
type Step struct {
	Index       int             `json:"index"`
	Adapter     string          `json:"adapter"`
	Args        json.RawMessage `json:"args,omitempty"`
	BeforeState json.RawMessage `json:"before_state,omitempty"`
	AfterState  json.RawMessage `json:"after_state,omitempty"`
	// OpResult is always emitted (no omitzero): a proposed-but-unexecuted step appears
	// as {"returncode":0}, so consumers can rely on the op_result key always existing.
	OpResult OpResult `json:"op_result"`
}

// RollbackPlan is the reverse-order set of rollback steps; generation rules are in rollback.go.
type RollbackPlan struct {
	Steps []Step `json:"steps,omitempty"`
}

// Transaction is the full in-memory state of a transaction; serialized it is the
// entire log file (the five JSON keys are the wire contract of the status
// subcommand). Unexported fields (journalPath/mutex) are not serialized.
type Transaction struct {
	ID           string       `json:"id"`
	CreatedAt    time.Time    `json:"created_at"`
	Status       Status       `json:"status"`
	Steps        []Step       `json:"steps,omitempty"`
	RollbackPlan RollbackPlan `json:"rollback_plan"`

	// journalPath is the log path fixed at construction time (already past the three path-safety gates).
	journalPath string
	// diskDoc is the CAS baseline: the byte-for-byte full log text from the last
	// successful read (Load) or write (create/save). nil = no baseline yet, in which
	// case save refuses to write. Only touched while holding t.mu.
	diskDoc []byte
	// mu serializes concurrent Append/Mark* on the same *Transaction within a process
	// (cross-process is covered by flock + diskDoc).
	mu sync.Mutex
}

// Begin creates a new transaction: random id (regex self-check) → resolve log root
// via dirs → build journalPath + containment assertion → O_EXCL create + flock write
// of the initial proposed state. Any failed step leaves no partial artifact.
func Begin() (*Transaction, error) {
	id, err := newTxID()
	if err != nil {
		return nil, err
	}
	return beginWithID(id)
}

// beginWithID is the injectable-id core of Begin and the test seam for same-id
// idempotency: an existing log → ErrAlreadyExists (never overwrite an existing tx).
func beginWithID(id string) (*Transaction, error) {
	root, err := dirs.TxRoot()
	if err != nil {
		return nil, err
	}
	path, err := journalPath(root, id)
	if err != nil {
		return nil, err
	}
	t := &Transaction{
		ID:          id,
		CreatedAt:   time.Now().UTC(),
		Status:      StatusProposed,
		journalPath: path,
	}
	if err := t.create(); err != nil {
		return nil, err
	}
	return t, nil
}

// Load reads a log by id: first the same id shape gate as Begin (inside journalPath),
// then reads under a shared lock (LOCK_SH); the content id and file-name id must match
// byte-for-byte (anti-swap); an invalid status is rejected (hand-edited logs fail closed).
func Load(id string) (*Transaction, error) {
	root, err := dirs.TxRoot()
	if err != nil {
		return nil, err
	}
	path, err := journalPath(root, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("tx: 打开日志失败: %w", err)
	}
	defer f.Close()
	// Read side takes a shared lock: mutually exclusive with the writer's LOCK_EX,
	// so the parsed text is always a complete document.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return nil, fmt.Errorf("tx: flock(LOCK_SH) 失败: %w", err)
	}
	// defer LIFO: LOCK_UN before Close (same discipline as audit).
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("tx: 读取日志失败: %w", err)
	}
	var t Transaction
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("tx: 日志 %s 解析失败: %w", id, err)
	}
	if t.ID != id {
		return nil, fmt.Errorf("tx: 日志内容 id %q 与文件名 id %q 不一致(疑似掉包)", t.ID, id)
	}
	if !validStatus(t.Status) {
		return nil, fmt.Errorf("tx: 日志 %s 含未知状态 %q", id, t.Status)
	}
	t.journalPath = path
	// The full text just read is the CAS baseline: any later write-back assumes the
	// on-disk bytes are still these.
	t.diskDoc = data
	return &t, nil
}

// Append appends one step, allowed only in proposed state (steps freeze from
// applying on). Validation order: status gate → non-empty Adapter → non-negative
// Index → set Index=len(Steps) automatically (overriding any caller value; sequence
// authority lives in the tx layer) → full rewrite under flock; a failed write rolls
// back the in-memory step slice.
func (t *Transaction) Append(step Step) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.Status != StatusProposed {
		return fmt.Errorf("tx: 仅 %s 态可追加步骤(当前 %s)", StatusProposed, t.Status)
	}
	if step.Adapter == "" {
		return errors.New("tx: 步骤 Adapter 不得为空")
	}
	if step.Index < 0 {
		return fmt.Errorf("tx: 步骤 Index 不得为负: %d", step.Index)
	}
	step.Index = len(t.Steps)
	t.Steps = append(t.Steps, step)
	if err := t.save(); err != nil {
		t.Steps = t.Steps[:len(t.Steps)-1]
		return err
	}
	return nil
}

// MarkApplying / MarkApplied / MarkRolledBack / MarkFailed advance the lifecycle per
// the transition table and persist; an illegal transition or write failure keeps the
// original state (memory and log never diverge).
func (t *Transaction) MarkApplying() error { return t.mark(StatusApplying) }
func (t *Transaction) MarkApplied() error  { return t.mark(StatusApplied) }

// MarkRolledBack is called after rollback completes; MarkFailed is for a failed step
// during applying or an explicit abandon during proposed (see the transition table).
func (t *Transaction) MarkRolledBack() error { return t.mark(StatusRolledBack) }
func (t *Transaction) MarkFailed() error     { return t.mark(StatusFailed) }

// mark is the single entry point for all state transitions (table-driven; anything
// outside the table is rejected). Moving to applied also freezes the rollback plan
// (BuildRollbackPlan is a pure function; adapter reverse actions do not belong to this
// package). Transition failures are of two kinds: in-memory illegal transition
// (ErrInvalidTransition) and cross-process conflict on write (ErrConcurrentModify /
// ErrJournalCorrupt) — both restore the in-memory state so memory and log never diverge.
func (t *Transaction) mark(to Status) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !legalTransitions[t.Status][to] {
		return fmt.Errorf("%w: %s → %s", ErrInvalidTransition, t.Status, to)
	}
	from, oldPlan := t.Status, t.RollbackPlan
	t.Status = to
	if to == StatusApplied {
		t.RollbackPlan = BuildRollbackPlan(t.Steps)
	}
	if err := t.save(); err != nil {
		t.Status, t.RollbackPlan = from, oldPlan
		return err
	}
	return nil
}

// newTxID generates an 8-byte lowercase hex id with crypto/rand and self-checks it
// against the same regex (defense in depth: even a broken generator can never emit
// an invalid shape).
func newTxID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("tx: 生成事务 ID 失败: %w", err)
	}
	id := hex.EncodeToString(b[:])
	if !txIDPattern.MatchString(id) {
		return "", fmt.Errorf("%w: 自生成 ID 未通过正则防线: %q", ErrInvalidID, id)
	}
	return id, nil
}

// journalPath builds and validates `<root>/<id>.json`:
//  1. id first passes the shape gate (otherwise **never** concatenate a path);
//  2. root takes realpath (root exists after dirs probing);
//  3. if the file already exists, its realpath's parent directory must byte-equal
//     root's realpath (symlink escapes are rejected here); for new files gate 1
//     guarantees the name has no separators and naturally stays under root.
//
// Returns the unresolved write path (same namespace as root); no fs write is allowed
// until these checks pass.
func journalPath(root, id string) (string, error) {
	if !txIDPattern.MatchString(id) {
		return "", fmt.Errorf("%w: %q(需匹配 %s)", ErrInvalidID, id, txIDPattern.String())
	}
	path := filepath.Join(root, id+".json")

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("tx: 解析日志根 realpath 失败: %w", err)
	}
	if _, err := os.Lstat(path); err == nil {
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", fmt.Errorf("tx: 解析日志路径 realpath 失败: %w", err)
		}
		if filepath.Dir(realPath) != realRoot {
			return "", fmt.Errorf("tx: 日志路径逃逸根目录(包含性检查失败): %q", id)
		}
	}
	return path, nil
}

// create exclusively creates the log with O_EXCL and writes the initial state
// (idempotency defense, see beginWithID): O_EXCL hitting an existing file →
// ErrAlreadyExists (Begin never overwrites).
// save rewrites the log with CAS: after locking it re-reads the on-disk document and
// compares it with the baseline, rejecting any divergence.
// Both are only used by callers holding t.mu (in-process consistency via the mutex);
// cross-process serialization is delegated to file flock + baseline comparison.
func (t *Transaction) create() error { return t.persist(os.O_RDWR|os.O_CREATE|os.O_EXCL, false) }
func (t *Transaction) save() error   { return t.persist(os.O_RDWR|os.O_CREATE, true) }

// persist opens the log with the given flags, optionally validates the on-disk
// document under LOCK_EX, and rewrites the full text.
// Locking discipline mirrors audit.go: open → LOCK_EX → defer registered after Close
// → LIFO releases LOCK_UN before Close; the lock is on the file's own fd, mutually
// exclusive across processes, keeping the content a complete JSON document (no torn
// writes; truncation happens only under the lock so readers never see a partial document).
//
// Write gates with cas=true (all after taking the lock, before truncating):
//  1. The on-disk document must be non-empty, parseable, its content id equal to the
//     file-name id and its status in the full set, otherwise ErrJournalCorrupt (never
//     overwrite a file corrupted externally);
//  2. An in-memory baseline must exist, otherwise ErrConcurrentModify (no baseline means
//     no proof the on-disk document is authoritative);
//  3. On-disk bytes must equal the baseline byte-for-byte, otherwise ErrConcurrentModify
//     (another process already rewrote it).
//
// Serialization happens before truncation: a marshal failure only returns an error and
// never leaves an emptied log.
func (t *Transaction) persist(flags int, cas bool) error {
	f, err := os.OpenFile(t.journalPath, flags, journalFileMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", ErrAlreadyExists, t.ID)
		}
		return fmt.Errorf("tx: 打开日志失败: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("tx: flock(LOCK_EX) 失败: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	if cas {
		current, err := readLocked(f, t.ID)
		if err != nil {
			return err
		}
		if t.diskDoc == nil {
			return fmt.Errorf("%w: 内存事务无基线,拒绝对盘上 %d 字节日志覆盖写", ErrConcurrentModify, len(current))
		}
		if !bytes.Equal(current, t.diskDoc) {
			return fmt.Errorf("%w: 基线 %d 字节 ≠ 盘上 %d 字节,本次写回放弃(需 Load 最新日志)",
				ErrConcurrentModify, len(t.diskDoc), len(current))
		}
	}
	data, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("tx: 序列化事务失败: %w", err)
	}
	data = append(data, '\n')
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("tx: 截断日志失败: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("tx: 定位日志失败: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("tx: 写入日志失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("tx: flush 日志失败: %w", err)
	}
	t.diskDoc = data
	return nil
}

// readLocked reads and validates the full log text on an fd **already holding
// LOCK_EX**, returning the raw bytes for CAS byte comparison. Empty document, invalid
// JSON, swapped content id and unknown status all fail closed.
func readLocked(f *os.File, id string) ([]byte, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("tx: 定位日志失败: %w", err)
	}
	current, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("tx: 读取日志失败: %w", err)
	}
	if len(bytes.TrimSpace(current)) == 0 {
		return nil, fmt.Errorf("%w: 日志 %s 为空(被外部截断),拒绝覆盖", ErrJournalCorrupt, id)
	}
	var probe Transaction
	if err := json.Unmarshal(current, &probe); err != nil {
		return nil, fmt.Errorf("%w: 日志 %s 解析失败: %v", ErrJournalCorrupt, id, err)
	}
	if probe.ID != id {
		return nil, fmt.Errorf("%w: 日志内容 id %q 与文件名 id %q 不一致(疑似掉包)", ErrJournalCorrupt, probe.ID, id)
	}
	if !validStatus(probe.Status) {
		return nil, fmt.Errorf("%w: 日志 %s 含未知状态 %q", ErrJournalCorrupt, id, probe.Status)
	}
	return current, nil
}

// validStatus reports whether a status token is in the full set (Load's fail-closed
// content gate).
func validStatus(s Status) bool {
	switch s {
	case StatusProposed, StatusApplying, StatusApplied, StatusRolledBack, StatusFailed:
		return true
	default:
		return false
	}
}
