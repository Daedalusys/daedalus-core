// risk.go classifies an intent as low / high.
//
// The decision table comes from policy.toml [fleet] (single source of truth):
// kernel/security packages, sensitive paths, critical systemd units, and bootc
// adapters are high. Anything undecidable falls toward high (fail-closed) —
// treating unknown as low would auto-retry high-risk operations and collapse the
// risk-bucketing semantics.
package fleet

import (
	"path"
	"slices"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// Intent kinds with classification rules (same origin as daedalus-tx adapter names).
const (
	intentKindPackageSet = "package.set"
	intentKindFileSet    = "file.set"
	intentKindServiceSet = "service.set"
)

// ClassifyIntent assigns an intent's risk class using policy's [fleet] decision
// table. The result is only high / low: any unclassifiable case returns high, so
// callers never handle an error.
func ClassifyIntent(pol *policy.Policy, kind, target string) objectmodel.RiskClass {
	if pol == nil {
		// When the decision table is unavailable (missing/corrupt policy), never treat the intent as low.
		return objectmodel.RiskClassHigh
	}
	fleet := pol.Fleet

	// Adapters explicitly declared high-risk in policy (e.g. bootc upgrade/rollback) are unconditionally high.
	if slices.Contains(fleet.HighRiskAdapters, kind) {
		return objectmodel.RiskClassHigh
	}

	switch kind {
	case intentKindPackageSet:
		if prefixHitHighRisk(fleet.HighRiskPackages, path.Base(target)) {
			return objectmodel.RiskClassHigh
		}
		return objectmodel.RiskClassLow
	case intentKindFileSet:
		if pathPrefixHitHighRisk(fleet.HighRiskPathPrefixes, target) {
			return objectmodel.RiskClassHigh
		}
		return objectmodel.RiskClassLow
	case intentKindServiceSet:
		if prefixHitHighRisk(fleet.HighRiskServices, target) {
			return objectmodel.RiskClassHigh
		}
		return objectmodel.RiskClassLow
	}
	// Off-table kind: undecidable → high (fail-closed).
	return objectmodel.RiskClassHigh
}

// RetryMax returns the automatic retry limit for a low-risk intent hitting
// transient failures. Missing policy or a non-positive value returns 0 (no
// retries): never amplify retries just because config could not be read.
func RetryMax(pol *policy.Policy) int {
	if pol == nil || pol.Fleet.TransientRetryMax <= 0 {
		return 0
	}
	return int(pol.Fleet.TransientRetryMax)
}

// prefixHitHighRisk reports whether a package/unit name equals or starts with one of the candidates.
func prefixHitHighRisk(candidates []string, name string) bool {
	for _, c := range candidates {
		if strings.HasPrefix(name, c) {
			return true
		}
	}
	return false
}

// pathPrefixHitHighRisk reports whether target falls under a candidate path
// prefix with a '/' boundary: "/etc" matches "/etc" and "/etc/..." but not
// "/etcfoo/...".
func pathPrefixHitHighRisk(candidates []string, target string) bool {
	for _, c := range candidates {
		prefix := strings.TrimSuffix(c, "/")
		if target == prefix || strings.HasPrefix(target, prefix+"/") {
			return true
		}
	}
	return false
}
