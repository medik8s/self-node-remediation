package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	commonlabels "github.com/medik8s/common/pkg/labels"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/e2e/utils"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
)

const (
	disconnectCommand = "ip route add blackhole %s"
	reconnectCommand  = "ip route delete blackhole %s"

	// unblock API server after this time
	reconnectInterval = 300 * time.Second

	// time after which the pod should be deleted (respect API check duration!)
	podDeletedTimeout = 5 * time.Minute

	skipOOSREnvVarName = "SKIP_OOST_REMEDIATION_VERIFICATION"
)

var _ = Describe("Self Node Remediation E2E", func() {

	var apiIPs []string
	workerNodes := &v1.NodeList{}
	controlPlaneNodes := &v1.NodeList{}

	var nodeUnderTest *v1.Node
	var oldRebootMarker string
	var oldSnrPodName string

	BeforeEach(func() {
		if len(apiIPs) == 0 {
			// init some common stuff

			// API IPs
			apiIPs = getApiIPs()

			// Worker nodes
			selector := labels.NewSelector()
			req, _ := labels.NewRequirement(commonlabels.WorkerRole, selection.Exists, []string{})
			selector = selector.Add(*req)
			Expect(k8sClient.List(context.Background(), workerNodes, &client.ListOptions{LabelSelector: selector})).ToNot(HaveOccurred())
			Expect(len(workerNodes.Items)).To(BeNumerically(">=", 2))

			// Control plane nodes
			selector = labels.NewSelector()
			req, _ = labels.NewRequirement(commonlabels.ControlPlaneRole, selection.Exists, []string{})
			selector = selector.Add(*req)
			Expect(k8sClient.List(context.Background(), controlPlaneNodes, &client.ListOptions{LabelSelector: selector})).To(Succeed())
			Expect(len(controlPlaneNodes.Items)).To(BeNumerically(">=", 2))

		}
	})

	JustBeforeEach(func() {
		oldRebootMarker = utils.GetRebootMarker(context.Background(), k8sClientSet, nodeUnderTest)
		oldSnrPodName = findSnrPod(nodeUnderTest).GetName()
	})

	verifyRemediationSucceeds := func(snr *v1alpha1.SelfNodeRemediation) {
		// this does not 100% check if the pod was deleted by SNR, could be by reboot...
		checkPodDeleted(oldSnrPodName)
		utils.CheckReboot(context.Background(), k8sClientSet, nodeUnderTest, oldRebootMarker)
		// Simulate NHC deleting SNR
		deleteAndWait(snr)
		checkNoScheduleTaintRemoved(nodeUnderTest)
	}

	Describe("Workers Remediation", func() {

		BeforeEach(func() {
			nodeUnderTest = &workerNodes.Items[0]
			ensureSnrRunning(workerNodes)
		})

		Describe("With API connectivity", func() {
			// normal remediation
			// - create SNR
			// - nodeUnderTest should reboot

			var snr *v1alpha1.SelfNodeRemediation
			var remediationStrategy v1alpha1.RemediationStrategyType

			JustBeforeEach(func() {
				snr = createSNR(nodeUnderTest, remediationStrategy)
			})

			Context("Resource Deletion Strategy", func() {
				BeforeEach(func() {
					remediationStrategy = v1alpha1.ResourceDeletionRemediationStrategy
				})

				It("should remediate", func() {
					verifyRemediationSucceeds(snr)
				})
			})

			Context("OutOfService Remediation Strategy", func() {
				BeforeEach(func() {
					if _, isExist := os.LookupEnv(skipOOSREnvVarName); isExist {
						Skip("Skip this test due to out-of-service taint not supported")
					}
					remediationStrategy = v1alpha1.OutOfServiceTaintRemediationStrategy
				})

				It("should remediate", func() {
					verifyRemediationSucceeds(snr)
					checkOutOfServiceTaintRemoved(nodeUnderTest)
				})
			})
		})

		Describe("Without API connectivity", func() {
			var testStartTime *metav1.Time
			BeforeEach(func() {
				testStartTime = &metav1.Time{Time: time.Now()}
			})

			Context("Healthy node (no SNR)", func() {
				// no api connectivity
				// a) healthy
				//    - kill connectivity on one nodeUnderTest
				//    - wait until connection restored
				//    - verify nodeUnderTest did not reboot
				//    - verify peer check did happen

				BeforeEach(func() {
					killApiConnection(nodeUnderTest, apiIPs, true)
				})

				It("should not remediate", func() {
					utils.CheckNoReboot(context.Background(), k8sClientSet, nodeUnderTest, oldRebootMarker)
					checkSnrLogs(nodeUnderTest, []string{"failed to check api server", "There is at least one peer " +
						"who thinks this node healthy"}, testStartTime)
				})
			})

			Context("All nodes (no API connection for all)", func() {

				// no api connectivity
				// c) api issue
				//    - kill connectivity on all nodes
				//    - verify nodeUnderTest does not reboot and isn't deleted

				bootIDs := make(map[string]string)

				BeforeEach(func() {
					wg := sync.WaitGroup{}
					for i := range workerNodes.Items {
						wg.Add(1)
						worker := &workerNodes.Items[i]

						bootIDs[worker.GetName()] = utils.GetRebootMarker(context.Background(), k8sClientSet, worker)

						go func() {
							defer GinkgoRecover()
							defer wg.Done()
							killApiConnection(worker, apiIPs, true)
						}()
					}
					wg.Wait()
					// give things a bit time to settle after API connection is restored
					time.Sleep(10 * time.Second)
				})

				It("should not remediate", func() {

					// all nodes should satisfy this test
					wg := sync.WaitGroup{}
					for i := range workerNodes.Items {
						wg.Add(1)
						worker := &workerNodes.Items[i]
						go func() {
							defer GinkgoRecover()
							defer wg.Done()
							utils.CheckNoReboot(context.Background(), k8sClientSet, worker, bootIDs[worker.GetName()])
							checkSnrLogs(worker, []string{"failed to check api server", "nodes couldn't access the api-server"}, testStartTime)
						}()
					}
					wg.Wait()

				})
			})

			Context("Unhealthy node (with SNR)", func() {

				// no api connectivity
				// b) unhealthy
				//    - kill connectivity on one nodeUnderTest
				//    - create SNR
				//    - verify nodeUnderTest does reboot

				var snr *v1alpha1.SelfNodeRemediation

				BeforeEach(func() {
					killApiConnection(nodeUnderTest, apiIPs, false)
					snr = createSNR(nodeUnderTest, v1alpha1.ResourceDeletionRemediationStrategy)
				})

				It("should remediate", func() {
					verifyRemediationSucceeds(snr)
					// we can't check logs of unhealthy node anymore, check peer logs
					peer := &workerNodes.Items[1]
					checkSnrLogs(peer, []string{nodeUnderTest.GetName(), "found matching SNR, node is unhealthy"}, testStartTime)
				})

			})

		})

		Describe("Failure domain partition", func() {
			// failure domains set with peerTopologyKey: two workers in zone a, the other workers and the whole control
			// plane in zone b
			// - cut the agents of zone a from the API and from the agents of zone b
			// - the first worker of zone a to decide only gets an api error from the other one, which is ignored: it
			//   reboots, then the other one gets no answer at all and reboots too
			// - zone b keeps the API: no reboot there

			const zoneLabel = "self-node-remediation.medik8s.io/e2e-zone"
			// short, so that every agent learns the addresses of the agents restarted with the topology key
			const peerUpdateInterval = 15 * time.Second

			var zoneA, zoneB []*v1.Node
			rebootMarkers := map[string]string{}
			zoneALogs := map[string]func() string{}

			setZone := func(node *v1.Node, zone string) {
				value := "null"
				if zone != "" {
					value = strconv.Quote(zone)
				}
				patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%s}}}`, zoneLabel, value)))
				ExpectWithOffset(1, k8sClient.Patch(context.Background(), &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: node.GetName()}}, patch)).To(Succeed())
			}

			// setPeerTopology sets peerTopologyKey and peerUpdateInterval, and waits until every agent runs with them
			setPeerTopology := func(topologyKey string, interval *metav1.Duration) {
				config := &v1alpha1.SelfNodeRemediationConfig{}
				key := client.ObjectKey{Name: v1alpha1.ConfigCRName, Namespace: testNamespace}
				EventuallyWithOffset(1, func() error {
					if err := k8sClient.Get(context.Background(), key, config); err != nil {
						return err
					}
					config.Spec.PeerTopologyKey = topologyKey
					config.Spec.PeerUpdateInterval = interval
					return k8sClient.Update(context.Background(), config)
				}, 1*time.Minute, 5*time.Second).Should(Succeed())

				EventuallyWithOffset(1, func(g Gomega) {
					ds := &appsv1.DaemonSet{}
					g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: "self-node-remediation-ds", Namespace: testNamespace}, ds)).To(Succeed())
					g.Expect(ds.Status.ObservedGeneration).To(Equal(ds.Generation))
					g.Expect(ds.Spec.Template.Spec.Containers[0].Env).To(ContainElement(v1.EnvVar{Name: "PEER_TOPOLOGY_KEY", Value: topologyKey}))
				}, 2*time.Minute, 5*time.Second).Should(Succeed())
				ensureSnrRunning(workerNodes)
				ensureSnrRunning(controlPlaneNodes)
			}

			BeforeEach(func() {
				if len(workerNodes.Items) < 3 {
					Skip("needs 3 worker nodes: 2 in the partitioned zone, 1 outside of it")
				}
				zoneA = []*v1.Node{&workerNodes.Items[0], &workerNodes.Items[1]}
				zoneB = []*v1.Node{}
				for i := 2; i < len(workerNodes.Items); i++ {
					zoneB = append(zoneB, &workerNodes.Items[i])
				}
				for i := range controlPlaneNodes.Items {
					zoneB = append(zoneB, &controlPlaneNodes.Items[i])
				}
				nodeUnderTest = zoneA[0]

				for _, node := range zoneA {
					setZone(node, "a")
					DeferCleanup(setZone, node, "")
				}
				for _, node := range zoneB {
					setZone(node, "b")
					DeferCleanup(setZone, node, "")
				}
				config := &v1alpha1.SelfNodeRemediationConfig{}
				Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ConfigCRName, Namespace: testNamespace}, config)).To(Succeed())
				DeferCleanup(setPeerTopology, config.Spec.PeerTopologyKey, config.Spec.PeerUpdateInterval)
				setPeerTopology(zoneLabel, &metav1.Duration{Duration: peerUpdateInterval})
				// agents restarted early in the rollout learn the addresses of the agents restarted after them
				time.Sleep(2 * peerUpdateInterval)
			})

			JustBeforeEach(func() {
				zoneBAgents := []string{}
				for _, node := range zoneB {
					rebootMarkers[node.GetName()] = utils.GetRebootMarker(context.Background(), k8sClientSet, node)
					zoneBAgents = append(zoneBAgents, findSnrPod(node).Status.PodIP)
				}
				for _, node := range zoneA {
					rebootMarkers[node.GetName()] = utils.GetRebootMarker(context.Background(), k8sClientSet, node)
					// the agents of zone a reboot right after their decision: keep what they log until then
					zoneALogs[node.GetName()] = followSnrLogs(node)
				}
				By("cutting zone a from the API and from the agents of zone b")
				wg := sync.WaitGroup{}
				for _, node := range zoneA {
					wg.Add(1)
					go func() {
						defer GinkgoRecover()
						defer wg.Done()
						killApiConnection(node, append(append([]string{}, apiIPs...), zoneBAgents...), false)
					}()
				}
				wg.Wait()
			})

			It("should remediate the partitioned zone only", func() {
				wg := sync.WaitGroup{}
				for _, node := range zoneA {
					wg.Add(1)
					go func() {
						defer GinkgoRecover()
						defer wg.Done()
						utils.CheckReboot(context.Background(), k8sClientSet, node, rebootMarkers[node.GetName()])
						Eventually(zoneALogs[node.GetName()], 1*time.Minute, 5*time.Second).Should(
							ContainSubstring("UnHealthyBecauseNodeIsIsolated"), "logs of the agent on %s", node.GetName())
					}()
				}
				wg.Wait()
				// the api error of the other agent of zone a was not taken as an answer
				Expect(zoneALogs[zoneA[0].GetName()]() + zoneALogs[zoneA[1].GetName()]()).To(
					ContainSubstring("Ignoring api errors reported by peers of my own failure domain"))
				for _, node := range zoneB {
					Expect(utils.GetRebootMarker(context.Background(), k8sClientSet, node)).To(Equal(rebootMarkers[node.GetName()]),
						"node %s of zone b rebooted", node.GetName())
				}
			})
		})
	})

	Describe("Control Plane Remediation", func() {
		BeforeEach(func() {
			nodeUnderTest = &controlPlaneNodes.Items[0]
			ensureSnrRunning(controlPlaneNodes)
		})

		Describe("With API connectivity", func() {
			Context("creating a SNR", func() {
				// normal remediation
				// - create SNR
				// - nodeUnderTest should reboot

				var snr *v1alpha1.SelfNodeRemediation
				var remediationStrategy v1alpha1.RemediationStrategyType
				JustBeforeEach(func() {
					snr = createSNR(nodeUnderTest, remediationStrategy)
				})

				Context("Resource Deletion Strategy", func() {
					BeforeEach(func() {
						remediationStrategy = v1alpha1.ResourceDeletionRemediationStrategy
					})

					It("should remediate", func() {
						verifyRemediationSucceeds(snr)
					})
				})

			})
		})
	})

	Describe("Authorization boundary", func() {
		// SelfNodeRemediation CRs are only honored in the operator's namespace: remediating a
		// node is a cluster-wide privileged action, so a CR created anywhere else must be
		// rejected by the validating webhook (and ignored by the controller even if the
		// webhook is unavailable)

		BeforeEach(func() {
			nodeUnderTest = &workerNodes.Items[0]
		})

		Context("creating a SNR CR outside the operator namespace", func() {
			It("should be rejected by the validating webhook and not remediate the node", func() {
				By("creating a namespace the operator is not installed in")
				foreignNs := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "snr-e2e-foreign-ns"}}
				err := k8sClient.Create(context.Background(), foreignNs)
				if !errors.IsAlreadyExists(err) {
					Expect(err).ToNot(HaveOccurred())
				}
				DeferCleanup(func() {
					_ = k8sClient.Delete(context.Background(), foreignNs)
				})

				By("attempting to create a SNR CR in the foreign namespace")
				snr := &v1alpha1.SelfNodeRemediation{
					ObjectMeta: metav1.ObjectMeta{
						Name:      nodeUnderTest.GetName(),
						Namespace: foreignNs.Name,
					},
					Spec: v1alpha1.SelfNodeRemediationSpec{
						RemediationStrategy: v1alpha1.ResourceDeletionRemediationStrategy,
					},
				}
				err = k8sClient.Create(context.Background(), snr)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("SelfNodeRemediation is only allowed to be created in the namespace"))

				By("verifying the CR was not created")
				Consistently(func() bool {
					return errors.IsNotFound(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(snr), snr))
				}, 30*time.Second, 5*time.Second).Should(BeTrue())

				By("verifying the node was not remediated")
				Expect(utils.GetRebootMarker(context.Background(), k8sClientSet, nodeUnderTest)).To(Equal(oldRebootMarker))
			})
		})
	})

})

func checkPodDeleted(oldPodName string) bool {
	return EventuallyWithOffset(1, func() bool {
		oldPod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      oldPodName,
				Namespace: testNamespace,
			},
		}
		err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(oldPod), oldPod)
		// daemonset pods are different, deletion timestamp is enough
		return errors.IsNotFound(err) || oldPod.DeletionTimestamp != nil
	}, podDeletedTimeout, 30*time.Second).Should(BeTrue())
}

func createSNR(node *v1.Node, remediationStrategy v1alpha1.RemediationStrategyType) *v1alpha1.SelfNodeRemediation {
	By("creating a SNR")
	snr := &v1alpha1.SelfNodeRemediation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.GetName(),
			Namespace: testNamespace,
		},
		Spec: v1alpha1.SelfNodeRemediationSpec{
			RemediationStrategy: remediationStrategy,
		},
	}
	ExpectWithOffset(1, k8sClient.Create(context.Background(), snr)).ToNot(HaveOccurred())
	DeferCleanup(func() {
		_ = k8sClient.Delete(context.Background(), snr)
		Eventually(func(g Gomega) {
			err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(snr), snr)
			g.Expect(errors.IsNotFound(err)).To(BeTrue())
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})
	return snr
}

func checkNoScheduleTaintRemoved(node *v1.Node) {
	By("checking if Remediation NoSchedule taint was removed")
	checkTaintRemoved(node, controller.NodeNoScheduleTaint)
}

func checkOutOfServiceTaintRemoved(node *v1.Node) {
	By("checking if out-of-service taint was removed")
	checkTaintRemoved(node, controller.OutOfServiceTaint)
}

func checkTaintRemoved(node *v1.Node, taintToCheck *v1.Taint) {
	EventuallyWithOffset(1, func() error {
		key := client.ObjectKey{
			Name: node.GetName(),
		}
		newNode := &v1.Node{}
		if err := k8sClient.Get(context.Background(), key, newNode); err != nil {
			logger.Error(err, "error getting node")
			return err
		}
		logger.Info("", "taints", newNode.Spec.Taints)
		for _, taint := range newNode.Spec.Taints {
			if taint.MatchTaint(taintToCheck) {
				return fmt.Errorf("Taint still exists taint key:%s, taint effect:%s", taintToCheck.Key, taintToCheck.Effect)
			}
		}
		return nil
	}, 1*time.Minute, 10*time.Second).Should(Succeed())
}

func killApiConnection(node *v1.Node, apiIPs []string, withReconnect bool) {
	msg := fmt.Sprintf("killing api connectivity on NODE: %s and API ep: %v", node.Name, apiIPs)
	By(msg)

	script := composeScript(disconnectCommand, apiIPs)
	if withReconnect {
		script += fmt.Sprintf(" && sleep %s && ", strconv.Itoa(int(reconnectInterval.Seconds())))
		script += composeScript(reconnectCommand, apiIPs)
	}

	pod := findSnrPod(node)
	// ignore errors, they are expected
	result, err := utils.RunCommandInPod(context.Background(), k8sClientSet, pod, script)
	logger.Info("kill API", "result", result, "error", err)
}

func composeScript(commandTemplate string, ips []string) string {
	script := ""
	for i, ip := range ips {
		if i != 0 {
			script += " && "
		}
		script += fmt.Sprintf(commandTemplate, ip)
	}
	return script
}

func checkSnrLogs(node *v1.Node, expected []string, since *metav1.Time) {
	By("checking logs")
	pod := findSnrPod(node)
	ExpectWithOffset(1, pod).ToNot(BeNil())

	var matchers []gomegatypes.GomegaMatcher
	for _, exp := range expected {
		matchers = append(matchers, ContainSubstring(exp))
	}

	EventuallyWithOffset(1, func() string {
		var err error
		logs, err := utils.GetLogs(k8sClientSet, pod, since)
		if err != nil {
			logger.Error(err, "failed to get logs, might retry")
			return ""
		}
		return logs
	}, 6*time.Minute, 10*time.Second).Should(And(matchers...), "logs don't contain expected strings")
}

// followSnrLogs streams the logs of the agent running on the node from now on, until the agent stops or the spec ends,
// and returns a function giving what was received so far
func followSnrLogs(node *v1.Node) func() string {
	pod := findSnrPod(node)
	ctx, cancel := context.WithCancel(context.Background())
	DeferCleanup(cancel)
	stream, err := k8sClientSet.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &v1.PodLogOptions{
		Follow:    true,
		SinceTime: &metav1.Time{Time: time.Now()},
	}).Stream(ctx)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())

	var mutex sync.Mutex
	logs := &bytes.Buffer{}
	go func() {
		defer stream.Close()
		chunk := make([]byte, 4096)
		for {
			n, err := stream.Read(chunk)
			mutex.Lock()
			logs.Write(chunk[:n])
			mutex.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return func() string {
		mutex.Lock()
		defer mutex.Unlock()
		return logs.String()
	}
}

func findSnrPod(node *v1.Node) *v1.Pod {
	// long timeout, after deployment of SNR it takes some time until it is up and running
	var snrPod *v1.Pod
	EventuallyWithOffset(2, func() bool {
		pods := &v1.PodList{}
		listOptions := &client.ListOptions{
			LabelSelector: labels.SelectorFromSet(labels.Set{
				"app.kubernetes.io/name":      "self-node-remediation",
				"app.kubernetes.io/component": "agent",
			}),
		}
		err := k8sClient.List(context.Background(), pods, listOptions)
		if err != nil && !errors.IsNotFound(err) {
			logger.Error(err, "failed to list pods")
			return false
		}
		for i := range pods.Items {
			pod := pods.Items[i]
			if pod.Spec.NodeName == node.GetName() && pod.DeletionTimestamp == nil {
				snrPod = &pod
				return true
			}
		}
		return false
	}, 10*time.Minute, 30*time.Second).Should(BeTrue(), "didn't find SNR pod")
	return snrPod
}

// getApiIPs gets the IP address(es) of the default/kubernetes service, which is used for API server connections
func getApiIPs() []string {
	key := client.ObjectKey{
		Namespace: "default",
		Name:      "kubernetes",
	}
	svc := &v1.Service{}
	ExpectWithOffset(1, k8sClient.Get(context.Background(), key, svc)).ToNot(HaveOccurred())
	ips := make([]string, 0)
	for _, addr := range svc.Spec.ClusterIPs {
		ips = append(ips, addr)
	}
	return ips
}

func deleteAndWait(resource client.Object) {
	// Delete
	EventuallyWithOffset(1, func() error {
		err := k8sClient.Delete(context.Background(), resource)
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}, 2*time.Minute, 10*time.Second).ShouldNot(HaveOccurred(), "failed to delete resource")
	// Wait until deleted
	EventuallyWithOffset(1, func() bool {
		err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(resource), resource)
		if errors.IsNotFound(err) {
			return true
		}
		return false
	}, 4*time.Minute, 10*time.Second).Should(BeTrue(), "resource not deleted in time")
}

func ensureSnrRunning(nodes *v1.NodeList) {
	// Wait for DaemonSet rollout to complete after operator upgrade
	// This ensures we're checking pods from the current template, not old ones
	ctx := context.Background()
	dsName := "self-node-remediation-ds"

	EventuallyWithOffset(1, func() bool {
		ds := &appsv1.DaemonSet{}
		err := k8sClient.Get(ctx, types.NamespacedName{
			Name:      dsName,
			Namespace: testNamespace,
		}, ds)
		if err != nil {
			GinkgoWriter.Printf("Failed to get DaemonSet %s: %v\n", dsName, err)
			return false
		}

		// Check if rollout is complete: all pods updated and ready
		isComplete := ds.Status.DesiredNumberScheduled > 0 &&
			ds.Status.DesiredNumberScheduled == ds.Status.UpdatedNumberScheduled &&
			ds.Status.DesiredNumberScheduled == ds.Status.NumberReady &&
			ds.Status.NumberUnavailable == 0

		if !isComplete {
			GinkgoWriter.Printf("DaemonSet %s rollout in progress: desired=%d, updated=%d, ready=%d, unavailable=%d\n",
				dsName,
				ds.Status.DesiredNumberScheduled,
				ds.Status.UpdatedNumberScheduled,
				ds.Status.NumberReady,
				ds.Status.NumberUnavailable)
		}

		return isComplete
	}, 5*time.Minute, 10*time.Second).Should(BeTrue(), "DaemonSet rollout did not complete")

	wg := sync.WaitGroup{}
	for i := range nodes.Items {
		wg.Add(1)
		node := &nodes.Items[i]
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			pod := findSnrPod(node)
			utils.WaitForPodReady(k8sClient, pod)
			verifyPodSecurity(pod)
		}()
	}
	wg.Wait()
}

func verifyPodSecurity(pod *v1.Pod) {
	ExpectWithOffset(1, pod.Spec.Containers).ToNot(BeEmpty())
	container := pod.Spec.Containers[0]

	for _, port := range container.Ports {
		ExpectWithOffset(1, port.HostPort).To(BeZero(), fmt.Sprintf("port %q should not have hostPort set", port.Name))
	}

	ExpectWithOffset(1, container.SecurityContext).ToNot(BeNil(), "agent container should have a securityContext")
	ExpectWithOffset(1, container.SecurityContext.ReadOnlyRootFilesystem).ToNot(BeNil(), "readOnlyRootFilesystem should be set")
	ExpectWithOffset(1, *container.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue(), "readOnlyRootFilesystem should be true")

	ExpectWithOffset(1, pod.Spec.SecurityContext).ToNot(BeNil(), "pod should have a securityContext")
	ExpectWithOffset(1, pod.Spec.SecurityContext.RunAsUser).ToNot(BeNil(), "runAsUser should be set")
	ExpectWithOffset(1, *pod.Spec.SecurityContext.RunAsUser).To(Equal(int64(0)), "pod should run as root (uid 0)")

	ExpectWithOffset(1, pod.Spec.ServiceAccountName).ToNot(BeEmpty())
	ExpectWithOffset(1, pod.Spec.ServiceAccountName).ToNot(Equal("default"), "should not use the default service account")
}
