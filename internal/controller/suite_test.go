package controller

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	promotionv1alpha1 "github.com/MicheleCampi/model-promotion-bridge/api/v1alpha1"
	"github.com/MicheleCampi/model-promotion-bridge/internal/mlflow"
)

// fakeRegistry stands in for MLflow inside the envtest suite; the HTTP client
// itself is tested in internal/mlflow against answers a real MLflow sent.
type fakeRegistry struct {
	mu       sync.Mutex
	promoted mlflow.Promoted
	err      error
}

func (f *fakeRegistry) set(p mlflow.Promoted, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promoted, f.err = p, err
}

func (f *fakeRegistry) Resolve(_ context.Context, model, alias, _ string) (mlflow.Promoted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return mlflow.Promoted{}, f.err
	}
	p := f.promoted
	p.Name, p.Alias = model, alias
	return p, nil
}

var (
	k8s      client.Client
	registry = &fakeRegistry{}
)

// TestMain starts a real kube-apiserver and etcd (envtest) with this repo's
// CRD and the CRDs of vllm-coldstart-operator v0.24.0, so every target the
// controller applies is validated by the operator's own schema.
func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(os.Stderr)))
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd"),
			filepath.Join("testdata", "operator-v0.24.0-crds.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		panic(err)
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(promotionv1alpha1.AddToScheme(scheme))
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		panic(err)
	}
	r := &ModelPromotionReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), APIReader: mgr.GetAPIReader(),
		Recorder:    mgr.GetEventRecorder("model-promotion-bridge"),
		NewRegistry: func(string, mlflow.Credentials) Registry { return registry },
	}
	if err := r.SetupWithManager(mgr); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	}()
	k8s, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cancel()
	time.Sleep(200 * time.Millisecond)
	_ = env.Stop()
	os.Exit(code)
}
