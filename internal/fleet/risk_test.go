package fleet

// This file pins control-plane intent risk classification: the decision table
// comes from policy.Fleet (single source of truth) and anything undecidable falls
// toward high (fail-closed) — classifying an unknown kind as low would auto-retry
// high-risk operations as low-risk, which is out of bounds.

import (
	"testing"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// TestClassifyIntent_KernelPackageIsHigh proves kernel packages hit the HighRiskPackages prefixes.
func TestClassifyIntent_KernelPackageIsHigh(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "package.set", "kernel-core"); got != objectmodel.RiskClassHigh {
		t.Errorf("package.set kernel-core = %q, want %q", got, objectmodel.RiskClassHigh)
	}
}

// TestClassifyIntent_NginxPackageIsLow proves an ordinary package absent from the table is low-risk.
func TestClassifyIntent_NginxPackageIsLow(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "package.set", "nginx"); got != objectmodel.RiskClassLow {
		t.Errorf("package.set nginx = %q, want %q", got, objectmodel.RiskClassLow)
	}
}

// TestClassifyIntent_FileUnderEtcIsHigh proves every file change under /etc is high-risk.
func TestClassifyIntent_FileUnderEtcIsHigh(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "file.set", "/etc/nginx/nginx.conf"); got != objectmodel.RiskClassHigh {
		t.Errorf("file.set /etc/nginx/nginx.conf = %q, want %q", got, objectmodel.RiskClassHigh)
	}
}

// TestClassifyIntent_FileUnderHomeIsLow proves file changes outside high-risk paths are low-risk.
func TestClassifyIntent_FileUnderHomeIsLow(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "file.set", "/home/a/b.conf"); got != objectmodel.RiskClassLow {
		t.Errorf("file.set /home/a/b.conf = %q, want %q", got, objectmodel.RiskClassLow)
	}
}

// TestClassifyIntent_DebianUbuntuKernelPackagesAreHigh proves Debian / Ubuntu
// kernel and polkit package names also hit the high-risk table (watching only RHEL
// names would sink kernel upgrades on these distros to low-risk and auto-retry them).
func TestClassifyIntent_DebianUbuntuKernelPackagesAreHigh(t *testing.T) {
	for _, name := range []string{"linux-image-amd64", "linux-image-generic", "linux-headers-amd64", "policykit-1"} {
		if got := ClassifyIntent(policy.Default(), "package.set", name); got != objectmodel.RiskClassHigh {
			t.Errorf("package.set %s = %q, want high", name, got)
		}
	}
}

// TestClassifyIntent_OrdinaryLinuxPackagesStayLow is the counter-control for the
// previous test: `linux-` must not enter the table wholesale, or harmless packages
// like linux-base / linux-tools would be high-risk.
func TestClassifyIntent_OrdinaryLinuxPackagesStayLow(t *testing.T) {
	for _, name := range []string{"linux-base", "linux-tools"} {
		if got := ClassifyIntent(policy.Default(), "package.set", name); got != objectmodel.RiskClassLow {
			t.Errorf("package.set %s = %q, want low", name, got)
		}
	}
}

// TestClassifyIntent_FileKindUsesPathTable proves the file kind bridges through
// adapterKind into the path decision table instead of failing closed to high as an
// off-table kind: under /etc is high, elsewhere is low.
// (Passing "file.set" directly does not test the bridge — the table recognizes
// adapter names, and adapterKind owns the Kind→adapter-name mapping.)
func TestClassifyIntent_FileKindUsesPathTable(t *testing.T) {
	adapter := adapterKind(objectmodel.KindFile)
	if adapter != intentKindFileSet {
		t.Fatalf("adapterKind(file) = %q, want %q", adapter, intentKindFileSet)
	}
	if got := ClassifyIntent(policy.Default(), adapter, "/etc/nginx/nginx.conf"); got != objectmodel.RiskClassHigh {
		t.Errorf("/etc 下的 file = %q, want high", got)
	}
	if got := ClassifyIntent(policy.Default(), adapter, "/home/u/app.conf"); got != objectmodel.RiskClassLow {
		t.Errorf("/home 下的 file = %q, want low", got)
	}
}

