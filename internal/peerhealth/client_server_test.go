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
	// only SNR CRs in the operator's namespace are honored; the test server uses the same
	// namespace as the test CRs below
	var serverNamespace = "default"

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
		phServer, err = NewServer(k8sClient, reader, ctrl.Log.WithName("peerhealth test").WithName("phServer"), 9000, certReader, apiServerTimeout, serverNamespace)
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

	Describe("for a node with an SNR CR outside the operator namespace", func() {
		// only SNR CRs in the operator's namespace are honored; a CR elsewhere must be
		// ignored when answering peer health requests

		BeforeEach(func() {
			By("removing leftover SNR CRs in the operator namespace")
			Eventually(func() int {
				snrs := &v1alpha1.SelfNodeRemediationList{}
				err := k8sClient.List(context.Background(), snrs, client.InNamespace(serverNamespace))
				if err != nil {
					return -1
				}
				for i := range snrs.Items {
					_ = k8sClient.Delete(context.Background(), &snrs.Items[i])
				}
				return len(snrs.Items)
			}, 5*time.Second, 250*time.Millisecond).Should(BeZero())

			By("creating a foreign namespace")
			foreignNs := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "foreign-namespace"}}
			err := k8sClient.Create(context.Background(), foreignNs)
			if !errors.IsAlreadyExists(err) {
				Expect(err).ToNot(HaveOccurred())
			}

			By("creating a SNR CR outside the operator namespace")
			snr := &v1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: "foreign-namespace",
					OwnerReferences: []metav1.OwnerReference{
						{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
					},
				},
			}
			err = k8sClient.Create(context.Background(), snr)
			Expect(err).ToNot(HaveOccurred())

			DeferCleanup(func() {
				Expect(k8sClient.Delete(context.Background(), snr)).To(Succeed())
				Expect(k8sClient.Delete(context.Background(), foreignNs)).To(Succeed())
			})
		})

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
