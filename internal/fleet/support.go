// support.go is the support_level grading honesty for managed nodes.
//
// supportMatrix is the single source of truth for the supported set (lowercase
// distro base name → version prefix list), verbatim from the fleet control-plane
// design §7.1 decision #1: Ubuntu LTS 22.04/24.04 + RHEL 9/10 + Debian 12.
// Extending the matrix requires an issue first; never expand silently;
// distros outside the matrix are always experimental.
package fleet

import (
	"fmt"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// supportMatrix is the supported set; versions match by prefix (e.g. rhel "9" matches "9.4").
var supportMatrix = map[string][]string{
	"ubuntu": {"22.04", "24.04"},
	"rhel":   {"9", "10"},
	"debian": {"12"},
}

// SupportLevelFor returns the support level for (distro, version): lowercase
// distro match and a version prefix match = supported; distro match with a
// non-matching version, or distro absent from the table = experimental. Empty
// distro or version is misuse and errors explicitly (no guessing).
func SupportLevelFor(distro, version string) (objectmodel.SupportLevel, error) {
	if distro == "" || version == "" {
		return "", fmt.Errorf("fleet: support_level 需 distro 与 version 均非空, got distro=%q version=%q", distro, version)
	}
	for _, prefix := range supportMatrix[strings.ToLower(distro)] {
		if strings.HasPrefix(version, prefix) {
			return objectmodel.SupportLevelSupported, nil
		}
	}
	return objectmodel.SupportLevelExperimental, nil
}
