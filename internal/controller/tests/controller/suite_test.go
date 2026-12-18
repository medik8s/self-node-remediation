/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package testcontroler

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsServer "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	_ "github.com/openshift/api/machine/v1beta1/zz_generated.crd-manifests"

	selfnoderemediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/apicheck"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
	"github.com/medik8s/self-node-remediation/v5/internal/controller/tests/shared"
	"github.com/medik8s/self-node-remediation/v5/internal/peers"
	"github.com/medik8s/self-node-remediation/v5/internal/reboot"
	"github.com/medik8s/self-node-remediation/v5/internal/watchdog"
	//+kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	testEnv                    *envtest.Environment
	dummyDog                   watchdog.FakeWatchdog
	unhealthyNode, peerNode    = &v1.Node{}, &v1.Node{}
	cancelFunc                 context.CancelFunc
	k8sClient                  *shared.K8sClientWrapper
	fakeRecorder               *record.FakeRecorder
	snrConfig                  *selfnoderemediationv1alpha1.SelfNodeRemediationConfig
	apiConnectivityCheckConfig *apicheck.ApiConnectivityCheckConfig
	cfg                        *rest.Config
	// boundaryTrust is package-level so specs can pass it to the peerhealth
	// server they start (the health-check serving path is gated too).
	boundaryTrust *boundary.Trust
)

