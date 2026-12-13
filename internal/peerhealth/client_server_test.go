package peerhealth

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
		phServer, err = NewServer(k8sClient, reader, ctrl.Log.WithName("peerhealth test").WithName("phServer"), 9000, certReader, apiServerTimeout)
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

// TestServerBootTimeSkip pins the boot-time rule in IsHealthy: a matching SNR
// is ignored only when the peer's boot time is positive, after the SNR was
// created and not in the future, which proves the SNR predates the peer's
// current boot.
func TestServerBootTimeSkip(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	creation := now.Add(-time.Hour)

	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	newSNR := func(deleting bool) *v1alpha1.SelfNodeRemediation {
		snr := &v1alpha1.SelfNodeRemediation{
			ObjectMeta: metav1.ObjectMeta{
				Name:              nodeName,
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(creation),
				OwnerReferences: []metav1.OwnerReference{
					{Name: "Dummy", Kind: "NodeHealthCheck", APIVersion: "Dummy", UID: "Dummy"},
				},
			},
		}
		if deleting {
			deletedAt := metav1.NewTime(now)
			snr.DeletionTimestamp = &deletedAt
			snr.Finalizers = []string{"test/finalizer"}
		}
		return snr
	}

	tests := []struct {
		name     string
		deleting bool
		bootTime int64
		want     api.HealthCheckResponseCode
	}{
		{
			name:     "zero boot time keeps a matching active SNR unhealthy",
			bootTime: 0,
			want:     api.Unhealthy,
		},
		{
			name:     "boot time after SNR creation skips an active SNR",
			bootTime: creation.Add(time.Minute).UnixNano(),
			want:     api.Healthy,
		},
		{
			name:     "boot time after SNR creation skips a deleting SNR",
			deleting: true,
			bootTime: creation.Add(time.Minute).UnixNano(),
			want:     api.Healthy,
		},
		{
			name:     "boot time equal to SNR creation keeps the SNR unhealthy",
			bootTime: creation.UnixNano(),
			want:     api.Unhealthy,
		},
		{
			name:     "boot time within the creation second keeps the SNR unhealthy",
			bootTime: creation.Add(500 * time.Millisecond).UnixNano(),
			want:     api.Unhealthy,
		},
		{
			name:     "boot time before SNR creation keeps a deleting SNR unhealthy",
			deleting: true,
			bootTime: creation.Add(-time.Minute).UnixNano(),
			want:     api.Unhealthy,
		},
		{
			name:     "boot time in the future keeps the SNR unhealthy",
			bootTime: now.Add(time.Hour).UnixNano(),
			want:     api.Unhealthy,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newSNR(tc.deleting)).Build()
			var stored v1alpha1.SelfNodeRemediation
			if err := c.Get(context.Background(), client.ObjectKey{Name: nodeName, Namespace: "default"}, &stored); err != nil {
				t.Fatalf("reading back the fixture SNR: %v", err)
			}
			if !stored.CreationTimestamp.Time.Equal(creation) {
				t.Fatalf("fixture lost CreationTimestamp: stored %v, want %v", stored.CreationTimestamp.Time, creation)
			}
			s := &Server{c: c, reader: c, log: ctrl.Log.WithName("test"), apiServerTimeout: 5 * time.Second}

			resp, err := s.IsHealthy(context.Background(), &HealthRequest{NodeName: nodeName, BootTimeUnixNano: tc.bootTime})
			if err != nil {
				t.Fatalf("IsHealthy returned error: %v", err)
			}
			if got := api.HealthCheckResponseCode(resp.Status); got != tc.want {
				t.Errorf("IsHealthy with boot time %d: got %v, want %v", tc.bootTime, got, tc.want)
			}
		})
	}
}
