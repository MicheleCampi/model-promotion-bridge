package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types set on a ModelPromotion.
const (
	// ConditionReady is True when the target serves the revision the registry
	// promoted, as far as this controller can make it so: the target was
	// applied with that revision pinned.
	ConditionReady = "Ready"
	// ConditionResolved is True when the registry answered with a promoted
	// version that carries a revision.
	ConditionResolved = "Resolved"
	// ConditionRegistryAvailable is False when the registry could not answer.
	// An outage is never reported as "nothing promoted".
	ConditionRegistryAvailable = "RegistryAvailable"
)

// RegistrySpec says where the model registry is and how to authenticate.
type RegistrySpec struct {
	// URL of the MLflow tracking server, e.g. http://mlflow.mlflow:5000.
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`

	// CredentialsSecretRef names a Secret in the same namespace holding either
	// a "token" key (sent as a bearer token) or "username" and "password"
	// (sent as basic auth), the same credentials MLflow's own client reads
	// from MLFLOW_TRACKING_TOKEN or MLFLOW_TRACKING_USERNAME/PASSWORD.
	// +optional
	CredentialsSecretRef *LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// LocalObjectReference names an object in the same namespace.
type LocalObjectReference struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// TargetSpec is the operator resource this promotion keeps on the promoted
// revision. It is created in the namespace of the ModelPromotion and owned by
// it.
type TargetSpec struct {
	// Kind of the vllm-coldstart-operator resource to manage.
	// +kubebuilder:validation:Enum=FleetService;VllmService
	Kind string `json:"kind"`

	// Name of the resource to manage.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Spec of the target without model and revision, which come from the
	// registry: spec.model must be absent, and extraArgs must not carry
	// --revision or --tokenizer-revision. A version with an s3:// source is
	// served only by a VllmService whose spec has modelSignature, so the pod
	// verifies the weights before vLLM starts. The API server validates the
	// rest against the operator's own CRD when the target is applied.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Spec apiextensionsv1.JSON `json:"spec"`
}

// ModelPromotionSpec declares which registry alias a served model follows.
// +kubebuilder:validation:XValidation:rule="self.alias.lowerAscii() != 'latest'",message="alias latest is reserved: MLflow resolves it to the newest registered version, not to a promotion"
type ModelPromotionSpec struct {
	Registry RegistrySpec `json:"registry"`

	// Model is the registered model name.
	// +kubebuilder:validation:MinLength=1
	Model string `json:"model"`

	// Alias to follow.
	// +kubebuilder:default=production
	// +kubebuilder:validation:MinLength=1
	// +optional
	Alias string `json:"alias,omitempty"`

	// RevisionTag is the tag on the model version that holds the revision to
	// pin (a Hugging Face commit). A promoted version without it is refused.
	// A version whose source is an s3:// location of staged weights must end
	// in that revision (<bucket>/<model>/<revision>), or it is refused.
	// +kubebuilder:default=hf_revision
	// +optional
	RevisionTag string `json:"revisionTag,omitempty"`

	Target TargetSpec `json:"target"`

	// Interval between two reads of the registry.
	// +kubebuilder:default="5m"
	// +optional
	Interval metav1.Duration `json:"interval,omitempty"`

	// Suspend stops reading the registry and leaves the target as it is.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ModelPromotionStatus records what the registry promoted and what was applied.
type ModelPromotionStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Version is the registry version the alias pointed at when last applied.
	// +optional
	Version string `json:"version,omitempty"`

	// Revision is the revision pinned on the target.
	// +optional
	Revision string `json:"revision,omitempty"`

	// TargetPhase mirrors status.phase of the target, as the operator reports it.
	// +optional
	TargetPhase string `json:"targetPhase,omitempty"`

	// LastResolveTime is when the registry last answered.
	// +optional
	LastResolveTime *metav1.Time `json:"lastResolveTime,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ModelPromotion keeps an operator resource on the revision a model registry
// promoted under an alias.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mp,categories=inference
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model`
// +kubebuilder:printcolumn:name="Alias",type=string,JSONPath=`.spec.alias`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.revision`,priority=1
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.status.targetPhase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ModelPromotion struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelPromotionSpec   `json:"spec"`
	Status ModelPromotionStatus `json:"status,omitempty"`
}

// ModelPromotionList is a list of ModelPromotion.
//
// +kubebuilder:object:root=true
type ModelPromotionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelPromotion `json:"items"`
}
