package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	promotionv1alpha1 "github.com/MicheleCampi/model-promotion-bridge/api/v1alpha1"
	"github.com/MicheleCampi/model-promotion-bridge/internal/mlflow"
)

// OperatorGroupVersion is the API of vllm-coldstart-operator (v0.23.0 serves
// only v1alpha1 for FleetService and VllmService).
var OperatorGroupVersion = schema.GroupVersion{Group: "inference.michelecampi.dev", Version: "v1alpha1"}

// ProvenancePrefix keys the annotations that record where the revision came
// from: the --revision argument is what takes effect, the annotations are what
// a reader who does not know vLLM's flags can audit.
const ProvenancePrefix = "model.michelecampi.dev"

// pinFlags would compete with the pin: a second --revision makes the effective
// pin depend on argument order, a --tokenizer-revision serves the pinned
// weights with a tokenizer from elsewhere (vLLM gives the tokenizer the
// model's revision unless told otherwise).
var pinFlags = []string{"--revision", "--tokenizer-revision"}

// errInvalidTarget marks a spec that no registry answer can fix.
var errInvalidTarget = errors.New("invalid target")

// buildTarget renders the operator resource that serves exactly the promoted
// revision. The operator has no field for a revision, so the pin travels as a
// vLLM argument, in spec.extraArgs (VllmService) or spec.template.extraArgs
// (FleetService).
func buildTarget(mp *promotionv1alpha1.ModelPromotion, p mlflow.Promoted) (*unstructured.Unstructured, error) {
	spec := map[string]any{}
	if len(mp.Spec.Target.Spec.Raw) > 0 {
		if err := json.Unmarshal(mp.Spec.Target.Spec.Raw, &spec); err != nil {
			return nil, fmt.Errorf("%w: spec.target.spec: %w", errInvalidTarget, err)
		}
	}
	if _, ok := spec["model"]; ok {
		return nil, fmt.Errorf("%w: spec.target.spec.model must be absent, the registry decides the model", errInvalidTarget)
	}
	pod := spec
	argsPath := "spec.target.spec.extraArgs"
	if mp.Spec.Target.Kind == "FleetService" {
		tpl, ok := spec["template"].(map[string]any)
		if !ok {
			tpl = map[string]any{}
			spec["template"] = tpl
		}
		pod = tpl
		argsPath = "spec.target.spec.template.extraArgs"
		if _, ok := spec["replicas"]; !ok {
			spec["replicas"] = int64(1) // required by the FleetService CRD
		}
	}
	var args []any
	if raw, ok := pod["extraArgs"]; ok {
		if args, ok = raw.([]any); !ok {
			return nil, fmt.Errorf("%w: %s must be a list", errInvalidTarget, argsPath)
		}
	}
	for _, a := range args {
		s, _ := a.(string)
		flag := strings.SplitN(s, "=", 2)[0]
		for _, f := range pinFlags {
			if flag == f {
				return nil, fmt.Errorf("%w: %s carries %s; the controller owns the revision pin", errInvalidTarget, argsPath, f)
			}
		}
	}
	pod["extraArgs"] = append(args, "--revision", p.Revision)
	spec["model"] = p.HFRepo()

	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(OperatorGroupVersion.WithKind(mp.Spec.Target.Kind))
	u.SetName(mp.Spec.Target.Name)
	u.SetNamespace(mp.Namespace)
	u.SetAnnotations(map[string]string{
		ProvenancePrefix + "/registry-name":    p.Name,
		ProvenancePrefix + "/registry-version": p.Version,
		ProvenancePrefix + "/registry-alias":   p.Alias,
		ProvenancePrefix + "/source":           p.Source,
		ProvenancePrefix + "/revision":         p.Revision,
	})
	u.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "model-promotion-bridge"})
	return u, nil
}
