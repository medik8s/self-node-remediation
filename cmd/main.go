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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/medik8s/common/pkg/boundary"
	"github.com/pkg/errors"
	"go.uber.org/zap/zapcore"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	pkgruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	runtimecache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	openshifttls "github.com/openshift/controller-runtime-common/pkg/tls"

	selfnoderemediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/apicheck"
	"github.com/medik8s/self-node-remediation/v5/internal/certificates"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
	"github.com/medik8s/self-node-remediation/v5/internal/controlplane"
	"github.com/medik8s/self-node-remediation/v5/internal/peerhealth"
	"github.com/medik8s/self-node-remediation/v5/internal/peers"
	"github.com/medik8s/self-node-remediation/v5/internal/reboot"
	"github.com/medik8s/self-node-remediation/v5/internal/snrconfighelper"
	"github.com/medik8s/self-node-remediation/v5/internal/template"
	"github.com/medik8s/self-node-remediation/v5/internal/utils"
	"github.com/medik8s/self-node-remediation/v5/internal/watchdog"
	webhookv1alpha1 "github.com/medik8s/self-node-remediation/v5/internal/webhook/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/version"
	//+kubebuilder:scaffold:imports
)

const (
	nodeNameEnvVar    = "MY_NODE_NAME"
	machineAnnotation = "machine.openshift.io/machine"
	WebhookCertDir    = "/apiserver.local.config/certificates"
	WebhookCertName   = "apiserver.crt"
	WebhookKeyName    = "apiserver.key"
)

var (
	scheme   = pkgruntime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(selfnoderemediationv1alpha1.AddToScheme(scheme))
	utilruntime.Must(machinev1beta1.AddToScheme(scheme))
	utilruntime.Must(configv1.Install(scheme))
	//+kubebuilder:scaffold:scheme
}

