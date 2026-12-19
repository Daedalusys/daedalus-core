// Package runtime provides the minimal skeleton of the controller reconcile
// loop: registry / informer / workqueue / reconciler / driver / drift detection.
// Zero side effects: it only consumes desiredview / state / audit / tx and writes
// nothing to the filesystem.
package runtime

import (
	"fmt"

	"github.com/Daedalusys/daedalus-core/internal/desiredview"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// DriftEntry is one row of the desired-view drift report.
type DriftEntry struct {
	Kind     objectmodel.Kind `json:"kind"`
	Name     string           `json:"name"`
	Desired  string           `json:"desired"`
	Observed string           `json:"observed"`
	SourceTx string           `json:"source_tx"`
	Drifts   bool             `json:"drift"`
}

// DriftReport is Compute's return value: the drift table for one scan.
type DriftReport struct {
	Mode    policy.OwnershipMode `json:"mode"`
	Entries []DriftEntry         `json:"entries"`
}

// Compute compares desired with observed to produce a DriftReport; when
// mode == unmanaged, Entries is empty (zero expectations = zero report, matching
// desired-state-projection.md §4.2).
func Compute(
	view *desiredview.View,
	observed map[objectmodel.Kind]map[string]objectmodel.ServiceState,
	modeFor func(objectmodel.Kind, string) policy.OwnershipMode,
) DriftReport {
	var rep DriftReport
	for _, e := range view.Entries() {
		desired := e.DesiredState
		props := map[string]string{}
		if m, ok := observed[e.Kind]; ok {
			if st, ok := m[e.Name]; ok {
				props = st.Properties
			}
		}
		observedStr, _ := MapDesiredObserved(e.Kind, desired, props)
		mode := modeFor(e.Kind, e.Name)
		rep.Mode = mode
		if mode == policy.OwnershipUnmanaged {
			continue
		}
		rep.Entries = append(rep.Entries, DriftEntry{
			Kind:     e.Kind,
			Name:     e.Name,
			Desired:  desired,
			Observed: observedStr,
			SourceTx: e.SourceTx,
			Drifts:   observedStr != desired,
		})
	}
	return rep
}

// MapDesiredObserved maps desired_state and observed state to comparable
// strings; kinds outside the service/package vocabulary return an error (reject
// values outside the table, aligned with desiredview's adapterKinds table).
func MapDesiredObserved(kind objectmodel.Kind, desired string, props map[string]string) (string, error) {
	switch kind {
	case objectmodel.KindService:
		active := props["ActiveState"] == "active"
		if desired == "active" && active {
			return "active", nil
		}
		if desired == "inactive" && !active {
			return "inactive", nil
		}
		return props["ActiveState"], nil
	case objectmodel.KindPackage:
		switch desired {
		case "present":
			if props["Version"] != "" {
				return "present", nil
			}
			return "absent", nil
		case "absent":
			if props["Version"] == "" {
				return "absent", nil
			}
			return "present", nil
		case "latest":
			return props["LatestAvailable"], nil
		}
		return "", fmt.Errorf("package: unknown desired %q", desired)
	}
	return "", fmt.Errorf("runtime: 未实现 kind %q", kind)
}