var unhealthyNodeNamespacedName = client.ObjectKey{
	Name:      shared.UnhealthyNodeName,
	Namespace: "",
}
var peerNodeNamespacedName = client.ObjectKey{
	Name:      shared.PeerNodeName,
	Namespace: "",
}

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "SNR Controller Test Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	testScheme := runtime.NewScheme()

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDInstallOptions: envtest.CRDInstallOptions{
			Scheme: testScheme,
			Paths: []string{
				filepath.Join("../../../..", "vendor", "github.com", "openshift", "api", "machine", "v1beta1", "zz_generated.crd-manifests", "0000_10_machine-api_01_machinehealthchecks.crd.yaml"),
				filepath.Join("../../../..", "vendor", "github.com", "openshift", "api", "machine", "v1beta1", "zz_generated.crd-manifests", "0000_10_machine-api_01_machines-Default.crd.yaml"),
				filepath.Join("../../../..", "config", "crd", "bases"),
			},
			ErrorIfPathMissing: true,
		},
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	Expect(scheme.AddToScheme(testScheme)).To(Succeed())
	Expect(machinev1beta1.Install(testScheme)).To(Succeed())
	Expect(selfnoderemediationv1alpha1.AddToScheme(testScheme)).To(Succeed())

	//+kubebuilder:scaffold:scheme

	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  testScheme,
		Metrics: metricsServer.Options{BindAddress: "0"},
	})
	Expect(err).ToNot(HaveOccurred())

	k8sClient = &shared.K8sClientWrapper{
		Client:                  k8sManager.GetClient(),
		Reader:                  k8sManager.GetAPIReader(),
		SimulatedFailureMessage: "simulation of client error for delete when listing namespace",
	}
	Expect(k8sClient).ToNot(BeNil())

	nsToCreate := &v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: shared.Namespace,
		},
	}
	Expect(k8sClient.Create(context.Background(), nsToCreate)).To(Succeed())

	//mock deployment ns
	_ = os.Setenv("DEPLOYMENT_NAMESPACE", nsToCreate.Name)
	_ = os.Setenv("SELF_NODE_REMEDIATION_IMAGE", shared.DsDummyImageName)

	dummyDog = watchdog.NewFake(true)
	err = k8sManager.Add(dummyDog)
	Expect(err).ToNot(HaveOccurred())
	err = (&controller.SelfNodeRemediationConfigReconciler{
		Client:                   k8sManager.GetClient(),
		Cache:                    k8sManager.GetCache(),
		Log:                      ctrl.Log.WithName("controllers").WithName("self-node-remediation-config-controller"),
		InstallFileFolder:        "../../../../install/",
		Scheme:                   testScheme,
		Namespace:                shared.Namespace,
		RebootDurationCalculator: shared.MockRebootDurationCalculator{},
	}).SetupWithManager(k8sManager)

	// peers need their own node on start
	unhealthyNode = getNode(shared.UnhealthyNodeName)
	Expect(k8sClient.Create(context.Background(), unhealthyNode)).To(Succeed(), "failed to create unhealthy node")

	peerNode = getNode(shared.PeerNodeName)
	Expect(k8sClient.Create(context.Background(), peerNode)).To(Succeed(), "failed to create peer node")

	peerApiServerTimeout := 5 * time.Second
	peers := peers.New(shared.UnhealthyNodeName, shared.PeerUpdateInterval, k8sClient, ctrl.Log.WithName("peers"), peerApiServerTimeout)
	err = k8sManager.Add(peers)
	Expect(err).ToNot(HaveOccurred())

	rebooter := reboot.NewWatchdogRebooter(dummyDog, ctrl.Log.WithName("rebooter"))
	apiConnectivityCheckConfig = &apicheck.ApiConnectivityCheckConfig{
		Log:                    ctrl.Log.WithName("api-check"),
		MyNodeName:             shared.UnhealthyNodeName,
		CheckInterval:          shared.ApiCheckInterval,
		MaxErrorsThreshold:     shared.MaxErrorThreshold,
		Peers:                  peers,
		Rebooter:               rebooter,
		Cfg:                    cfg,
		MinPeersForRemediation: shared.MinPeersForRemediation,
	}
	apiCheck := apicheck.New(apiConnectivityCheckConfig, nil)
	err = k8sManager.Add(apiCheck)
	Expect(err).ToNot(HaveOccurred())

	fakeRecorder = record.NewFakeRecorder(1000)
	// The trusted-namespace boundary mirrors a deployment in
	// shared.Namespace; snrNamespace (where existing tests place CRs) is
	// added as a trusted namespace the way the deployment-level env knob
	// would. Foreign namespaces for the boundary tests are not in the set.
	boundaryTrust, err = boundary.NewTrust(shared.Namespace, boundary.WithTrustedNamespaces(snrNamespace))
	Expect(err).ToNot(HaveOccurred())
	boundaryGate, err := boundary.NewGate(boundaryTrust,
		boundary.WithClient(k8sClient),
		boundary.WithRecorder(fakeRecorder),
		boundary.WithKind("SelfNodeRemediation"),
		boundary.WithOwnedFinalizers(controller.SNRFinalizer),
	)
	Expect(err).ToNot(HaveOccurred())
	// reconciler for unhealthy node
	err = ctrl.NewControllerManagedBy(k8sManager).
		For(&selfnoderemediationv1alpha1.SelfNodeRemediation{}).
		Named("controller-test-unhealthy-node").
		Complete(&controller.GatedReconciler{
			Gate: boundaryGate,
			Next: &controller.SelfNodeRemediationReconciler{
				Client:                   k8sClient,
				Log:                      ctrl.Log.WithName("controllers").WithName("self-node-remediation-controller").WithName("unhealthy node"),
				Rebooter:                 rebooter,
				RebootDurationCalculator: nil,
				MyNodeName:               shared.UnhealthyNodeName,
				MyNamespace:              shared.Namespace,
				Recorder:                 fakeRecorder,
				IsAgent:                  true,
			},
		})
	Expect(err).ToNot(HaveOccurred())

	// reconciler for manager running on peer node
	err = ctrl.NewControllerManagedBy(k8sManager).
		For(&selfnoderemediationv1alpha1.SelfNodeRemediation{}).
		Named("controller-test-manager-node").
		Complete(&controller.GatedReconciler{
			Gate: boundaryGate,
			Next: &controller.SelfNodeRemediationReconciler{
				Client:                   k8sClient,
				Log:                      ctrl.Log.WithName("controllers").WithName("self-node-remediation-controller").WithName("manager node"),
				MyNodeName:               shared.PeerNodeName,
				MyNamespace:              shared.Namespace,
				Rebooter:                 nil,
				RebootDurationCalculator: shared.MockRebootDurationCalculator{},
				Recorder:                 fakeRecorder,
				IsAgent:                  false,
			},
		})
	Expect(err).ToNot(HaveOccurred())

	var ctx context.Context
	ctx, cancelFunc = context.WithCancel(ctrl.SetupSignalHandler())

	go func() {
		defer GinkgoRecover()
		err = k8sManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred())
	}()

})

func getNode(name string) *v1.Node {
	node := &v1.Node{}
	node.Name = name
	node.Labels = make(map[string]string)
	node.Labels["kubernetes.io/hostname"] = name

	return node
}

var _ = AfterSuite(func() {
	cancelFunc()
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())

})