// TestClassifyIntent_SystemdServiceIsHigh proves critical units hit the HighRiskServices prefixes.
func TestClassifyIntent_SystemdServiceIsHigh(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "service.set", "systemd-logind"); got != objectmodel.RiskClassHigh {
		t.Errorf("service.set systemd-logind = %q, want %q", got, objectmodel.RiskClassHigh)
	}
}

// TestClassifyIntent_SSHServiceIsHigh proves sshd is an exact-match high-risk unit.
func TestClassifyIntent_SSHServiceIsHigh(t *testing.T) {
	if got := ClassifyIntent(policy.Default(), "service.set", "sshd"); got != objectmodel.RiskClassHigh {
		t.Errorf("service.set sshd = %q, want %q", got, objectmodel.RiskClassHigh)
	}
}

// TestClassifyIntent_UnknownKindFailsClosedToHigh proves off-table kinds are never
// treated as low (fail-closed: undecidable = high).
func TestClassifyIntent_UnknownKindFailsClosedToHigh(t *testing.T) {
	for _, kind := range []string{"container.set", "task.set", "", "PACKAGE.SET"} {
		if got := ClassifyIntent(policy.Default(), kind, "whatever"); got != objectmodel.RiskClassHigh {
			t.Errorf("未知 kind %q = %q, want %q", kind, got, objectmodel.RiskClassHigh)
		}
	}
}

// TestClassifyIntent_NilPolicyFailsClosedToHigh proves a missing policy also falls
// to high (never treat an intent as low just because the table is unreadable).
func TestClassifyIntent_NilPolicyFailsClosedToHigh(t *testing.T) {
	if got := ClassifyIntent(nil, "package.set", "nginx"); got != objectmodel.RiskClassHigh {
		t.Errorf("nil policy = %q, want %q", got, objectmodel.RiskClassHigh)
	}
}

// TestClassifyIntent_HighRiskAdapterIsHigh proves adapters explicitly declared
// high-risk in policy are unconditionally high.
func TestClassifyIntent_HighRiskAdapterIsHigh(t *testing.T) {
	for _, kind := range policy.Default().Fleet.HighRiskAdapters {
		if got := ClassifyIntent(policy.Default(), kind, "latest"); got != objectmodel.RiskClassHigh {
			t.Errorf("适配器 %q = %q, want %q", kind, got, objectmodel.RiskClassHigh)
		}
	}
}

// TestClassifyIntent_PathPrefixBoundary proves path prefixes require a '/'
// boundary: "/etcfoo/x" is not under "/etc".
func TestClassifyIntent_PathPrefixBoundary(t *testing.T) {
	cases := []struct {
		target string
		want   objectmodel.RiskClass
	}{
		{"/etc/nginx/nginx.conf", objectmodel.RiskClassHigh},
		{"/etc", objectmodel.RiskClassHigh},
		{"/etcfoo/x", objectmodel.RiskClassLow},
		{"/etcfoo", objectmodel.RiskClassLow},
		{"/usrlocal/bin/x", objectmodel.RiskClassLow},
		{"/var/lib/daedalus/tx", objectmodel.RiskClassHigh},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			if got := ClassifyIntent(policy.Default(), "file.set", tc.target); got != tc.want {
				t.Errorf("file.set %q = %q, want %q", tc.target, got, tc.want)
			}
		})
	}
}

// TestRetryMax_ReadsPolicy proves the retry limit comes from policy, not hardcoded.
func TestRetryMax_ReadsPolicy(t *testing.T) {
	if got := RetryMax(policy.Default()); got != 3 {
		t.Errorf("RetryMax(Default()) = %d, want 3", got)
	}
	custom := policy.Default()
	custom.Fleet.TransientRetryMax = 7
	if got := RetryMax(custom); got != 7 {
		t.Errorf("RetryMax(自定义) = %d, want 7", got)
	}
	if got := RetryMax(nil); got != 0 {
		t.Errorf("RetryMax(nil) = %d, want 0(读不到判定表不得重试)", got)
	}
}