//+kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get;list;watch

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var enableHTTP2 bool
	var isManager bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false, "If HTTP/2 should be enabled for the metrics and webhook servers.")
	flag.BoolVar(&isManager, "is-manager", false,
		"Used to differentiate between the self node remediation agents that runs in a daemonset to the 'manager' that only"+
			"reconciles the config CRD and installs the DS")
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.RFC3339NanoTimeEncoder,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	printVersion()

	// TLS options for metric and webhook servers:
	// disable HTTP/2 for mitigating relevant CVEs unless configured otherwise
	var tlsOpts []func(*tls.Config)
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			c.NextProtos = []string{"http/1.1"}
		})
		setupLog.Info("HTTP/2 for metrics and webhook server disabled")
	} else {
		setupLog.Info("HTTP/2 for metrics and webhook server enabled")
	}

	// Create k8s client to fetch TLS profile from API server
	cfg := ctrl.GetConfigOrDie()
	setupClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create setup client")
		os.Exit(1)
	}

	// Fetch the TLS profile from the APIServer resource
	isOpenShift := true
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer fetchCancel()
	tlsProfile, err := openshifttls.FetchAPIServerTLSProfile(fetchCtx, setupClient)
	if err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			setupLog.Info("Not on OpenShift, using default TLS settings")
			isOpenShift = false
		} else {
			setupLog.Error(err, "failed to fetch TLS profile")
			os.Exit(1)
		}
	}

	// Create the TLS configuration function for the server endpoints
	if isOpenShift {
		tlsConfig, unsupported := openshifttls.NewTLSConfigFromProfile(tlsProfile)
		if len(unsupported) > 0 {
			setupLog.Info("Unsupported TLS ciphers ignored", "ciphers", unsupported)
		}
		tlsOpts = append(tlsOpts, tlsConfig)
	}

	// Configure cache options based on manager vs agent mode
	// Motivation: In large clusters (e.g., 1000+ nodes), each agent pod's cache can consume
	// significant memory by watching and storing cluster-wide resources. Node-scoped caching
	// reduces per-agent memory footprint by limiting the cache to only the resources needed
	// for this specific node, preventing memory bloat as cluster size grows.
	var cacheOpts runtimecache.Options
	if !isManager {
		// Agent mode: scope cache to node-local resources only
		myNodeName := os.Getenv(nodeNameEnvVar)
		if myNodeName == "" {
			setupLog.Error(errors.New("failed to get own node name"), "node name was empty",
				"env var name", nodeNameEnvVar)
			os.Exit(1)
		}

		ns, err := utils.GetDeploymentNamespace()
		if err != nil {
			setupLog.Error(err, "unable to get the deployment namespace for cache scoping")
			os.Exit(1)
		}

		setupLog.Info("Configuring node-scoped cache for agent mode", "nodeName", myNodeName, "namespace", ns)
		cacheOpts = runtimecache.Options{
			ByObject: map[client.Object]runtimecache.ByObject{
				// Scope Pods to this node only
				// Without scoping: cache would watch all pods in the cluster
				// With scoping: cache only stores pods scheduled on this node
				&corev1.Pod{}: {
					Field: fields.SelectorFromSet(fields.Set{
						"spec.nodeName": myNodeName,
					}),
				},
				// Scope Nodes to this node only
				// Note: Peers component needs all nodes, so it uses GetAPIReader() to bypass cache
				&corev1.Node{}: {
					Field: fields.SelectorFromSet(fields.Set{
						"metadata.name": myNodeName,
					}),
				},
				// Scope Secrets to SNR namespace only
				// Prevents caching secrets from all namespaces cluster-wide
				&corev1.Secret{}: {
					Namespaces: map[string]runtimecache.Config{
						ns: {},
					},
				},
				// VolumeAttachment: No cache scoping available
				// - API server doesn't support spec.nodeName field selector (only metadata.name/namespace)
			},
		}
	}
	// Manager mode uses default (cluster-wide) cache

	// Note: In agent mode with scoped cache, reads of out-of-scope resources
	// (e.g., Pods on other nodes) will return NotFound from the cache.
	// This is intentional - agents should only need node-local resources.
	// If out-of-scope reads are needed, use mgr.GetAPIReader() for direct API access.

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Metrics: server.Options{
			BindAddress:    metricsAddr,
			SecureServing:  true,
			FilterProvider: filters.WithAuthenticationAndAuthorization,
			TLSOpts:        tlsOpts,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "547f6cb6.medik8s.io",
		WebhookServer:          getWebhookServer(tlsOpts, setupLog),
		Cache:                  cacheOpts,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := utils.InitOutOfServiceTaintFlagsWithRetry(context.Background(), mgr.GetConfig()); err != nil {
		setupLog.Error(err, "unable to verify out-of-service taint support. out-of-service taint isn't supported")
	}

	mgrCtx, mgrCtxCancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer mgrCtxCancel()

	if isManager {
		initSelfNodeRemediationManager(mgr)
	} else {
		initSelfNodeRemediationAgent(mgr)
	}

	// Set up the TLS security profile watcher controller.
	// This will trigger a graceful shutdown when the TLS profile changes
	if isOpenShift {
		watcher := &openshifttls.SecurityProfileWatcher{
			Client:                mgr.GetClient(),
			InitialTLSProfileSpec: tlsProfile,
			OnProfileChange: func(_ context.Context, _, _ configv1.TLSProfileSpec) {
				setupLog.Info("TLS profile changed, restarting")
				mgrCtxCancel()
			},
		}
		if err := watcher.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to set up TLS profile watcher")
			os.Exit(1)
		}
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(mgrCtx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func initSelfNodeRemediationManager(mgr manager.Manager) {
	setupLog.Info("Starting as a manager that installs the daemonset")

	if err := webhookv1alpha1.SetupSNRConfigWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "SelfNodeRemediationConfig")
		os.Exit(1)
	}

	if err := webhookv1alpha1.SetupSNRTemplateWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "SelfNodeRemediationTemplate")
		os.Exit(1)
	}

	if err := webhookv1alpha1.SetupSNRWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "SelfNodeRemediation")
		os.Exit(1)
	}

	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		setupLog.Error(err, "failed to get deployed namespace from env var")
		os.Exit(1)
	}

	// Trusted-namespace boundary (CVE-2026-133354): the operator's own
	// namespace plus the openshift-workload-availability prefix. Fail fast:
	// an operator that cannot build its boundary must not run, because it
	// would honor tenant-created CRs again.
	trust, err := boundary.NewTrust(ns)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace boundary")
		os.Exit(1)
	}

	calculator := reboot.NewCalculator(
		mgr.GetClient(),
		ctrl.Log.WithName("rebootDurationCalculator"),
	)

	if err := (&controller.SelfNodeRemediationConfigReconciler{
		Client:                   mgr.GetClient(),
		Cache:                    mgr.GetCache(),
		Log:                      ctrl.Log.WithName("controller").WithName("SelfNodeRemediationConfig"),
		Scheme:                   mgr.GetScheme(),
		InstallFileFolder:        "./install",
		Namespace:                ns,
		RebootDurationCalculator: calculator,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SelfNodeRemediationConfig")
		os.Exit(1)
	}

	snrConfigInit := snrconfighelper.New(mgr.GetClient(), ctrl.Log.WithName("default SelfNodeRemediationConfig"))
	if err = mgr.Add(snrConfigInit); err != nil {
		setupLog.Error(err, "failed to add config to the manager")
		os.Exit(1)
	}

	templateCreator := template.New(mgr.GetClient(), ctrl.Log.WithName("template creator"))
	if err = mgr.Add(templateCreator); err != nil {
		setupLog.Error(err, "failed to add template creator to the manager")
		os.Exit(1)
	}

	myNodeName := os.Getenv(nodeNameEnvVar)
	if myNodeName == "" {
		setupLog.Error(errors.New("failed to get own node name"), "node name was empty",
			"env var name", nodeNameEnvVar)
	}

	snrReconciler := &controller.SelfNodeRemediationReconciler{
		Client:                   mgr.GetClient(),
		Log:                      ctrl.Log.WithName("controller").WithName("SelfNodeRemediation"),
		Scheme:                   mgr.GetScheme(),
		Recorder:                 mgr.GetEventRecorderFor("SelfNodeRemediation"),
		Rebooter:                 nil,
		RebootDurationCalculator: calculator,
		MyNodeName:               myNodeName,
		MyNamespace:              ns,
		IsAgent:                  false,
		Trust:                    trust,
	}

	if err = snrReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SelfNodeRemediation")
		os.Exit(1)
	}
}

