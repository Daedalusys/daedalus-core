// Package controller is the v1.5 contract reservation package: pure types and
// constants only, with zero runtime logic and zero call sites. The v2
// daedalus-controller runtime is its only future consumer; no v1 code path may
// import this package (reserved means unwired; wiring would exceed scope).
//
// Naming guide for the two axes (avoid mixing the word "controller"):
//   - plugin type = packaging/distribution axis: copilot / capability / controller,
//     describes the role of a daedalus-plugin package;
//   - resource kind = object model axis (objectmodel's closed 7-value enum):
//     service / package / container / capability / task / transaction / policy,
//     describes what object daedalus-tx declares or mutates.
//
// "capability" appearing once on each axis is a recorded coincidence: plugin
// type=capability means capability server packages such as fs/shell/pkg/sysinfo,
// while resource kind=capability means a capability declaration in the object
// model; the two never reference each other. The same holds for "transaction":
// KindTransaction is a resource enum slot and tx.Status is a transaction
// lifecycle state; they belong to different axes.
//
// Why this package can land now: daedalus-host needs no new Type branch —
// accepting type=controller reuses the host's type-agnostic design:
// buildStartTokens dispatches only on manifest Runtime (deno/native) and never
// reads Type while building argv. The host also spawns nothing and never
// becomes the parent of any MCP server, so reserving the controller type
// requires no host code change.
//
// File layout:
//   - types.go: contract types and verb constants (the wire contract for the v2
//     consumer; changing them is breaking). Object/Metadata/Status/Condition
//     alias the SDK objectmodel envelope — the envelope shape cannot live in
//     internal/ (the plugins repo cannot import it), and keeping a second copy
//     would create a second source of truth.
//   - corresponds to the controller runtime chapter of VISION.md (the v2
//     blueprint; this package is its v1.5 type anchor).
package controller
