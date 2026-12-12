package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promotionv1alpha1 "github.com/MicheleCampi/model-promotion-bridge/api/v1alpha1"
	"github.com/MicheleCampi/model-promotion-bridge/internal/mlflow"
)

const (
	rev1 = "a09a35458c702b33eeacc393d103063234e8bc28" // served on 2026-07-04
	rev2 = "bb46c15ee4bb56c5b63245ef50fd7637234d6f75"
)

func promoted(version, rev string) mlflow.Promoted {
	return mlflow.Promoted{Version: version, Revision: rev, Source: "hf://Qwen/Qwen2.5-7B-Instruct"}
}

var nsCount int

func namespace(t *testing.T) string {
	t.Helper()
	nsCount++
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("t%d", nsCount)}}
	if err := k8s.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

func newPromotion(ns, kind string, spec map[string]any) *promotionv1alpha1.ModelPromotion {
	raw, _ := json.Marshal(spec)
	return &promotionv1alpha1.ModelPromotion{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: ns},
		Spec: promotionv1alpha1.ModelPromotionSpec{
			Registry: promotionv1alpha1.RegistrySpec{URL: "http://mlflow.example:5000"},
			Model:    "qwen2.5-7b-instruct",
			Target:   promotionv1alpha1.TargetSpec{Kind: kind, Name: "qwen-7b", Spec: apiextensionsv1.JSON{Raw: raw}},
			Interval: metav1.Duration{Duration: time.Second},
		},
	}
}

// fleetSpec is the spec of gke's teams/demo/qwen-7b-fleet.yaml, without model and revision.
func fleetSpec() map[string]any {
	return map[string]any{
		"replicas":  1,
		"budget":    map[string]any{"eurPerMonth": 500},
		"nodePool":  map[string]any{"provisionOnEmpty": true, "selector": map[string]any{"cloud.google.com/gke-nodepool": "gpu-pool"}},
		"objective": map[string]any{"percentile": 95, "ttftSeconds": 1.0},
		"template": map[string]any{
			"cpu": "3", "memory": "11Gi", "gpu": 1,
			"image": "vllm/vllm-openai:v0.34.0@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1",
		},
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func getTarget(ns, kind string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(OperatorGroupVersion.WithKind(kind))
	return u, k8s.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "qwen-7b"}, u)
}

func revisionOf(u *unstructured.Unstructured, path ...string) string {
	args, _, _ := unstructured.NestedStringSlice(u.Object, append(path, "extraArgs")...)
	for i, a := range args {
		if a == "--revision" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func condition(ns, t string) *metav1.Condition {
	var mp promotionv1alpha1.ModelPromotion
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "qwen"}, &mp); err != nil {
		return nil
	}
	return meta.FindStatusCondition(mp.Status.Conditions, t)
}

// The core property: the target follows the alias. When the registry moves
// the alias, the FleetService is re-pinned and an Event records the change.
func TestFleetFollowsThePromotion(t *testing.T) {
	ns := namespace(t)
	registry.set(promoted("1", rev1), nil)
	ctx := context.Background()
	if err := k8s.Create(ctx, newPromotion(ns, "FleetService", fleetSpec())); err != nil {
		t.Fatal(err)
	}
	var u *unstructured.Unstructured
	eventually(t, "FleetService pinned to rev1", func() bool {
		var err error
		u, err = getTarget(ns, "FleetService")
		return err == nil && revisionOf(u, "spec", "template") == rev1
	})
	if m, _, _ := unstructured.NestedString(u.Object, "spec", "model"); m != "Qwen/Qwen2.5-7B-Instruct" {
		t.Fatalf("spec.model = %q", m)
	}
	if a := u.GetAnnotations()[ProvenancePrefix+"/revision"]; a != rev1 {
		t.Fatalf("revision annotation = %q", a)
	}
	if refs := u.GetOwnerReferences(); len(refs) != 1 || refs[0].Kind != "ModelPromotion" || refs[0].Controller == nil || !*refs[0].Controller {
		t.Fatalf("owner references = %+v", refs)
	}
	eventually(t, "Ready=False RollingOut before the operator reports", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "RollingOut"
	})
	operatorReports(t, ns, "FleetService", "Ready", "1/1 replicas ready", nil)
	eventually(t, "Ready=True Serving", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == "Serving"
	})

	registry.set(promoted("2", rev2), nil)
	eventually(t, "FleetService re-pinned to rev2", func() bool {
		u, err := getTarget(ns, "FleetService")
		return err == nil && revisionOf(u, "spec", "template") == rev2
	})
	eventually(t, "a Promoted event", func() bool {
		var evs corev1.EventList // events.k8s.io events are also served on the core API
		if err := k8s.List(ctx, &evs, client.InNamespace(ns)); err != nil {
			return false
		}
		for _, e := range evs.Items {
			if e.Reason == "Promoted" && strings.Contains(e.Message, rev2) && strings.Contains(e.Message, rev1) {
				return true
			}
		}
		return false
	})
}