func getDurEnvVarOrDie(varName string) time.Duration {
	intVar := getIntEnvVarOrDie(varName)
	return time.Duration(intVar)
}

func getIntEnvVarOrDie(varName string) int {
	// determine safe reboot time
	varVal := os.Getenv(varName)
	intVar, err := strconv.Atoi(varVal)
	if err != nil {
		setupLog.Error(err, "failed to convert env variable to int", "var name", varName, "var value", varVal)
		os.Exit(1)
	}
	return intVar
}

func getApiConnectivityCheckConfigFromEnv() *apicheck.ApiConnectivityCheckConfig {
	return &apicheck.ApiConnectivityCheckConfig{
		CheckInterval:             getDurEnvVarOrDie("API_CHECK_INTERVAL"),             // the frequency for api-server connectivity check
		MaxErrorsThreshold:        getIntEnvVarOrDie("MAX_API_ERROR_THRESHOLD"),        // after this threshold, the node will start contacting its peers
		ApiServerTimeout:          getDurEnvVarOrDie("API_SERVER_TIMEOUT"),             // timeout for each api-connectivity check
		PeerDialTimeout:           getDurEnvVarOrDie("PEER_DIAL_TIMEOUT"),              // timeout for establishing connection to peer
		PeerRequestTimeout:        getDurEnvVarOrDie("PEER_REQUEST_TIMEOUT"),           // timeout for peer requests
		MaxTimeForNoPeersResponse: getDurEnvVarOrDie("MAX_TIME_FOR_NO_PEERS_RESPONSE"), // how long to wait for peer responses before concluding the node is isolated
		PeerHealthPort:            getIntEnvVarOrDie("HOST_PORT"),                      // port for peer health check
		MinPeersForRemediation:    getIntEnvVarOrDie("MIN_PEERS_FOR_REMEDIATION"),      // minimum number of peers required for remediation
	}
}

