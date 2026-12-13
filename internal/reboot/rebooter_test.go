package reboot

import (
	"context"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/medik8s/self-node-remediation/v5/internal/watchdog"
)

var isSoftwareRebootCalled bool

var _ = Describe("Rebooter tests", func() {
	var rebooter *watchdogRebooter

	Describe("Crash on start", func() {
		BeforeEach(func() {
			wd := watchdog.NewFake(false)
			rebooter = &watchdogRebooter{wd, ctrl.Log.WithName("fake rebooter"), fakeSoftwareReboot}

		})

		AfterEach(func() {
			isSoftwareRebootCalled = false
		})

		Context("Software reboot is not configured", func() {
			It("watchdog should not start", func() {
				wd := rebooter.wd
				err := wd.Start(context.TODO())
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("software reboot check failed"))
				Expect(wd.Status()).To(Equal(watchdog.Disarmed))
			})
		})

		Context("Software reboot is disabled", func() {
			BeforeEach(func() {
				_ = os.Setenv(watchdog.IsSoftwareRebootEnabledEnvVar, "false")
			})
			AfterEach(func() {
				_ = os.Unsetenv(watchdog.IsSoftwareRebootEnabledEnvVar)
			})
			It("watchdog should not start", func() {
				wd := rebooter.wd
				err := wd.Start(context.TODO())
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("software reboot is disabled"))
				Expect(wd.Status()).To(Equal(watchdog.Disarmed))
			})
		})

		Context("Software reboot is enabled", func() {
			BeforeEach(func() {
				_ = os.Setenv(watchdog.IsSoftwareRebootEnabledEnvVar, "true")
			})
			AfterEach(func() {
				_ = os.Unsetenv(watchdog.IsSoftwareRebootEnabledEnvVar)
			})
			It("should return healthy", func() {
				wd := rebooter.wd
				err := wd.Start(context.TODO())
				Expect(err).ToNot(HaveOccurred())
				Expect(wd.Status()).To(Equal(watchdog.Malfunction))
				//Verify reboot goes as expected
				Expect(rebooter.Reboot()).ToNot(HaveOccurred())
				Expect(isSoftwareRebootCalled).To(BeTrue())
			})
		})
	})

	Describe("Software reboot commands", func() {
		BeforeEach(func() {
			rebooter = &watchdogRebooter{log: ctrl.Log.WithName("fake rebooter")}
		})

		It("should succeed when a later command succeeds", func() {
			Expect(rebooter.runRebootCommands([][]string{{"false"}, {"true"}})).To(Succeed())
		})

		It("should return an error when all commands fail", func() {
			err := rebooter.runRebootCommands([][]string{{"false"}, {"/nonexistent/reboot", "-f"}})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("all software reboot methods failed"))
			Expect(err.Error()).To(ContainSubstring("/nonexistent/reboot -f"))
		})
	})

	Describe("Triggered watchdog fallback", func() {
		var wd *triggeredWatchdog

		BeforeEach(func() {
			fake := watchdog.NewFake(true)
			ctx, cancel := context.WithCancel(context.Background())
			DeferCleanup(cancel)
			go func() {
				_ = fake.Start(ctx)
			}()
			// Stop only after feeding started, so the fake's stop func is set
			Eventually(func() time.Time { return fake.LastFoodTime() }).ShouldNot(BeZero())
			fake.Stop()
			wd = &triggeredWatchdog{FakeWatchdog: fake, timeout: 10 * time.Second}
			rebooter = &watchdogRebooter{wd, ctrl.Log.WithName("fake rebooter"), fakeSoftwareReboot}
		})

		AfterEach(func() {
			isSoftwareRebootCalled = false
		})

		It("waits the watchdog timeout plus the reboot-start grace before the software fallback", func() {
			Expect(os.Setenv(watchdog.IsSoftwareRebootEnabledEnvVar, "true")).To(Succeed())
			DeferCleanup(os.Unsetenv, watchdog.IsSoftwareRebootEnabledEnvVar)
			Expect(wd.Status()).To(Equal(watchdog.Triggered))
			// 35s since last food: past TimeToAssumeRebootHasStarted (30s) but not past GetTimeout()+30s (40s)
			wd.lastFood = time.Now().Add(-35 * time.Second)
			Expect(rebooter.Reboot()).ToNot(HaveOccurred())
			Expect(isSoftwareRebootCalled).To(BeFalse(), "fallback fired before GetTimeout()+TimeToAssumeRebootHasStarted")

			// 45s since last food: past GetTimeout()+30s
			wd.lastFood = time.Now().Add(-45 * time.Second)
			Expect(rebooter.Reboot()).ToNot(HaveOccurred())
			Expect(isSoftwareRebootCalled).To(BeTrue())
		})

		Context("Software reboot is disabled", func() {
			BeforeEach(func() {
				_ = os.Setenv(watchdog.IsSoftwareRebootEnabledEnvVar, "false")
			})
			AfterEach(func() {
				_ = os.Unsetenv(watchdog.IsSoftwareRebootEnabledEnvVar)
			})
			It("does not fall back to software reboot", func() {
				wd.lastFood = time.Now().Add(-45 * time.Second)
				Expect(rebooter.Reboot()).ToNot(HaveOccurred())
				Expect(isSoftwareRebootCalled).To(BeFalse())
			})
		})
	})

	Describe("No watchdog", func() {
		BeforeEach(func() {
			_ = os.Setenv(watchdog.IsSoftwareRebootEnabledEnvVar, "false")
			rebooter = &watchdogRebooter{nil, ctrl.Log.WithName("fake rebooter"), fakeSoftwareReboot}
		})

		AfterEach(func() {
			_ = os.Unsetenv(watchdog.IsSoftwareRebootEnabledEnvVar)
			isSoftwareRebootCalled = false
		})

		It("does not fall back to software reboot when software reboot is disabled", func() {
			Expect(rebooter.Reboot()).To(HaveOccurred())
			Expect(isSoftwareRebootCalled).To(BeFalse())
		})
	})
})

func fakeSoftwareReboot() error {
	isSoftwareRebootCalled = true
	return nil
}

// triggeredWatchdog is a triggered fake whose timeout and last feed time the test controls
type triggeredWatchdog struct {
	watchdog.FakeWatchdog
	timeout  time.Duration
	lastFood time.Time
}

func (w *triggeredWatchdog) GetTimeout() time.Duration { return w.timeout }

func (w *triggeredWatchdog) LastFoodTime() time.Time { return w.lastFood }
