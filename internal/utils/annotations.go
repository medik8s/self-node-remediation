package utils

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/pkg/errors"

	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/medik8s/self-node-remediation/v5/internal/watchdog"
)

const (
	// IsRebootCapableAnnotation value is the key name for the node's annotation that will determine if node is reboot capable
	IsRebootCapableAnnotation = "is-reboot-capable.self-node-remediation.medik8s.io"
	// WatchdogTimeoutSecondsAnnotation value is the key name for the node's annotation that will hold the watchdog timeout in seconds
	WatchdogTimeoutSecondsAnnotation = "self-node-remediation.medik8s.io/watchdog-timeout"
	// WatchdogModeAnnotation value is the key name for the node's annotation that tells how the node's agent runs its
	// watchdog, as the agent itself reports it once the watchdog has started: armed and fed (WatchdogModeArmed),
	// closed until a reboot is decided (WatchdogModeStandby), or not usable (WatchdogModeMalfunction). An agent
	// without a watchdog device sets no value. The value is the mode the agent started in: it is not updated when a
	// watchdog on standby is armed for a reboot, since the agent may have no API access by then.
	WatchdogModeAnnotation = "watchdog-mode.self-node-remediation.medik8s.io"

	WatchdogModeArmed       = "armed"
	WatchdogModeStandby     = "standby"
	WatchdogModeMalfunction = "malfunction"
)

// NewAnnotationUpdater returns a Runnable that records the watchdog's startup
// outcome in the node's annotations, once the watchdog has finished starting.
func NewAnnotationUpdater(wd watchdog.Watchdog, nodeName string, reader client.Reader, writer client.Writer) manager.Runnable {
	if wd != nil {
		return manager.RunnableFunc(func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				var cancel context.CancelFunc
				// New context to avoid unbounded hang during cleanup
				ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				// If the watchdog settled before shutdown, still record its final state:
				// a failed watchdog start errors the manager, closing both channels at
				// once, and the annotations must not keep a stale "reboot capable" value.
				select {
				case <-wd.Started():
				default:
					return nil
				}
			case <-wd.Started():
			}
			// a watchdog on standby is closed but ready to be armed for a reboot, so the node is reboot capable
			status := wd.Status()
			return UpdateNodeAnnotations(ctx, status == watchdog.Armed || status == watchdog.Standby, watchdogModeOf(wd), wd.GetTimeout(), nodeName, reader, writer)
		})
	} else {
		// We weren't able to create a watchdog, label the node appropriately.
		return manager.RunnableFunc(func(ctx context.Context) error {
			noWatchdog := ""
			return UpdateNodeAnnotations(ctx, false, &noWatchdog, 0, nodeName, reader, writer)
		})
	}
}

// watchdogModeOf returns the value of the watchdog mode annotation for a watchdog that has finished starting, or nil
// when the annotation must be left as it is
func watchdogModeOf(wd watchdog.Watchdog) *string {
	mode := ""
	switch wd.Status() {
	case watchdog.Armed, watchdog.Triggered:
		// a triggered watchdog is still armed, it is only not fed any more
		mode = WatchdogModeArmed
	case watchdog.Standby:
		mode = WatchdogModeStandby
	case watchdog.Malfunction:
		mode = WatchdogModeMalfunction
	case watchdog.Disarmed:
		if wd.GetTimeout() != 0 {
			// the device started and was disarmed since, at shutdown: the agent's mode did not change
			return nil
		}
		// the device never started
		mode = WatchdogModeMalfunction
	}
	return &mode
}

// UpdateNodeAnnotations updates the is-reboot-capable, watchdog mode and watchdog timeout node annotations.
// A nil watchdogMode leaves the watchdog mode annotation as it is, an empty one removes it.
// The reader should bypass any node-scoped cache, e.g. manager.GetAPIReader(),
// so it can run during manager shutdown.
func UpdateNodeAnnotations(ctx context.Context, watchdogInitiated bool, watchdogMode *string, watchdogTimeout time.Duration, nodeName string, reader client.Reader, writer client.Writer) error {
	node := &v1.Node{}
	key := client.ObjectKey{
		Name: nodeName,
	}

	if err := reader.Get(ctx, key, node); err != nil {
		return errors.Wrapf(err, "failed to retrieve my node: %s ", nodeName)
	}
	patchBase := client.MergeFrom(node.DeepCopy())

	// the node is reboot capable if either watchdog was initialized or software reboot is enabled
	var softwareRebootEnabled bool
	var err error
	if softwareRebootEnabled, err = watchdog.IsSoftwareRebootEnabled(); err != nil {
		return err
	}

	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}

	if watchdogInitiated || softwareRebootEnabled {
		node.Annotations[IsRebootCapableAnnotation] = "true"
	} else {
		node.Annotations[IsRebootCapableAnnotation] = "false"
	}

	if watchdogMode != nil {
		if *watchdogMode != "" {
			node.Annotations[WatchdogModeAnnotation] = *watchdogMode
		} else {
			delete(node.Annotations, WatchdogModeAnnotation)
		}
	}

	// Set the watchdog timeout, will be used by manager for safe time to reboot calculation.
	// When no watchdog was initialized it will be 0.
	// Always round up in case we have fractions of seconds.
	intTimeout := int(math.Ceil(watchdogTimeout.Seconds()))
	node.Annotations[WatchdogTimeoutSecondsAnnotation] = strconv.Itoa(intTimeout)

	// Use a merge patch instead of an update, to avoid conflicts on node updates.
	if err := writer.Patch(ctx, node, patchBase); err != nil {
		return errors.Wrapf(err, "failed to add node annotation to node: %s ", nodeName)
	}

	return nil
}

func GetWatchdogTimeout(node *v1.Node) (time.Duration, error) {
	if node.Annotations == nil {
		return 0, errors.New("node has no annotations")
	}

	timeout, err := strconv.Atoi(node.Annotations[WatchdogTimeoutSecondsAnnotation])
	if err != nil {
		return 0, errors.Wrapf(err, "failed to convert watchdog timeout to int. value is: %s", node.Annotations[WatchdogTimeoutSecondsAnnotation])
	}

	return time.Duration(timeout) * time.Second, nil
}