func initSelfNodeRemediationAgent(mgr manager.Manager) {
	setupLog.Info("Starting as a self node remediation agent that should run as part of the daemonset")

	myNodeName := os.Getenv(nodeNameEnvVar)
	if myNodeName == "" {
		setupLog.Error(errors.New("failed to get own node name"), "node name was empty",
			"env var name", nodeNameEnvVar)
		os.Exit(1)
	}

	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		setupLog.Error(err, "unable to get the deployment namespace")
		os.Exit(1)
	}

	// Same trusted-namespace boundary as the manager: the agent must ignore
	// foreign-namespace CRs too (it is the component that reboots the node,
	// and its peer-health server is the health-check endpoint peers query).
	trust, err := boundary.NewTrust(ns)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace boundary")
		os.Exit(1)
	}

	softwareRebootEnabled, err := watchdog.IsSoftwareRebootEnabled()
	if err != nil {
		setupLog.Error(err, "failed to determine whether software reboot is enabled")
		os.Exit(1)
	}

	wd, watchdogErr := watchdog.NewLinux(ctrl.Log.WithName("watchdog"))
	if watchdogErr != nil {
		setupLog.Error(watchdogErr, "failed to init watchdog")
	}

	if wd != nil {
		if err = mgr.Add(wd); err != nil {
			setupLog.Error(err, "failed to add watchdog to the manager")
			os.Exit(1)
		}
	}
	if err = mgr.Add(utils.NewAnnotationUpdater(wd, myNodeName, mgr.GetAPIReader(), mgr.GetClient())); err != nil {
		setupLog.Error(err, "failed to queue annotation update", "annotation", utils.IsRebootCapableAnnotation)
		os.Exit(1)
	}

	// TODO make the interval configurable
	peerUpdateInterval := getDurEnvVarOrDie("PEER_UPDATE_INTERVAL")
	peerApiServerTimeout := getDurEnvVarOrDie("PEER_API_SERVER_TIMEOUT")

	// Use GetAPIReader() instead of GetClient() for peers component
	// Reason: The agent's cache is node-scoped (only caches this node's data), but the peers
	// component needs to read ALL nodes in the cluster to monitor peer health. GetAPIReader()
	// bypasses the scoped cache and reads directly from the API server, allowing peers to access
	// cluster-wide node data. This is an intentional trade-off: accept some direct API calls for
	// peers rather than caching all nodes on every agent pod (which would defeat the memory savings).
	myPeers := peers.New(myNodeName, peerUpdateInterval, mgr.GetAPIReader(), ctrl.Log.WithName("peers"), peerApiServerTimeout)
	if err = mgr.Add(myPeers); err != nil {
		setupLog.Error(err, "failed to add peers to the manager")
		os.Exit(1)
	}

	apiConnectivityCheckConfig := getApiConnectivityCheckConfigFromEnv()

	var rebooter reboot.Rebooter
	if watchdogErr != nil && !softwareRebootEnabled {
		// Do not allow a watchdog initialization failure to fall through to
		// software reboot when the configuration explicitly disables it.
		rebooter = reboot.NewDisabledRebooter(watchdogErr)
	} else {
		rebooter = reboot.NewWatchdogRebooter(wd, ctrl.Log.WithName("rebooter"))
	}

	// init certificate reader
	certReader := certificates.NewSecretCertStorage(mgr.GetClient(), mgr.GetCache(), ctrl.Log.WithName("SecretCertStorage"), ns)

	var machineName string
	if machineName, err = getMachineName(mgr.GetAPIReader(), myNodeName); err != nil {
		setupLog.Error(err, "error when trying to fetch machine name")
		os.Exit(1)
	}

	apiConnectivityCheckConfig.Log = ctrl.Log.WithName("api-check")
	apiConnectivityCheckConfig.MyNodeName = myNodeName
	apiConnectivityCheckConfig.MyMachineName = machineName
	apiConnectivityCheckConfig.Peers = myPeers
	apiConnectivityCheckConfig.Rebooter = rebooter
	apiConnectivityCheckConfig.Cfg = mgr.GetConfig()
	apiConnectivityCheckConfig.CertReader = certReader
	apiConnectivityCheckConfig.Recorder = mgr.GetEventRecorderFor("ApiConnectivityCheck")

	controlPlaneManager := controlplane.NewManager(myNodeName, mgr.GetClient())

	if err = mgr.Add(controlPlaneManager); err != nil {
		setupLog.Error(err, "failed to add controlPlane remediation manager to setup manager")
		os.Exit(1)
	}

	apiChecker := apicheck.New(apiConnectivityCheckConfig, controlPlaneManager)
	if err = mgr.Add(apiChecker); err != nil {
		setupLog.Error(err, "failed to add api-check to the manager")
		os.Exit(1)
	}

	snrReconciler := &controller.SelfNodeRemediationReconciler{
		Client:      mgr.GetClient(),
		Log:         ctrl.Log.WithName("controllers").WithName("SelfNodeRemediation"),
		Scheme:      mgr.GetScheme(),
		Recorder:    mgr.GetEventRecorderFor("SelfNodeRemediation"),
		Rebooter:    rebooter,
		MyNodeName:  myNodeName,
		MyNamespace: ns,
		IsAgent:     true,
		Trust:       trust,
	}

	if err = snrReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SelfNodeRemediation")
		os.Exit(1)
	}

	setupLog.Info("init grpc server")
	// TODO make port configurable?
	server, err := peerhealth.NewServer(mgr.GetClient(), mgr.GetAPIReader(), ctrl.Log.WithName("peerhealth").WithName("server"), apiConnectivityCheckConfig.PeerHealthPort, certReader, apiConnectivityCheckConfig.ApiServerTimeout, trust)
	if err != nil {
		setupLog.Error(err, "failed to init grpc server")
		os.Exit(1)
	}
	if err = mgr.Add(server); err != nil {
		setupLog.Error(err, "failed to add grpc server to the manager")
		os.Exit(1)
	}
}