// An outage never touches what is serving, and is not "nothing promoted".
func TestOutageLeavesTheTargetAlone(t *testing.T) {
	ns := namespace(t)
	registry.set(promoted("1", rev1), nil)
	if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", map[string]any{"gpu": 1})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "VllmService pinned", func() bool {
		u, err := getTarget(ns, "VllmService")
		return err == nil && revisionOf(u, "spec") == rev1
	})
	registry.set(mlflow.Promoted{}, fmt.Errorf("%w: connection refused", mlflow.ErrUnavailable))
	eventually(t, "RegistryAvailable=False", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionRegistryAvailable)
		return c != nil && c.Status == metav1.ConditionFalse
	})
	if c := condition(ns, promotionv1alpha1.ConditionResolved); c == nil || c.Reason == "NothingPromoted" {
		t.Fatalf("an outage was reported as nothing promoted: %+v", c)
	}
	u, err := getTarget(ns, "VllmService")
	if err != nil || revisionOf(u, "spec") != rev1 {
		t.Fatalf("target changed during the outage: %v %v", err, u)
	}

	registry.set(mlflow.Promoted{}, fmt.Errorf("%w: no alias", mlflow.ErrNothingPromoted))
	eventually(t, "Resolved=False NothingPromoted", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionResolved)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "NothingPromoted"
	})
	if u, err := getTarget(ns, "VllmService"); err != nil || revisionOf(u, "spec") != rev1 {
		t.Fatal("target changed when the alias disappeared")
	}
	registry.set(promoted("1", rev1), nil)
}

// A field the operator v0.23.0 does not know is refused by its CRD schema on
// server-side apply, and the reason reaches the ModelPromotion's status.
func TestTheOperatorSchemaRefusesAnUnknownField(t *testing.T) {
	ns := namespace(t)
	registry.set(promoted("1", rev1), nil)
	spec := fleetSpec()
	spec["template"].(map[string]any)["gpuz"] = 1
	if err := k8s.Create(context.Background(), newPromotion(ns, "FleetService", spec)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Ready=False ApplyFailed naming gpuz", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Reason == "ApplyFailed" && strings.Contains(c.Message, "gpuz")
	})
	if _, err := getTarget(ns, "FleetService"); err == nil {
		t.Fatal("a target with an unknown field was created")
	}
}

func TestACompetingPinIsRefused(t *testing.T) {
	for i, args := range [][]any{{"--revision", "main"}, {"--revision=main"}, {"--tokenizer-revision", "main"}} {
		ns := namespace(t)
		if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", map[string]any{"extraArgs": args})); err != nil {
			t.Fatal(err)
		}
		eventually(t, fmt.Sprintf("case %d: InvalidTarget", i), func() bool {
			c := condition(ns, promotionv1alpha1.ConditionReady)
			return c != nil && c.Reason == "InvalidTarget"
		})
	}
}

// The API server refuses the reserved alias before the controller sees it.
func TestTheLatestAliasIsRefusedAtAdmission(t *testing.T) {
	mp := newPromotion(namespace(t), "VllmService", map[string]any{})
	mp.Spec.Alias = "Latest"
	err := k8s.Create(context.Background(), mp)
	if err == nil || !strings.Contains(err.Error(), "alias latest is reserved") {
		t.Fatalf("want admission refusal, got %v", err)
	}
}

