package peerhealth

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/self-node-remediation/v5/api"
	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/certificates"
)

var _ = Describe("Checking health using grpc client and server", func() {

	var phServer *Server
	var cancel context.CancelFunc
	var phClient *Client
	var apiServerTimeout = 5 * time.Second

	JustBeforeEach(func() {

		By("creating test node")
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
			},
		}
		err := k8sClient.Create(context.Background(), node)
		if !errors.IsAlreadyExists(err) {
			Expect(err).ToNot(HaveOccurred())
		}

		By("Creating certificates")
		caPem, certPem, keyPem, err := certificates.CreateCerts()
		Expect(err).ToNot(HaveOccurred())

		By("Creating test memory cert storage")
		certReader := &certificates.MemoryCertStorage{
			CaPem:   caPem,
			CertPem: certPem,
			KeyPem:  keyPem,
		}

		By("Creating server")
		phServer, err = NewServer(k8sClient, reader, ctrl.Log.WithName("peerhealth test").WithName("phServer"), 9000, certReader, apiServerTimeout, peerTrust)
		Expect(err).ToNot(HaveOccurred())

		By("Starting server")
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		go func() {
			phServer.Start(ctx)
		}()

		By("Creating client credentials")
		clientCreds, err := certificates.GetClientCredentialsFromCerts(certReader)
		Expect(err).ToNot(HaveOccurred())

		By("Creating client")
		phClient, err = NewClient("127.0.0.1:9000", 5*time.Second, ctrl.Log.WithName("peerhealth test").WithName("phClient"), clientCreds)
		Expect(err).ToNot(HaveOccurred())

	})

	AfterEach(func() {
		cancel()
		phClient.Close()
	})

	Describe("for a healthy node", func() {
		It("should return healthy", func() {

			By("calling isHealthy")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := phClient.IsHealthy(ctx, &HealthRequest{
				NodeName: nodeName,
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(api.HealthCheckResponseCode(resp.Status)).To(Equal(api.Healthy))

		})
	})

	Describe("for an unhealthy node", func() {

		BeforeEach(func() {
			By("creating a SNR")
			snr := &v1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
					},
				},
			}
			err := k8sClient.Create(context.Background(), snr)
			Expect(err).ToNot(HaveOccurred())

		})

		It("should return unhealthy", func() {

			By("calling isHealthy")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			Eventually(func() bool {
				resp, err := phClient.IsHealthy(ctx, &HealthRequest{
					NodeName: nodeName,
				})
				return err == nil && api.HealthCheckResponseCode(resp.Status) == api.Unhealthy
			}, time.Second*5, time.Millisecond*250).Should(BeTrue())

		})

	})

	Describe("for a node with a foreign-namespace SNR (trusted-namespace boundary)", func() {

		// The trusted set is {self-node-remediation, default} (from the
		// suite's peerTrust). A SNR in any other namespace must be ignored
		// by the health-check server even though it names this node: the
		// controller-side Gate ignores it, and the peer-health server must
		// not become a bypass that lets a tenant with namespace edit trigger
		// a peer-driven fence through a foreign CR (CVE-2026-133354).
		const foreignNamespace = "peerhealth-boundary-tenant-ns"

		// deleteSNRSynchronously removes a leftover SNR from an earlier spec
		// and waits until it is really gone. Deleting a trusted-namespace SNR
		// can require the reconciler to release its finalizer first, so
		// waiting for NotFound is required before creating it again.
		deleteSNRSynchronously := func(namespace string) {
			stale := &v1alpha1.SelfNodeRemediation{}
			err := k8sClient.Get(context.Background(), client.ObjectKey{
				Name: nodeName, Namespace: namespace,
			}, stale)
			if err == nil {
				_ = k8sClient.Delete(context.Background(), stale)
			}
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(context.Background(), client.ObjectKey{
					Name: nodeName, Namespace: namespace,
				}, &v1alpha1.SelfNodeRemediation{}))
			}, 5*time.Second, 250*time.Millisecond).Should(BeTrue())
		}

		BeforeEach(func() {
			By("pre-cleaning stale SelfNodeRemediation CRs from earlier specs")
			// The "unhealthy node" spec creates a trusted-namespace SNR with
			// no cleanup; a stale trusted SNR would make the foreign-only
			// spec below report unhealthy instead of healthy.
			deleteSNRSynchronously("default")
			deleteSNRSynchronously(foreignNamespace)

			By("ensuring the foreign namespace exists")
			// The namespace is intentionally never deleted between specs:
			// envtest runs no namespace lifecycle controller, so a deleted
			// namespace stays Terminating forever and creating content in it
			// fails with NamespaceTerminating. One shared tenant namespace
			// for the whole suite is removed by the envtest teardown.
			ns := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: foreignNamespace}}
			err := k8sClient.Create(context.Background(), ns)
			if !errors.IsAlreadyExists(err) {
				Expect(err).ToNot(HaveOccurred())
			}

			DeferCleanup(func() {
				// Delete only the SNR. The gated reconciler ignores
				// foreign-namespace CRs, so it carries no finalizer and the
				// removal is immediate. The namespace stays - see above.
				_ = k8sClient.Delete(context.Background(), &v1alpha1.SelfNodeRemediation{
					ObjectMeta: metav1.ObjectMeta{Name: nodeName, Namespace: foreignNamespace}})
			})
		})

		It("should refuse to start without a trust (fail closed)", func() {
			By("constructing a server with a nil trust")
			// Without a resolved trusted-namespace set the server must not
			// even be constructible: it could never tell a foreign CR from
			// a trusted one, and serving verdicts anyway would re-open the
			// boundary bypass the trust is meant to close.
			_, err := NewServer(k8sClient, reader, ctrl.Log.WithName("peerhealth test").WithName("phServer"),
				9000, &certificates.MemoryCertStorage{}, apiServerTimeout, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fail closed"))
		})

		It("should return healthy when only a foreign-namespace SNR exists", func() {
			By("creating a foreign-namespace SNR naming this node")
			snr := &v1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: foreignNamespace,
					OwnerReferences: []metav1.OwnerReference{
						{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
					},
				},
			}
			Expect(k8sClient.Create(context.Background(), snr)).To(Succeed())

			By("calling isHealthy - the foreign SNR must be ignored")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := phClient.IsHealthy(ctx, &HealthRequest{
				NodeName: nodeName,
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(api.HealthCheckResponseCode(resp.Status)).To(Equal(api.Healthy))
		})

		It("should return unhealthy when a trusted-namespace SNR also exists", func() {
			By("creating a foreign-namespace SNR naming this node")
			foreignSNR := &v1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: foreignNamespace,
					OwnerReferences: []metav1.OwnerReference{
						{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
					},
				},
			}
			err := k8sClient.Create(context.Background(), foreignSNR)
			if !errors.IsAlreadyExists(err) {
				Expect(err).ToNot(HaveOccurred())
			}

			By("creating a trusted-namespace SNR naming this node")
			trustedSNR := &v1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
					},
				},
			}
			Expect(k8sClient.Create(context.Background(), trustedSNR)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(context.Background(), trustedSNR)
			})

			By("calling isHealthy - the trusted SNR must still be honored")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			Eventually(func() bool {
				resp, err := phClient.IsHealthy(ctx, &HealthRequest{
					NodeName: nodeName,
				})
				return err == nil && api.HealthCheckResponseCode(resp.Status) == api.Unhealthy
			}, time.Second*5, time.Millisecond*250).Should(BeTrue())
		})

	})

	Describe("with a peer running into API timeout", func() {

		var (
			apiCallDelay       = 7 * time.Second
			peerRequestTimeout = 5 * time.Second // must be lower than apiCallDelay for this test!
		)

		BeforeEach(func() {
			reader.delay = &apiCallDelay
			apiServerTimeout = 3 * time.Second

		})

		AfterEach(func() {
			reader.delay = nil
			apiServerTimeout = 5 * time.Second
		})

		It("should return API error", func() {
			By("calling isHealthy")
			// The health server code has a timeout of 3s for the API call!
			// When we add a delay of > 3s to the API call, that 3s timeout needs to be respected,
			// to not exceed the peerRequestTimeout (5s) of the client.
			ctx, cancel := context.WithTimeout(context.Background(), peerRequestTimeout)
			defer cancel()
			resp, err := phClient.IsHealthy(ctx, &HealthRequest{
				NodeName: nodeName,
			})

			// wait for having more logs from async server code
			time.Sleep(10 * time.Second)

			Expect(err).ToNot(HaveOccurred())
			Expect(api.HealthCheckResponseCode(resp.Status)).To(Equal(api.ApiError))
		})

	})

	Describe("with a peer running into API error", func() {

		BeforeEach(func() {
			reader.err = fmt.Errorf("some API error")
		})

		AfterEach(func() {
			reader.err = nil
		})

		It("should return API error", func() {
			By("calling isHealthy")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := phClient.IsHealthy(ctx, &HealthRequest{
				NodeName: nodeName,
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(api.HealthCheckResponseCode(resp.Status)).To(Equal(api.ApiError))
		})
	})
})
