package main

// apply_guard_test.go -- issue #205: a zero-step transaction must refuse apply.
// begin creates proposed + zero steps; a failed propose also appends no step. In
// both cases apply must not stamp an empty transaction as applied (otherwise a
// success response + rollback_plan:{} would fool the caller).

import (
	"strings"
	"testing"
)

func TestApply_RejectsZeroStepTransaction(t *testing.T) {
	_, rc := harness(t)

	// Case 1: apply directly after begin -- the transaction was never proposed.
	id := doBegin(t, rc)
	code, out, errOut := rc("apply", id)
	if code != exitRuntime {
		t.Fatalf("零步骤 apply 退出码 = %d, want %d; out=%s stderr=%s", code, exitRuntime, out, errOut)
	}
	if !strings.Contains(errOut, "无步骤") {
		t.Fatalf("stderr 应说明事务无步骤, 实得 %q", errOut)
	}
	if !strings.Contains(errOut, id) {
		t.Fatalf("stderr 应带 tx id %s, 实得 %q", id, errOut)
	}
	if strings.Contains(out, `"status":"applied"`) {
		t.Fatalf("零步骤 apply 不得打印 applied JSON: %q", out)
	}
	c, statusOut, _ := rc("status", id)
	if c != exitOK {
		t.Fatalf("apply 被拒后 status 应可读, 得 %d", c)
	}
	st := parseStatus(t, statusOut)
	if st.Status != "proposed" || len(st.Steps) != 0 {
		t.Fatalf("apply 被拒后事务应保持 proposed/0 步, 实得 status=%s steps=%d", st.Status, len(st.Steps))
	}

	// Case 2: apply after a propose that necessarily fails (unknown adapter) -- still zero steps.
	id2 := doBegin(t, rc)
	if c, _, e := rc("propose", id2, "does.not.exist", `{}`); c == exitOK {
		t.Fatalf("未知适配器 propose 应失败, 得 rc=%d stderr=%s", c, e)
	}
	// A failed propose only allows retry/abandon; it must not mark the transaction failed.
	c, statusOut, _ = rc("status", id2)
	if c != exitOK {
		t.Fatalf("propose 失败后 status 应可读, 得 %d", c)
	}
	if st := parseStatus(t, statusOut); st.Status != "proposed" || len(st.Steps) != 0 {
		t.Fatalf("propose 失败后事务应保持 proposed/0 步, 实得 status=%s steps=%d", st.Status, len(st.Steps))
	}

	code, out, errOut = rc("apply", id2)
	if code != exitRuntime {
		t.Fatalf("propose 失败后 apply 退出码 = %d, want %d; out=%s stderr=%s", code, exitRuntime, out, errOut)
	}
	if !strings.Contains(errOut, "无步骤") || !strings.Contains(errOut, id2) {
		t.Fatalf("stderr 应带「无步骤」与 tx id, 实得 %q", errOut)
	}
	if strings.Contains(out, `"status":"applied"`) {
		t.Fatalf("零步骤 apply 不得打印 applied JSON: %q", out)
	}
	c, statusOut, _ = rc("status", id2)
	if c != exitOK {
		t.Fatalf("apply 被拒后 status 应可读, 得 %d", c)
	}
	if st := parseStatus(t, statusOut); st.Status != "proposed" || len(st.Steps) != 0 {
		t.Fatalf("apply 被拒后事务应保持 proposed/0 步, 实得 status=%s steps=%d", st.Status, len(st.Steps))
	}

	// Case 3: the success path does not regress -- a transaction with steps still becomes applied.
	id3 := doBegin(t, rc)
	if c, _, e := rc("propose", id3, "noop", `{}`); c != exitOK {
		t.Fatalf("propose noop 退出码 = %d; stderr: %s", c, e)
	}
	c, out, errOut = rc("apply", id3)
	if c != exitOK {
		t.Fatalf("有步骤事务 apply 退出码 = %d; stderr: %s", c, errOut)
	}
	if st := parseStatus(t, out); st.Status != "applied" || len(st.Steps) != 1 {
		t.Fatalf("成功路径回归: status=%s steps=%d", st.Status, len(st.Steps))
	}
}