func getMachineName(reader client.Reader, myNodeName string) (string, error) {
	var machineName string
	var err error
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: myNodeName}}
	if err = reader.Get(context.Background(), client.ObjectKeyFromObject(node), node); err != nil {
		return machineName, err
	}
	if namespacedMachine, exists := node.GetAnnotations()[machineAnnotation]; exists {
		_, machineName, err = cache.SplitMetaNamespaceKey(namespacedMachine)
		return machineName, err
	}
	//Machine name not found
	return "", nil
}

func getWebhookServer(tlsOpts []func(*tls.Config), log logr.Logger) webhook.Server {

	options := webhook.Options{
		Port:    9443,
		TLSOpts: tlsOpts,
	}

	// check if OLM injected certs
	certs := []string{filepath.Join(WebhookCertDir, WebhookCertName), filepath.Join(WebhookCertDir, WebhookKeyName)}
	certsInjected := true
	for _, fname := range certs {
		if _, err := os.Stat(fname); err != nil {
			certsInjected = false
			break
		}
	}
	if certsInjected {
		options.CertDir = WebhookCertDir
		options.CertName = WebhookCertName
		options.KeyName = WebhookKeyName
	} else {
		log.Info("OLM injected certs for webhooks not found")
	}

	return webhook.NewServer(options)
}

func printVersion() {
	setupLog.Info(fmt.Sprintf("Go Version: %s", runtime.Version()))
	setupLog.Info(fmt.Sprintf("Go OS/Arch: %s/%s", runtime.GOOS, runtime.GOARCH))
	setupLog.Info(fmt.Sprintf("Operator Version: %s", version.Version))
	setupLog.Info(fmt.Sprintf("Git Commit: %s", version.GitCommit))
	setupLog.Info(fmt.Sprintf("Build Date: %s", version.BuildDate))
}
