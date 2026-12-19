package fleet

// This file pins the support_level grading honesty matrix: in-matrix = supported,
// everything else (including an off-matrix version of an in-matrix distro) =
// experimental; empty distro or version is misuse and errors explicitly.
// The matrix itself (supportMatrix) is the single source of truth and extending
// it requires an issue first; this file pins it by set equality, so one extra or
// missing row fails.

import (
	"reflect"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// TestSupportLevelFor_Matrix table-covers all hit/miss branches of the decided matrix.
func TestSupportLevelFor_Matrix(t *testing.T) {
	cases := []struct {
		name    string
		distro  string
		version string
		want    objectmodel.SupportLevel
	}{
		{"ubuntu 24.04", "ubuntu", "24.04", objectmodel.SupportLevelSupported},
		{"ubuntu 24.04 点版本", "ubuntu", "24.04.1", objectmodel.SupportLevelSupported},
		{"ubuntu 22.04", "ubuntu", "22.04", objectmodel.SupportLevelSupported},
		{"ubuntu 20.04 出矩阵", "ubuntu", "20.04", objectmodel.SupportLevelExperimental},
		{"rhel 9 前缀", "rhel", "9.", objectmodel.SupportLevelSupported},
		{"rhel 9.4", "rhel", "9.4", objectmodel.SupportLevelSupported},
		{"rhel 10", "rhel", "10", objectmodel.SupportLevelSupported},
		{"rhel 8 出矩阵", "rhel", "8.10", objectmodel.SupportLevelExperimental},
		{"debian 12", "debian", "12", objectmodel.SupportLevelSupported},
		{"debian 13 出矩阵", "debian", "13", objectmodel.SupportLevelExperimental},
		{"fedora 未列", "fedora", "42", objectmodel.SupportLevelExperimental},
		{"centos stream 未列", "centos", "stream", objectmodel.SupportLevelExperimental},
		{"distro 大小写不敏感", "Ubuntu", "24.04", objectmodel.SupportLevelSupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SupportLevelFor(tc.distro, tc.version)
			if err != nil {
				t.Fatalf("SupportLevelFor(%q, %q): %v", tc.distro, tc.version, err)
			}
			if got != tc.want {
				t.Errorf("SupportLevelFor(%q, %q) = %q, want %q", tc.distro, tc.version, got, tc.want)
			}
		})
	}
}

// TestSupportLevelFor_EmptyVersionErrors proves an empty distro or version is misuse.
func TestSupportLevelFor_EmptyVersionErrors(t *testing.T) {
	cases := []struct {
		name    string
		distro  string
		version string
	}{
		{"两者都空", "", ""},
		{"缺 distro", "", "24.04"},
		{"缺 version", "ubuntu", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := SupportLevelFor(tc.distro, tc.version); err == nil {
				t.Fatalf("SupportLevelFor(%q, %q) 应报错", tc.distro, tc.version)
			}
		})
	}
}

// TestSupportLevelFor_UnknownDistroIsExperimental proves an off-matrix distro
// never gets supported (grading honesty: do not overclaim).
func TestSupportLevelFor_UnknownDistroIsExperimental(t *testing.T) {
	got, err := SupportLevelFor("alpine", "3.20")
	if err != nil {
		t.Fatalf("SupportLevelFor: %v", err)
	}
	if got != objectmodel.SupportLevelExperimental {
		t.Errorf("矩阵外发行版 = %q, want %q", got, objectmodel.SupportLevelExperimental)
	}
}

// TestSupportLevelFor_SupportedSetMatchesSpec pins the supported set to exactly
// {ubuntu 22.04, ubuntu 24.04, rhel 9, rhel 10, debian 12} (spec §7.1 decision #1);
// any add/remove fails here — extending the matrix requires an issue first.
func TestSupportLevelFor_SupportedSetMatchesSpec(t *testing.T) {
	got := map[string]bool{}
	for distro, prefixes := range supportMatrix {
		for _, p := range prefixes {
			got[distro+"/"+p] = true
		}
	}
	want := map[string]bool{
		"ubuntu/22.04": true,
		"ubuntu/24.04": true,
		"rhel/9":       true,
		"rhel/10":      true,
		"debian/12":    true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("support_level 矩阵漂移:\n got %v\nwant %v", got, want)
	}
}