// A hand edit to the target is reverted: the controller owns the pin.
func TestAHandEditIsReverted(t *testing.T) {
	ns := namespace(t)
	registry.set(promoted("1", rev1), nil)
	ctx := context.Background()
	if err := k8s.Create(ctx, newPromotion(ns, "VllmService", map[string]any{})); err != nil {
		t.Fatal(err)
	}
	var u *unstructured.Unstructured
	eventually(t, "pinned", func() bool {
		var err error
		u, err = getTarget(ns, "VllmService")
		return err == nil && revisionOf(u, "spec") == rev1
	})
	patch := client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"extraArgs":["--revision","main"]}}`))
	if err := k8s.Patch(ctx, u, patch); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pin restored", func() bool {
		u, err := getTarget(ns, "VllmService")
		return err == nil && revisionOf(u, "spec") == rev1
	})
}

func TestSuspendLeavesTheTargetAlone(t *testing.T) {
	ns := namespace(t)
	mp := newPromotion(ns, "VllmService", map[string]any{})
	mp.Spec.Suspend = true
	if err := k8s.Create(context.Background(), mp); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Ready=False Suspended", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Reason == "Suspended"
	})
	if _, err := getTarget(ns, "VllmService"); err == nil {
		t.Fatal("a suspended promotion created its target")
	}
}

const stagedPrefix = "s3://models/qwen--qwen2.5-0.5b-instruct/"

func s3Promoted(version, rev, source string) mlflow.Promoted {
	return mlflow.Promoted{Version: version, Revision: rev, Source: source}
}

func signedSpec() map[string]any {
	return map[string]any{
		"cpu": "1", "memory": "6Gi",
		"modelSignature": map[string]any{"identity": "https://github.com/example/repo/.github/workflows/stage.yml@refs/heads/main"},
	}
}

// Staged weights: the s3:// location is the pin, so it becomes spec.model as
// it is and no --revision is added; the operator verifies the signature.
func TestAStagedRevisionIsServedFromItsLocation(t *testing.T) {
	ns := namespace(t)
	registry.set(s3Promoted("1", rev1, stagedPrefix+rev1+"/"), nil)
	if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", signedSpec())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "VllmService on the staged location", func() bool {
		u, err := getTarget(ns, "VllmService")
		if err != nil {
			return false
		}
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return m == stagedPrefix+rev1 && revisionOf(u, "spec") == ""
	})
	registry.set(s3Promoted("2", rev2, stagedPrefix+rev2), nil)
	eventually(t, "re-pinned to the second location", func() bool {
		u, err := getTarget(ns, "VllmService")
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return err == nil && m == stagedPrefix+rev2
	})
	registry.set(promoted("1", rev1), nil)
}

// A version whose location and revision tag disagree is not served, and the
// target keeps what it had: the registry, not the ModelPromotion, is wrong.
func TestALocationThatDisagreesWithItsRevisionIsRefused(t *testing.T) {
	ns := namespace(t)
	registry.set(s3Promoted("1", rev1, stagedPrefix+rev1), nil)
	if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", signedSpec())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pinned to rev1", func() bool {
		u, err := getTarget(ns, "VllmService")
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return err == nil && m == stagedPrefix+rev1
	})
	registry.set(s3Promoted("2", rev2, stagedPrefix+rev1), nil)
	eventually(t, "Ready=False InvalidPromotion", func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Reason == "InvalidPromotion" && strings.Contains(c.Message, rev2)
	})
	u, err := getTarget(ns, "VllmService")
	if m, _, _ := unstructured.NestedString(u.Object, "spec", "model"); err != nil || m != stagedPrefix+rev1 {
		t.Fatalf("target changed on an invalid promotion: %v %q", err, m)
	}
	registry.set(promoted("1", rev1), nil)
}

// No signature, no deployment: staged weights need a target that verifies them.
func TestAStagedRevisionNeedsASignature(t *testing.T) {
	for i, c := range []struct {
		kind string
		spec map[string]any
	}{{"VllmService", map[string]any{"cpu": "1"}}, {"FleetService", fleetSpec()}} {
		ns := namespace(t)
		registry.set(s3Promoted("1", rev1, stagedPrefix+rev1), nil)
		if err := k8s.Create(context.Background(), newPromotion(ns, c.kind, c.spec)); err != nil {
			t.Fatal(err)
		}
		eventually(t, fmt.Sprintf("case %d: InvalidTarget naming modelSignature", i), func() bool {
			c := condition(ns, promotionv1alpha1.ConditionReady)
			return c != nil && c.Reason == "InvalidTarget" && strings.Contains(c.Message, "modelSignature")
		})
		if _, err := getTarget(ns, c.kind); err == nil {
			t.Fatalf("case %d: an unsigned staged target was created", i)
		}
	}
	registry.set(promoted("1", rev1), nil)
}

// operatorReports writes the target's status as the operator would.
// observedGeneration nil leaves the field out, as FleetService and operators
// before 0.24.0 do.
func operatorReports(t *testing.T, ns, kind, phase, message string, observedGeneration *int64) {
	t.Helper()
	eventually(t, kind+" status "+phase, func() bool {
		u, err := getTarget(ns, kind)
		if err != nil {
			return false
		}
		st := map[string]any{"phase": phase, "message": message}
		if observedGeneration != nil {
			st["observedGeneration"] = *observedGeneration
		}
		u.Object["status"] = st
		return k8s.Status().Update(context.Background(), u) == nil
	})
}

func generationOf(t *testing.T, ns, kind string) int64 {
	t.Helper()
	u, err := getTarget(ns, kind)
	if err != nil {
		t.Fatal(err)
	}
	return u.GetGeneration()
}

func readyIs(ns string, s metav1.ConditionStatus, reason string) func() bool {
	return func() bool {
		c := condition(ns, promotionv1alpha1.ConditionReady)
		return c != nil && c.Status == s && c.Reason == reason
	}
}

// Finding F1 of the e2e on kind: a promoted revision that cannot start (its
// weights fail the signature check) left Ready=True while the previous one
// served. Ready now means the promoted spec serves, as the operator reports
// it for the generation just applied (operator ADR-0034).
func TestReadyMeansThePromotedRevisionServes(t *testing.T) {
	ns := namespace(t)
	registry.set(s3Promoted("1", rev1, stagedPrefix+rev1), nil)
	defer registry.set(promoted("1", rev1), nil)
	if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", signedSpec())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "VllmService on rev1", func() bool {
		u, err := getTarget(ns, "VllmService")
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return err == nil && m == stagedPrefix+rev1
	})
	g1 := generationOf(t, ns, "VllmService")
	operatorReports(t, ns, "VllmService", "Ready", "1/1 replicas ready and warm", &g1)
	eventually(t, "Ready=True Serving on rev1", readyIs(ns, metav1.ConditionTrue, "Serving"))

	// The registry promotes rev2: until the operator reports the new
	// generation, its Ready describes rev1 and must not be read as rev2's.
	registry.set(s3Promoted("2", rev2, stagedPrefix+rev2), nil)
	eventually(t, "VllmService on rev2", func() bool {
		u, err := getTarget(ns, "VllmService")
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return err == nil && m == stagedPrefix+rev2
	})
	eventually(t, "Ready=False RollingOut on a stale Ready", readyIs(ns, metav1.ConditionFalse, "RollingOut"))

	g2 := generationOf(t, ns, "VllmService")
	if g2 <= g1 {
		t.Fatalf("generation %d after re-pin, was %d", g2, g1)
	}
	operatorReports(t, ns, "VllmService", "Updating",
		"1/1 replicas ready; 0/1 on the current spec, rolling out; rollout stuck (ProgressDeadlineExceeded)", &g2)
	eventually(t, "Ready=False RolloutStuck", readyIs(ns, metav1.ConditionFalse, "RolloutStuck"))
	if c := condition(ns, promotionv1alpha1.ConditionReady); !strings.Contains(c.Message, rev2) {
		t.Fatalf("message %q does not name the promoted revision", c.Message)
	}

	operatorReports(t, ns, "VllmService", "Ready", "1/1 replicas ready and warm", &g2)
	eventually(t, "Ready=True Serving on rev2", readyIs(ns, metav1.ConditionTrue, "Serving"))
}

// Operator 0.25.0 (ADR-0035) writes the standard Ready condition; the bridge
// reads it before the phase. Through the real API server, so the condition
// must pass the operator's v0.25.0 schema.
func TestTheTargetsReadyConditionDecides(t *testing.T) {
	ns := namespace(t)
	registry.set(s3Promoted("1", rev1, stagedPrefix+rev1), nil)
	defer registry.set(promoted("1", rev1), nil)
	if err := k8s.Create(context.Background(), newPromotion(ns, "VllmService", signedSpec())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "VllmService on rev1", func() bool {
		u, err := getTarget(ns, "VllmService")
		m, _, _ := unstructured.NestedString(u.Object, "spec", "model")
		return err == nil && m == stagedPrefix+rev1
	})
	g := generationOf(t, ns, "VllmService")
	// The phase says Updating, the condition says stuck: RolloutStuck.
	operatorReportsReady(t, ns, "Updating", "False", "RolloutStuck", "1/1 replicas ready; rollout of the current spec not complete: 1 replica of the previous spec still running; rollout stuck (ProgressDeadlineExceeded)", g)
	eventually(t, "Ready=False RolloutStuck from the condition", readyIs(ns, metav1.ConditionFalse, "RolloutStuck"))
	operatorReportsReady(t, ns, "Ready", "True", "Serving", "1/1 replicas ready and warm", g)
	eventually(t, "Ready=True Serving from the condition", readyIs(ns, metav1.ConditionTrue, "Serving"))
}

func operatorReportsReady(t *testing.T, ns, phase, status, reason, message string, gen int64) {
	t.Helper()
	eventually(t, "VllmService Ready="+status+" "+reason, func() bool {
		u, err := getTarget(ns, "VllmService")
		if err != nil {
			return false
		}
		cond := func(typ, st, r, m string) map[string]any {
			return map[string]any{"type": typ, "status": st, "reason": r, "message": m,
				"lastTransitionTime": "2026-12-12T00:00:00Z", "observedGeneration": gen}
		}
		stalled := "False"
		if reason == "RolloutStuck" {
			stalled = "True"
		}
		u.Object["status"] = map[string]any{
			"phase": phase, "message": message, "observedGeneration": gen,
			"conditions": []any{
				cond("Ready", status, reason, message),
				cond("Reconciling", "False", reason, ""),
				cond("Stalled", stalled, "ProgressDeadlineExceeded", ""),
			},
		}
		return k8s.Status().Update(context.Background(), u) == nil
	})
}

func TestServingCondition(t *testing.T) {
	gen := func(n int64) *int64 { return &n }
	cases := []struct {
		name   string
		st     targetStatus
		ready  bool
		reason string
	}{
		{"not readable", targetStatus{}, false, "RollingOut"},
		{"no status yet", targetStatus{found: true, generation: 1}, false, "RollingOut"},
		{"ready for this generation", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Ready"}, true, "Serving"},
		{"ready for the previous generation", targetStatus{found: true, generation: 3, observedGeneration: gen(2), phase: "Ready"}, false, "RollingOut"},
		{"updating", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Updating", message: "0/1 on the current spec"}, false, "RollingOut"},
		{"stuck", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Updating", message: "rollout stuck (ProgressDeadlineExceeded)"}, false, "RolloutStuck"},
		{"warming", targetStatus{found: true, generation: 1, observedGeneration: gen(1), phase: "Warming"}, false, "RollingOut"},
		{"older operator: phase alone", targetStatus{found: true, generation: 5, phase: "Ready"}, true, "Serving"},
		// Operator 0.25.0 (ADR-0035): the Ready condition decides, the phase is not read.
		{"condition Ready=True", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Warming", ready: &targetCondition{status: "True", reason: "Serving", observedGeneration: gen(2)}}, true, "Serving"},
		{"condition Ready=True for the previous generation", targetStatus{found: true, generation: 3, observedGeneration: gen(3), phase: "Ready", ready: &targetCondition{status: "True", reason: "Serving", observedGeneration: gen(2)}}, false, "RollingOut"},
		{"condition rolling out", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Ready", ready: &targetCondition{status: "False", reason: "RollingOut", observedGeneration: gen(2)}}, false, "RollingOut"},
		{"condition stuck", targetStatus{found: true, generation: 2, observedGeneration: gen(2), phase: "Updating", ready: &targetCondition{status: "False", reason: "RolloutStuck", message: "1 replica of the previous spec still running", observedGeneration: gen(2)}}, false, "RolloutStuck"},
	}
	for _, c := range cases {
		ready, reason, _ := servingCondition(c.st)
		if ready != c.ready || reason != c.reason {
			t.Errorf("%s: got %v %s, want %v %s", c.name, ready, reason, c.ready, c.reason)
		}
	}
}
