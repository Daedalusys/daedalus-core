// Golden serialization tests for types.go: the wire contract is locked and
// changing it is breaking — any field/tag/key-order drift must update this test
// before the type (matching the style of TestTx_JSONShape_Full).
package controller

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestObject_GoldenRoundTrip pins the byte-for-byte JSON shape of all Object
// fields: key order = field declaration order, snake_case tags, omit semantics,
// and neither Result key appears.
func TestObject_GoldenRoundTrip(t *testing.T) {
	obj := Object{
		APIVersion: "v1",
		Kind:       "service",
		Metadata: Metadata{
			Name:        "sshd.service",
			Labels:      map[string]string{"app": "sshd", "tier": "system"},
			Annotations: map[string]string{"owner": "daedalus", "policy": "default"},
			Generation:  7,
		},
		Spec: json.RawMessage(`{"desired":"active"}`),
		Status: Status{
			ObservedGeneration: 7,
			Conditions: []Condition{{
				Type:               "Ready",
				Status:             "True",
				Reason:             "AsExpected",
				Message:            "unit active",
				LastTransitionTime: time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC),
			}},
		},
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"api_version":"v1","kind":"service","metadata":{"name":"sshd.service","labels":{"app":"sshd","tier":"system"},"annotations":{"owner":"daedalus","policy":"default"},"generation":7},"spec":{"desired":"active"},"status":{"observed_generation":7,"conditions":[{"type":"Ready","status":"True","reason":"AsExpected","message":"unit active","last_transition_time":"2026-09-13T00:00:00Z"}]}}`
	if string(b) != want {
		t.Fatalf("Object JSON 漂移:\n got %s\nwant %s", b, want)
	}

	// Unmarshal round trip: the byte-exact golden must restore a deeply equal object.
	var back Object
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(obj, back) {
		t.Fatalf("往返不等:\n got %#v\nwant %#v", back, obj)
	}
}

// TestVerbGrammar pins the verb grammar constant table verbatim: exactly 7
// values, the DesiredStateAbsent sentinel is "absent", and transaction
// lifecycle primitives begin/propose never enter the table (they are not
// resource operations; the test guards against casual extension).
func TestVerbGrammar(t *testing.T) {
	// Enumerate the 7 declared Op constants (one-to-one with types.go).
	ops := []Op{OpQuery, OpList, OpSet, OpDelete, OpApply, OpRollback, OpStatus}

	// Positive case: the 7 constants are exactly {query,list,set,delete,apply,rollback,status}.
	want := map[Op]bool{
		"query":    true,
		"list":     true,
		"set":      true,
		"delete":   true,
		"apply":    true,
		"rollback": true,
		"status":   true,
	}
	got := map[Op]bool{}
	for _, op := range ops {
		if !want[op] {
			t.Fatalf("动词表外多出 token %q(需先改本测试再扩表)", string(op))
		}
		got[op] = true
	}
	if len(got) != len(want) {
		t.Fatalf("动词表数量漂移: got %d 枚, want %d 枚", len(got), len(want))
	}

	// Sentinel pinned verbatim: the delete verb's absent value in desired_state vocabulary.
	if DesiredStateAbsent != "absent" {
		t.Fatalf("DesiredStateAbsent 漂移: got %q, want \"absent\"", DesiredStateAbsent)
	}

	// Counter-example: transaction lifecycle primitives begin/propose are not resource operations.
	for _, banned := range []string{"begin", "propose"} {
		for _, op := range ops {
			if string(op) == banned {
				t.Fatalf("事务生命周期原语 %q 不得进动词表(begin/propose 不进动词表)", banned)
			}
		}
	}
}

// TestPackageHasNoFuncBodies turns the "this package has zero function bodies"
// contract into executable code: parse every non-_test.go file in this directory
// and assert no *ast.FuncDecl exists (pure type contract layer; validation belongs
// to the v2 runtime). A parse failure is fatal.
func TestPackageHasNoFuncBodies(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", name, err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				t.Errorf("%s 含函数声明 FuncDecl %q: 本包是纯类型契约层,零函数体(校验归 v2 runtime)", name, fn.Name.Name)
			}
		}
	}
}

// TestObject_EnvelopeBytes_MatchSDK pins the JSON byte shape of the SDK
// objectmodel package and this controller alias package as identical — an alias
// silently changing shape (SDK field / tag / order) must fail compilation or
// the test, preventing v1 wire-contract drift.
//
// The want literal from the SDK TestObject_GoldenRoundTrip_FullMetadata is
// copied here on purpose (controller is an internal package and cannot import
// objectmodel's test constants); the duplication is a deliberate lockstep
// mechanism, so changing one requires changing the other.
func TestObject_EnvelopeBytes_MatchSDK(t *testing.T) {
	obj := Object{
		APIVersion: "v1",
		Kind:       "service",
		Metadata: Metadata{
			Name:            "sshd.service",
			Labels:          map[string]string{"app": "sshd"},
			Annotations:     map[string]string{"owner": "daedalus"},
			Generation:      7,
			UID:             "sshd-uid-1",
			ResourceVersion: "rv-9",
			OwnerReferences: []OwnerReference{{Kind: "service", Name: "parent.service"}},
			Finalizers:      []Finalizer{"daedalus.core/protect"},
		},
		Spec: json.RawMessage(`{"desired_state":"active"}`),
		Status: Status{
			ObservedGeneration: 6,
			Conditions: []Condition{{
				Type:               "Ready",
				Status:             "True",
				Reason:             "AsExpected",
				Message:            "unit active",
				LastTransitionTime: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
			}},
			Properties: map[string]string{"ActiveState": "active"},
		},
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"api_version":"v1","kind":"service","metadata":{"name":"sshd.service","labels":{"app":"sshd"},"annotations":{"owner":"daedalus"},"generation":7,"uid":"sshd-uid-1","resource_version":"rv-9","owner_references":[{"kind":"service","name":"parent.service"}],"finalizers":["daedalus.core/protect"]},"spec":{"desired_state":"active"},"status":{"observed_generation":6,"conditions":[{"type":"Ready","status":"True","reason":"AsExpected","message":"unit active","last_transition_time":"2026-10-10T00:00:00Z"}],"properties":{"ActiveState":"active"}}}`
	if string(b) != want {
		t.Fatalf("controller 别名与 SDK envelope 字节漂移:\n got %s\nwant %s", b, want)
	}
}
