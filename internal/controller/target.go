package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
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

// errInvalidPromotion marks a registry version that must not be served as it
// is: an edit in the registry fixes it, not an edit of the ModelPromotion.
var errInvalidPromotion = errors.New("invalid promotion")

// signatureField is the operator's field (v0.23.0, ADR-0033) that makes a pod
// verify the weights' OpenSSF Model Signing signature before vLLM starts.
const signatureField = "modelSignature"

// buildTarget renders the operator resource that serves exactly the promoted
// revision. For a Hugging Face source the operator has no field for a
// revision, so the pin travels as a vLLM argument, in spec.extraArgs
// (VllmService) or spec.template.extraArgs (FleetService). For an s3:// source
// the location itself is the pin, and the target must verify the signature.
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
	switch {
	case strings.HasPrefix(p.Source, "s3://"):
		// Staged weights: the location names one revision (the staging
		// layout is <bucket>/<model>/<commit>), the operator copies it and
		// checks it against model.sig. The location is the pin, so no
		// --revision; it must agree with the version's revision tag.
		uri := strings.TrimRight(p.Source, "/")
		if path.Base(uri) != p.Revision {
			return nil, fmt.Errorf("%w: version %s has source %s, which does not end in its revision tag %s", errInvalidPromotion, p.Version, uri, p.Revision)
		}
		if _, ok := spec[signatureField]; !ok || mp.Spec.Target.Kind != "VllmService" {
			return nil, fmt.Errorf("%w: an s3:// source is served only by a VllmService with spec.target.spec.%s: weights from a bucket run only if their signature verifies", errInvalidTarget, signatureField)
		}
		spec["model"] = uri
	default:
		pod["extraArgs"] = append(args, "--revision", p.Revision)
		spec["model"] = p.HFRepo()
	}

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
