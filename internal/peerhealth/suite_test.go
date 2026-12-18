package peerhealth

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap/zapcore"

	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	selfnoderemediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
)

func TestPeerHealth(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "PeerHealth Suite")
}

const nodeName = "somenode"

var cfg *rest.Config
var k8sClient client.Client
var reader *ReaderWrapper
var testEnv *envtest.Environment
var snrReconciler *controller.SelfNodeRemediationReconciler
var cancelFunc context.CancelFunc
var peerTrust *boundary.Trust

var _ = BeforeSuite(func() {
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.RFC3339NanoTimeEncoder,
	}
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseFlagOptions(&opts)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = selfnoderemediationv1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	//+kubebuilder:scaffold:scheme

	gracefulShutdown := 0 * time.Second
	Expect(err).ToNot(HaveOccurred())
	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme.Scheme,
		LeaderElection:          false,
		Metrics:                 metricsServer.Options{BindAddress: "0"},
		GracefulShutdownTimeout: &gracefulShutdown,
	})
	Expect(err).ToNot(HaveOccurred())

	k8sClient = k8sManager.GetClient()
	Expect(k8sClient).ToNot(BeNil())

	originalReader := k8sManager.GetAPIReader()
	Expect(originalReader).ToNot(BeNil())

	reader = &ReaderWrapper{
		Reader: originalReader,
	}

	// we need a reconciler for getting last SNR namespace
	peerTrust, err = boundary.NewTrust("self-node-remediation", boundary.WithTrustedNamespaces("default"))
	Expect(err).ToNot(HaveOccurred())
	peerGate, err := boundary.NewGate(peerTrust,
		boundary.WithClient(k8sClient),
		boundary.WithRecorder(record.NewFakeRecorder(1000)),
		boundary.WithOwnedFinalizers(controller.SNRFinalizer))
	Expect(err).ToNot(HaveOccurred())
	snrReconciler = &controller.SelfNodeRemediationReconciler{
		Client:     k8sClient,
		Log:        ctrl.Log.WithName("controllers").WithName("self-node-remediation-controller").WithName("peer node"),
		MyNodeName: nodeName,
		Recorder:   record.NewFakeRecorder(1000),
		Gate:       peerGate,
	}
	err = snrReconciler.SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	var ctx context.Context
	ctx, cancelFunc = context.WithCancel(ctrl.SetupSignalHandler())
	go func() {
		defer GinkgoRecover()
		err = k8sManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred())
	}()

})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancelFunc()
	Expect(testEnv.Stop()).To(Succeed())
})

type ReaderWrapper struct {
	client.Reader
	mu    sync.RWMutex
	delay *time.Duration
	err   error
}

func (r *ReaderWrapper) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.mu.RLock()
	d, e := r.delay, r.err
	r.mu.RUnlock()

	if d != nil {
		time.Sleep(*d)
	}
	if e != nil {
		return e
	}

	return r.Reader.List(ctx, list, opts...)
}
