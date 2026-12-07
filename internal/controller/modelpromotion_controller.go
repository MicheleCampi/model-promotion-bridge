// Package controller reconciles ModelPromotion: it reads which version a
// model registry promoted under an alias and keeps an operator resource on
// that revision.
package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	promotionv1alpha1 "github.com/MicheleCampi/model-promotion-bridge/api/v1alpha1"
	"github.com/MicheleCampi/model-promotion-bridge/internal/mlflow"
)

// FieldOwner is the server-side apply manager of the targets.
const FieldOwner = "model-promotion-bridge"

// Registry resolves an alias; the controller builds one per reconcile from
// the ModelPromotion's URL and credentials.
type Registry interface {
	Resolve(ctx context.Context, model, alias, revisionTag string) (mlflow.Promoted, error)
}

// ModelPromotionReconciler reconciles a ModelPromotion.
type ModelPromotionReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads Secrets straight from the API server: through the
	// cache, the manager would list, watch and hold every Secret of the
	// cluster in memory to read one.
	APIReader client.Reader
	Recorder  events.EventRecorder
	// NewRegistry is replaceable in tests; nil means MLflow over HTTP.
	NewRegistry func(url string, creds mlflow.Credentials) Registry
}

// +kubebuilder:rbac:groups=promotion.michelecampi.dev,resources=modelpromotions,verbs=get;list;watch
// +kubebuilder:rbac:groups=promotion.michelecampi.dev,resources=modelpromotions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inference.michelecampi.dev,resources=fleetservices;vllmservices,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile reads the registry and applies the target. It never deletes or
// rolls back a target on a registry error: what is serving keeps serving.
func (r *ModelPromotionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var mp promotionv1alpha1.ModelPromotion
	if err := r.Get(ctx, req.NamespacedName, &mp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := mp.DeepCopy()
	gen := mp.Generation
	set := func(t string, s metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&mp.Status.Conditions, metav1.Condition{
			Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen,
		})
	}
	interval := mp.Spec.Interval.Duration
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	result := ctrl.Result{RequeueAfter: interval}

	defer func() {
		mp.Status.ObservedGeneration = gen
		if err := r.Status().Patch(ctx, &mp, client.MergeFrom(before)); err != nil && !apierrors.IsNotFound(err) {
			log.Error(err, "status update")
		}
	}()

	if mp.Spec.Suspend {
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "Suspended", "spec.suspend is true: the registry is not read and the target is left as it is")
		return ctrl.Result{}, nil
	}

	creds, err := r.credentials(ctx, &mp)
	if err != nil {
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "CredentialsUnavailable", err.Error())
		return ctrl.Result{}, err
	}
	reg := r.registry(mp.Spec.Registry.URL, creds)
	p, err := reg.Resolve(ctx, mp.Spec.Model, mp.Spec.Alias, mp.Spec.RevisionTag)
	switch {
	case errors.Is(err, mlflow.ErrNothingPromoted):
		set(promotionv1alpha1.ConditionRegistryAvailable, metav1.ConditionTrue, "Answered", "the registry answered")
		set(promotionv1alpha1.ConditionResolved, metav1.ConditionFalse, "NothingPromoted", err.Error())
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "NothingPromoted", "nothing to serve; the target is left as it is")
		return result, nil
	case err != nil:
		set(promotionv1alpha1.ConditionRegistryAvailable, metav1.ConditionFalse, "RegistryUnavailable", err.Error())
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "RegistryUnavailable", "registry outage; the target is left as it is")
		// Returned so the work queue retries with exponential backoff.
		return ctrl.Result{}, err
	}
	now := metav1.Now()
	mp.Status.LastResolveTime = &now
	set(promotionv1alpha1.ConditionRegistryAvailable, metav1.ConditionTrue, "Answered", "the registry answered")
	set(promotionv1alpha1.ConditionResolved, metav1.ConditionTrue, "Resolved",
		fmt.Sprintf("%s@%s is version %s, revision %s", p.Name, p.Alias, p.Version, p.Revision))

	target, err := buildTarget(&mp, p)
	switch {
	case errors.Is(err, errInvalidPromotion):
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "InvalidPromotion", err.Error()+"; the target is left as it is")
		return result, nil // the registry can fix it: read it again at the interval
	case err != nil:
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "InvalidTarget", err.Error())
		return ctrl.Result{}, nil // a spec error: retrying cannot fix it, an edit will
	}
	if err := controllerutil.SetControllerReference(&mp, target, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(target), client.FieldOwner(FieldOwner), client.ForceOwnership); err != nil {
		// Includes the operator's CRD refusing a field (".spec.template.gpuz:
		// field not declared in schema"): the message names it. The API server
		// answers that with a 500, so it is retried with backoff until the
		// spec is edited, rather than guessed apart from a real server error.
		set(promotionv1alpha1.ConditionReady, metav1.ConditionFalse, "ApplyFailed", err.Error())
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if mp.Status.Revision != p.Revision {
		r.Recorder.Eventf(&mp, target, corev1.EventTypeNormal, "Promoted", "Apply",
			"%s %s now serves %s@%s version %s, revision %s (was %q)",
			mp.Spec.Target.Kind, mp.Spec.Target.Name, p.Name, p.Alias, p.Version, p.Revision, mp.Status.Revision)
	}
	mp.Status.Version = p.Version
	mp.Status.Revision = p.Revision
	mp.Status.TargetPhase = r.targetPhase(ctx, target)
	set(promotionv1alpha1.ConditionReady, metav1.ConditionTrue, "Applied",
		fmt.Sprintf("%s %s pinned to revision %s", mp.Spec.Target.Kind, mp.Spec.Target.Name, p.Revision))
	return result, nil
}

func (r *ModelPromotionReconciler) registry(url string, creds mlflow.Credentials) Registry {
	if r.NewRegistry != nil {
		return r.NewRegistry(url, creds)
	}
	return mlflow.NewClient(url, creds)
}

func (r *ModelPromotionReconciler) credentials(ctx context.Context, mp *promotionv1alpha1.ModelPromotion) (mlflow.Credentials, error) {
	ref := mp.Spec.Registry.CredentialsSecretRef
	if ref == nil {
		return mlflow.Credentials{}, nil
	}
	var s corev1.Secret
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: mp.Namespace, Name: ref.Name}, &s); err != nil {
		return mlflow.Credentials{}, fmt.Errorf("credentials Secret %s: %w", ref.Name, err)
	}
	return mlflow.Credentials{
		Token: string(s.Data["token"]), Username: string(s.Data["username"]), Password: string(s.Data["password"]),
	}, nil
}

// targetPhase reads status.phase the operator wrote on the target, if any.
func (r *ModelPromotionReconciler) targetPhase(ctx context.Context, target *unstructured.Unstructured) string {
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(target.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKeyFromObject(target), got); err != nil {
		return ""
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	return phase
}

// SetupWithManager watches ModelPromotions and the targets they own, so an
// edit to a target by hand is reverted at once rather than at the next poll.
func (r *ModelPromotionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	fleet := &unstructured.Unstructured{}
	fleet.SetGroupVersionKind(OperatorGroupVersion.WithKind("FleetService"))
	vllm := &unstructured.Unstructured{}
	vllm.SetGroupVersionKind(OperatorGroupVersion.WithKind("VllmService"))
	return ctrl.NewControllerManagedBy(mgr).
		For(&promotionv1alpha1.ModelPromotion{}).
		Owns(fleet).
		Owns(vllm).
		Named("modelpromotion").
		Complete(r)
}
