// Rollback plan generator.
//
// Responsibility split: this file only does **ordering and filtering** — reverse
// ordering and dropping steps with no executable inverse. "How to invert" is
// adapter-domain (service.set's unit file restore and ActiveState reverse verb are
// implemented by the daedalus-tx adapter); the tx layer neither understands nor may
// understand any adapter semantics. BeforeState in plan steps stays the raw JSON the
// adapter wrote, persisted verbatim and returned verbatim to the executor.
package tx

// BuildRollbackPlan generates a reverse-order rollback plan from the forward step list:
//   - reverse order: the last applied side effect is undone first (LIFO compensating transaction semantics);
//   - filter: only steps with non-empty BeforeState have a "meaningful inverse" — without
//     a snapshot there is no restorable state, so steps with empty BeforeState (pure read
//     probes, no declared side effect) are dropped;
//   - pure function: does not mutate its input (steps are copied by value) and is safe to call on any step slice.
//
// Call sites: mark(applied) freezes the plan (the daedalus-tx rollback subcommand reads
// RollbackPlan.Steps from the log and hands them in order to adapters for reverse execution).
func BuildRollbackPlan(steps []Step) RollbackPlan {
	plan := RollbackPlan{}
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if len(s.BeforeState) == 0 {
			continue
		}
		plan.Steps = append(plan.Steps, s)
	}
	return plan
}
