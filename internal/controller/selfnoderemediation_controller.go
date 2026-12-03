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

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/medik8s/common/pkg/events"
	"github.com/medik8s/common/pkg/resources"
	"github.com/pkg/errors"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/reboot"
	"github.com/medik8s/self-node-remediation/v5/internal/utils"
)

const (
	SNRFinalizer            = "self-node-remediation.medik8s.io/snr-finalizer"
	nhcTimeOutAnnotation    = "remediation.medik8s.io/nhc-timed-out"
	excludeRemediationLabel = "remediation.medik8s.io/exclude-from-remediation"

	eventReasonRemediationSkipped = "RemediationSkipped"

	// remediation
	eventReasonAddFinalizer                 = "AddFinalizer"
	eventReasonAddNoSchedule                = "AddNoScheduleTaint"
	eventReasonAddOutOfService              = "AddOutOfService"
	eventReasonUpdateTimeAssumedRebooted    = "UpdateTimeAssumedRebooted"
	eventReasonDeleteResources              = "DeleteResources"
	eventReasonRemoveFinalizer              = "RemoveFinalizer"
	eventReasonRemoveNoSchedule             = "RemoveNoScheduleTaint"
	eventReasonRemoveOutOfService           = "RemoveOutOfService"
	eventReasonNodeReboot                   = "NodeReboot"
	eventReasonOutOfServiceTimestampExpired = "OutOfServiceTimestampExpired"
)

var (
	NodeNoScheduleTaint = &corev1.Taint{
		Key:    "remediation.medik8s.io/self-node-remediation",
		Effect: corev1.TaintEffectNoSchedule,
	}

	OutOfServiceTaint = &corev1.Taint{
		Key:    corev1.TaintNodeOutOfService,
		Value:  "nodeshutdown",
		Effect: corev1.TaintEffectNoExecute,
	}

	// OutOfServiceTimeoutDuration - time after which out-of-service taint is automatically removed
	OutOfServiceTimeoutDuration = 1 * time.Minute
	// BootIDRecheckInterval - how often the manager looks for a new boot ID on a node whose safe time has passed,
	// when the configuration requires a boot ID change before releasing the node's workloads
	BootIDRecheckInterval = 30 * time.Second
)

type conditionReason string

const (
	// Reasons related to ProcessingConditionType
	remediationStarted              conditionReason = "RemediationStarted"
	remediationTimeoutByNHC         conditionReason = "RemediationTimeoutByNHC"
	remediationFinishedSuccessfully conditionReason = "RemediationFinishedSuccessfully"
	remediationSkippedNodeNotFound  conditionReason = "RemediationSkippedNodeNotFound"

	// Other Reasons
	snrDisabledNoConfig conditionReason = "ConfigurationNotFound"
)

type remediationPhase string

const (
	fencingStartedPhase     remediationPhase = "Fencing-Started"
	preRebootCompletedPhase remediationPhase = "Pre-Reboot-Completed"
	rebootCompletedPhase    remediationPhase = "Reboot-Completed"
	fencingCompletedPhase   remediationPhase = "Fencing-Completed"
	unknownPhase            remediationPhase = "Unknown"
)

type UnreconcilableError struct {
	msg string
}

func (e *UnreconcilableError) Error() string {
	return e.msg
}

// SelfNodeRemediationReconciler reconciles a SelfNodeRemediation object
type SelfNodeRemediationReconciler struct {
	client.Client
	Log logr.Logger
	// logger is a logger that holds the CR name being reconciled
	logger                   logr.Logger
	Scheme                   *runtime.Scheme
	Recorder                 record.EventRecorder
	Rebooter                 reboot.Rebooter
	RebootDurationCalculator reboot.Calculator
	MyNodeName               string
	MyNamespace              string
	IsAgent                  bool
	// GetUptime returns the node's uptime; the agent uses it to tell whether the node already rebooted since the
	// remediation was created. Nil means the Linux uptime.
	GetUptime func() (time.Duration, error)
}

// SetupWithManager sets up the controller with the Manager.
func (r *SelfNodeRemediationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.SelfNodeRemediation{}).
		Complete(r)
}

//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;update;delete;deletecollection
//+kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch;update;delete;deletecollection
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediationtemplates,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediationtemplates/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediationtemplates/finalizers,verbs=update
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediations,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediations/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=self-node-remediation.medik8s.io,resources=selfnoderemediations/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=machine.openshift.io,resources=machines,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=list;get;watch

func (r *SelfNodeRemediationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (returnResult ctrl.Result, returnErr error) {
	if r.IsAgent {
		return r.ReconcileAgent(ctx, req)
	}
	return r.ReconcileManager(ctx, req)
}

func (r *SelfNodeRemediationReconciler) ReconcileAgent(ctx context.Context, req ctrl.Request) (returnResult ctrl.Result, returnErr error) {
	r.logger = r.Log.WithValues("pod", "agent", "selfnoderemediation", req.NamespacedName)

	snr := &v1alpha1.SelfNodeRemediation{}
	err := r.Get(ctx, req.NamespacedName, snr)
	if apiErrors.IsNotFound(err) || err == nil && snr.GetDeletionTimestamp() != nil {
		// SNR is deleted, stop reconciling
		r.logger.Info("SNR already deleted")
		return ctrl.Result{}, nil
	} else if err != nil {
		r.logger.Error(err, "failed to get SNR")
		return ctrl.Result{}, err
	}

	snrMatches, targetNodeName, err := IsSNRMatching(ctx, r.Client, snr, r.MyNodeName, "", r.logger)
	if err != nil {
		r.logger.Error(err, "failed to check if SNR matches our node")
		return ctrl.Result{}, err
	}
	if !snrMatches {
		r.logger.Info("agent pod skipping remediation because node belongs to a different agent", "Agent node name", r.MyNodeName, "Remediated node name", targetNodeName)
		return ctrl.Result{}, nil
	}

	// just care for reboot, everything else is done by the manager!
	phase := r.getPhase(snr)
	switch phase {
	case preRebootCompletedPhase:
		r.logger.Info("node reboot not completed yet, start rebooting")
		node, err := r.getNodeFromSnr(ctx, snr)
		if err != nil {
			r.logger.Info("didn't find node, eventing might be incomplete", "node name", targetNodeName)
		}
		return r.rebootIfNeeded(ctx, snr, node)
	default:
		r.logger.Info("not ready for reboot", "phase", phase)
	}
	return ctrl.Result{}, nil
}

func (r *SelfNodeRemediationReconciler) ReconcileManager(ctx context.Context, req ctrl.Request) (returnResult ctrl.Result, returnErr error) {
	r.logger = r.Log.WithValues("pod", "manager", "selfnoderemediation", req.NamespacedName)

	snr := &v1alpha1.SelfNodeRemediation{}
	if err := r.Get(ctx, req.NamespacedName, snr); err != nil {
		if apiErrors.IsNotFound(err) {
			// SNR is deleted, stop reconciling
			r.logger.Info("SNR already deleted")
			return ctrl.Result{}, nil
		}
		r.logger.Error(err, "failed to get SNR")
		return ctrl.Result{}, err
	}

	defer func() {
		if updateErr := r.updateSnrStatus(ctx, snr); updateErr != nil {
			if apiErrors.IsConflict(updateErr) {
				minRequeue := time.Second
				// if requeue is already set choose the lowest one
				if returnResult.RequeueAfter > 0 && minRequeue > returnResult.RequeueAfter {
					minRequeue = returnResult.RequeueAfter
				}
				if returnErr == nil {
					returnResult.RequeueAfter = minRequeue
				}
			} else {
				returnErr = utilerrors.NewAggregate([]error{updateErr, returnErr})
			}
		}
	}()

	snrConfig, configErr := r.getConfiguration(ctx)
	if configErr != nil {
		return ctrl.Result{}, configErr
	} else if snrConfig == nil {
		r.logger.Info("SNR is disabled because configuration does not exist, waiting for configuration creation ")
		meta.SetStatusCondition(&snr.Status.Conditions, metav1.Condition{
			Type:    string(v1alpha1.DisabledConditionType),
			Status:  metav1.ConditionTrue,
			Reason:  string(snrDisabledNoConfig),
			Message: "SelfNodeRemediation is disabled because configuration does not exist",
		})

		return ctrl.Result{}, nil
	}

	if r.isStoppedByNHC(snr) {
		//This remediation is no longer relevant, most likely because fixed by a different remediator.
		if snr.GetDeletionTimestamp() != nil {
			//Removing finalizer so NHC deletion of the remediation can be completed
			r.logger.Info("Cleaning up a timed-out remediation which is deleted by NHC", "remediation name", snr.GetName())

			//Node found, cleanup Taints before removing the finlizer
			if node, err := r.getNodeFromSnr(ctx, snr); err == nil {
				if taintErr := r.removeOutOfServiceTaint(node); taintErr != nil {
					return ctrl.Result{}, taintErr
				}
				return r.recoverNode(node, snr)
			} else if apiErrors.IsNotFound(err) {
				//Node doesn't exist, potentially removed by another remediator such as MDR
				return ctrl.Result{}, r.removeFinalizer(snr)
			} else {
				// report an error
				r.logger.Error(err, "failed to get node", "remediation name", snr.Name)
				return ctrl.Result{}, err
			}
		} else {
			r.logger.Info("NHC added the timed-out annotation, remediation will be stopped")
			events.RemediationStoppedByNHC(r.Recorder, snr)
			return ctrl.Result{}, r.updateConditions(remediationTimeoutByNHC, snr)
		}
	}

	if r.getPhase(snr) != fencingCompletedPhase {
		if err := r.updateConditions(remediationStarted, snr); err != nil {
			return ctrl.Result{}, err
		}
	}

	result := ctrl.Result{}
	var err error

	node, err := r.getNodeFromSnr(ctx, snr)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			r.logger.Info("couldn't find node matching remediation", "remediation name", snr.Name)
			if updateErr := r.updateConditions(remediationSkippedNodeNotFound, snr); updateErr != nil {
				return ctrl.Result{}, updateErr
			}
			events.GetTargetNodeFailed(r.Recorder, snr)
		} else {
			r.logger.Error(err, "failed to get node", "remediation name", snr.Name)
		}
		return ctrl.Result{}, r.updateSnrStatusLastError(snr, err)
	}

	if node.Labels[excludeRemediationLabel] == "true" {
		r.logger.Info("remediation skipped this node is excluded from remediation", "node name", node.Name)
		events.NormalEvent(r.Recorder, snr, eventReasonRemediationSkipped, "remediation skipped this node is excluded from remediation")
		return ctrl.Result{}, nil
	}

	// used as an indication not to spam the event
	if isFinalizerAlreadyAdded := controllerutil.ContainsFinalizer(snr, SNRFinalizer); !isFinalizerAlreadyAdded {
		eventMessage := "Remediation started by SNR manager"
		events.NormalEvent(r.Recorder, snr, "RemediationStarted", eventMessage)
	}

	strategy := r.getRuntimeStrategy(snr)
	switch strategy {
	case v1alpha1.ResourceDeletionRemediationStrategy:
		result, err = r.remediateWithResourceDeletion(ctx, snr, node, snrConfig)
	case v1alpha1.OutOfServiceTaintRemediationStrategy:
		result, err = r.remediateWithOutOfServiceTaint(ctx, snr, node, snrConfig)
	default:
		// this should never happen since we enforce valid values with kubebuilder
		err := errors.New("unsupported remediation strategy")
		r.logger.Error(err, "Encountered unsupported remediation strategy. Please check template spec", "strategy", snr.Spec.RemediationStrategy)
	}

	return result, r.updateSnrStatusLastError(snr, err)
}

// getConfiguration returns the SelfNodeRemediationConfig, or nil when it does not exist or is being deleted
func (r *SelfNodeRemediationReconciler) getConfiguration(ctx context.Context) (*v1alpha1.SelfNodeRemediationConfig, error) {
	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		r.logger.Error(err, "Failed getting snr namespace")
		return nil, err
	}
	snrConfig := &v1alpha1.SelfNodeRemediationConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      v1alpha1.ConfigCRName,
			Namespace: ns,
		},
	}
	err = r.Get(ctx, client.ObjectKeyFromObject(snrConfig), snrConfig)
	if apiErrors.IsNotFound(err) || err == nil && snrConfig.DeletionTimestamp != nil {
		return nil, nil
	} else if err != nil {
		r.logger.Error(err, "failed to get SNR configuration")
		return nil, err
	}
	return snrConfig, nil
}

func (r *SelfNodeRemediationReconciler) updateConditions(processingTypeReason conditionReason, snr *v1alpha1.SelfNodeRemediation) error {
	var processingConditionStatus, succeededConditionStatus metav1.ConditionStatus
	switch processingTypeReason {
	case remediationStarted:
		processingConditionStatus = metav1.ConditionTrue
		succeededConditionStatus = metav1.ConditionUnknown
	case remediationFinishedSuccessfully:
		processingConditionStatus = metav1.ConditionFalse
		succeededConditionStatus = metav1.ConditionTrue
	case remediationTimeoutByNHC:
		processingConditionStatus = metav1.ConditionFalse
		succeededConditionStatus = metav1.ConditionFalse
	case remediationSkippedNodeNotFound:
		processingConditionStatus = metav1.ConditionFalse
		succeededConditionStatus = metav1.ConditionFalse
	default:
		err := fmt.Errorf("unknown condition reason:%s", processingTypeReason)
		r.logger.Error(err, "couldn't update snr processing condition")
		return err
	}

	if meta.IsStatusConditionPresentAndEqual(snr.Status.Conditions, string(v1alpha1.ProcessingConditionType), processingConditionStatus) &&
		meta.IsStatusConditionPresentAndEqual(snr.Status.Conditions, string(v1alpha1.SucceededConditionType), succeededConditionStatus) {
		return nil
	}

	meta.SetStatusCondition(&snr.Status.Conditions, metav1.Condition{
		Type:   string(v1alpha1.ProcessingConditionType),
		Status: processingConditionStatus,
		Reason: string(processingTypeReason),
	})

	// Reason is mandatory, and reason for processing matches succeeded
	meta.SetStatusCondition(&snr.Status.Conditions, metav1.Condition{
		Type:   string(v1alpha1.SucceededConditionType),
		Status: succeededConditionStatus,
		Reason: string(processingTypeReason),
	})

	return nil

}

// Note: this method is activated automatically at the end of reconcile, and it shouldn't be called explicitly
func (r *SelfNodeRemediationReconciler) patchSnrStatus(ctx context.Context, changed, org *v1alpha1.SelfNodeRemediation) error {
	if err := r.Client.Status().Patch(ctx, changed, client.MergeFrom(org)); err != nil {
		r.logger.Error(err, "failed to patch SNR status")
		return err
	}
	return nil
}

func (r *SelfNodeRemediationReconciler) getPhase(snr *v1alpha1.SelfNodeRemediation) remediationPhase {
	if snr.Status.Phase == nil {
		return fencingStartedPhase
	}
	phase := remediationPhase(*snr.Status.Phase)
	switch phase {
	case preRebootCompletedPhase, rebootCompletedPhase, fencingCompletedPhase:
		return phase
	default:
		return unknownPhase
	}
}

func (r *SelfNodeRemediationReconciler) remediateWithResourceDeletion(ctx context.Context, snr *v1alpha1.SelfNodeRemediation, node *corev1.Node, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	return r.remediateWithResourceRemoval(ctx, snr, node, r.deleteResourcesWrapper, snrConfig)
}

// deleteResourcesWrapper returns a 'zero' time and nil if it completes to delete node resources successfully
// if not, it will return a 'zero' time and non-nil error, which means exponential backoff is triggered
// SelfNodeRemediation is only used in order to match method signature required by remediateWithResourceRemoval
func (r *SelfNodeRemediationReconciler) deleteResourcesWrapper(node *corev1.Node, _ *v1alpha1.SelfNodeRemediation) (time.Duration, error) {
	return 0, resources.DeletePods(context.Background(), r.Client, node.Name)
}

func (r *SelfNodeRemediationReconciler) remediateWithOutOfServiceTaint(ctx context.Context, snr *v1alpha1.SelfNodeRemediation, node *corev1.Node, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	return r.remediateWithResourceRemoval(ctx, snr, node, r.useOutOfServiceTaint, snrConfig)
}

func (r *SelfNodeRemediationReconciler) useOutOfServiceTaint(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation) (time.Duration, error) {
	if err := r.addOutOfServiceTaint(node); err != nil {
		return 0, err
	}

	// We can not control to delete node resources by the "out-of-service" taint
	// So timer is used to avoid to keep waiting to complete
	if !r.isResourceDeletionCompleted(node) {
		isExpired, timeLeft := r.isResourceDeletionExpired(snr)
		if !isExpired {
			return timeLeft, nil
		} else if snr.GetDeletionTimestamp() != nil { // Time expired and node is healthy
			err := r.removeOutOfServiceTaint(node)
			if err != nil {
				return 0, err
			}
			// Emit an event about the timeout expiration
			events.WarningEvent(r.Recorder, node, eventReasonOutOfServiceTimestampExpired,
				"Out-of-service taint automatically removed due to timeout expiration on a healthy node")
			return 0, nil
		} else { // if the timer is expired, but the node is still unhealthy exponential backoff is triggered
			return 0, errors.New("Not ready to delete out-of-service taint")
		}
	}

	if err := r.removeOutOfServiceTaint(node); err != nil {
		return 0, err
	}

	return 0, nil
}

type removeNodeResources func(*corev1.Node, *v1alpha1.SelfNodeRemediation) (time.Duration, error)

// remediateWithResourceRemoval drives the remediation phases; snrConfig tells whether the node must prove that it
// rebooted (requireBootIDChange), besides the safe time having passed, before its resources are removed
func (r *SelfNodeRemediationReconciler) remediateWithResourceRemoval(ctx context.Context, snr *v1alpha1.SelfNodeRemediation, node *corev1.Node, rmNodeResources removeNodeResources, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	result := ctrl.Result{}
	phase := r.getPhase(snr)
	var err error
	switch phase {
	case fencingStartedPhase:
		result, err = r.handleFencingStartedPhase(ctx, node, snr, snrConfig)
	case preRebootCompletedPhase:
		result, err = r.handlePreRebootCompletedPhase(node, snr, snrConfig)
	case rebootCompletedPhase:
		result, err = r.handleRebootCompletedPhase(node, snr, rmNodeResources)
	case fencingCompletedPhase:
		result, err = r.handleFencingCompletedPhase(node, snr)
	default:
		// this should never happen since we enforce valid values with kubebuilder
		err = errors.New("unknown phase")
		r.logger.Error(err, "Undefined unknown phase", "phase", phase)
	}
	return result, err
}

func (r *SelfNodeRemediationReconciler) handleFencingStartedPhase(ctx context.Context, node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	return r.prepareReboot(ctx, node, snr, snrConfig)
}

// prepareReboot taints the node, sets the safe time to assume it rebooted and records what the release of its
// workloads will need: the node's identity (its UID and boot ID), and whether proof of the reboot is required (see
// pinRebootProofRequirement)
func (r *SelfNodeRemediationReconciler) prepareReboot(ctx context.Context, node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	r.logger.Info("pre-reboot not completed yet, prepare for rebooting")
	if !r.isNodeRebootCapable(node) {
		// use err to trigger exponential backoff
		return ctrl.Result{}, errors.New("Node is not capable to reboot itself")
	}

	if !controllerutil.ContainsFinalizer(snr, SNRFinalizer) {
		return r.addFinalizer(snr)
	}

	if err := r.addNoScheduleTaint(node); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.setTimeAssumedRebooted(ctx, node, snr); err != nil {
		return ctrl.Result{}, err
	}

	r.recordNodeIdentity(node, snr)
	r.pinRebootProofRequirement(node, snr, snrConfig)

	preRebootCompleted := string(preRebootCompletedPhase)
	snr.Status.Phase = &preRebootCompleted

	return ctrl.Result{}, nil
}

func (r *SelfNodeRemediationReconciler) handlePreRebootCompletedPhase(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	return r.waitForNodeRebooted(node, snr, snrConfig)
}

func (r *SelfNodeRemediationReconciler) waitForNodeRebooted(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, snrConfig *v1alpha1.SelfNodeRemediationConfig) (ctrl.Result, error) {
	// a remediation prepared with the watchdog armed only for the reboot waits for proof of the reboot whatever the
	// configuration says now: its node's agent kept the watchdog closed, so a node whose agent died was not reset
	proofRequired := snrConfig.Spec.RequireBootIDChange || isRebootProofRequired(snr.Status, snrConfig)

	wasRebooted, timeLeft := r.wasNodeRebooted(snr)
	if !wasRebooted {
		// the safe time stands in for proof of the reboot, it adds nothing to it: a node that already proved its
		// reboot is released now, before its workloads start on it again only to be removed when the safe time ends
		if proofRequired && isRemediatedNode(snr.Status, node) && isNodeRebootConfirmed(snr.Status, node.Status.NodeInfo.BootID) {
			r.logger.Info("The node proved that it rebooted before TimeAssumedRebooted, not waiting for it", "node name", node.Name,
				"boot ID before reboot", snr.Status.BeforeBootID, "current boot ID", node.Status.NodeInfo.BootID,
				"confirmed at", snr.Status.NodeRebootConfirmedAt, "time left", timeLeft)
			rebootCompleted := string(rebootCompletedPhase)
			snr.Status.Phase = &rebootCompleted
			return ctrl.Result{}, nil
		}
		r.logger.Info("Node didn't reboot yet, waiting for it to reboot", "node name", node.Name, "time left", timeLeft)
		// nodes are not watched: when proof can release the node early, look for it before the safe time ends
		if proofRequired && timeLeft > BootIDRecheckInterval {
			timeLeft = BootIDRecheckInterval
		}
		return ctrl.Result{RequeueAfter: timeLeft}, nil
	}

	if proofRequired {
		// a Node object with the same name but another UID is another node, which may have replaced the remediated
		// one while the latter still runs: nothing it reports proves the reboot
		if !isRemediatedNode(snr.Status, node) {
			r.logger.Info("TimeAssumedRebooted is old, but the node with this name is not the node the reboot was prepared for, waiting for that node to reboot",
				"node name", node.Name, "UID before reboot", snr.Status.NodeUID, "current UID", node.UID, "recheck interval", BootIDRecheckInterval)
			return ctrl.Result{RequeueAfter: BootIDRecheckInterval}, nil
		}
		currentBootID := node.Status.NodeInfo.BootID
		// only a new boot ID or the agent's confirmation proves the reboot; without a recorded boot ID the agent's
		// confirmation is the only proof, the safe time alone is none (see isNodeRebootConfirmed)
		if !isNodeRebootConfirmed(snr.Status, currentBootID) {
			// the node did not report a new boot ID and its agent did not confirm a reboot: either the node is still
			// running, or it has not come back yet. Nodes are not watched, so look again later; a node that never
			// comes back keeps its resources.
			r.logger.Info("TimeAssumedRebooted is old, but the node did not report a new boot ID and its agent did not confirm a reboot yet, waiting for it to reboot",
				"node name", node.Name, "boot ID before reboot", snr.Status.BeforeBootID, "current boot ID", currentBootID,
				"recheck interval", BootIDRecheckInterval)
			return ctrl.Result{RequeueAfter: BootIDRecheckInterval}, nil
		}
		if snr.Status.NodeRebootConfirmedAt != nil {
			r.logger.Info("The node's agent confirmed that the node rebooted after the remediation was created", "node name", node.Name,
				"confirmed at", snr.Status.NodeRebootConfirmedAt)
		} else {
			r.logger.Info("The node reports a new boot ID, it has rebooted", "node name", node.Name,
				"boot ID before reboot", snr.Status.BeforeBootID, "current boot ID", currentBootID)
		}
	}

	r.logger.Info("TimeAssumedRebooted is old. The unhealthy node assumed to been rebooted", "node name", node.Name)

	rebootCompleted := string(rebootCompletedPhase)
	snr.Status.Phase = &rebootCompleted

	return ctrl.Result{}, nil
}

func (r *SelfNodeRemediationReconciler) handleRebootCompletedPhase(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, rmNodeResources removeNodeResources) (ctrl.Result, error) {
	// if err is non-nil, exponential backoff is triggered
	// if err is nil and waitTime is not a 'zero' time, wait for waitTime seconds to remove node resources
	if waitTime, err := rmNodeResources(node, snr); err != nil {
		return ctrl.Result{}, err
	} else if waitTime != 0 {
		return ctrl.Result{RequeueAfter: waitTime}, nil
	}
	events.NormalEvent(r.Recorder, node, eventReasonDeleteResources, "Remediation process - finished deleting unhealthy node resources")

	fencingCompleted := string(fencingCompletedPhase)
	snr.Status.Phase = &fencingCompleted

	return ctrl.Result{}, r.updateConditions(remediationFinishedSuccessfully, snr)
}

func (r *SelfNodeRemediationReconciler) handleFencingCompletedPhase(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation) (ctrl.Result, error) {
	result := ctrl.Result{}
	var err error

	if snr.DeletionTimestamp != nil {
		result, err = r.recoverNode(node, snr)
	}

	return result, err
}

func (r *SelfNodeRemediationReconciler) recoverNode(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation) (ctrl.Result, error) {
	r.logger.Info("fencing completed, cleaning up")

	// out-of-service should already be removed by useOutOfServiceTaint, but that removal
	// may not yet be visible via the cached client read that produced this node snapshot.
	// Clear it explicitly here too, mirroring the NHC-timeout cleanup path, so a stale
	// snapshot can't leave it permanently stuck on the node.
	if err := r.removeOutOfServiceTaint(node); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.removeNoScheduleTaint(node); err != nil {
		return ctrl.Result{}, err
	}

	if controllerutil.ContainsFinalizer(snr, SNRFinalizer) {
		if err := r.removeFinalizer(snr); err != nil {
			return ctrl.Result{}, err
		}
		events.NormalEvent(r.Recorder, snr, eventReasonRemoveFinalizer, "Remediation process - remove finalizer from snr")
		events.RemediationFinished(r.Recorder, snr)
	}

	return ctrl.Result{}, nil
}

// rebootIfNeeded reboots the node if no reboot was performed so far
func (r *SelfNodeRemediationReconciler) rebootIfNeeded(ctx context.Context, snr *v1alpha1.SelfNodeRemediation, node *corev1.Node) (ctrl.Result, error) {
	shouldAvoidReboot, err := r.didIRebootMyself(snr)
	if err != nil {
		return ctrl.Result{}, err
	}

	if shouldAvoidReboot {
		// node already rebooted once during this SNR lifecycle, no need for additional reboot; tell the manager, which
		// cannot see a reboot that happened before it recorded the node's boot ID. Only the node the reboot was
		// prepared for may say so: a node that replaced it under the same name has a short uptime of its own
		if node == nil {
			r.logger.Info("the node booted after the remediation was created, but its Node object could not be read to confirm that it is the remediated node, retrying", "node name", r.MyNodeName)
			return ctrl.Result{RequeueAfter: BootIDRecheckInterval}, nil
		}
		if !isRemediatedNode(snr.Status, node) {
			r.logger.Info("the node booted after the remediation was created, but it is not the node the reboot was prepared for, not confirming the reboot",
				"node name", node.Name, "UID before reboot", snr.Status.NodeUID, "current UID", node.UID)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.confirmNodeRebooted(ctx, snr)
	}
	events.NormalEvent(r.Recorder, node, eventReasonNodeReboot, "Remediation process - about to attempt fencing the unhealthy node by rebooting it")

	return ctrl.Result{RequeueAfter: reboot.TimeToAssumeRebootHasStarted}, r.Rebooter.Reboot()
}

// isNodeRebootConfirmed tells whether the node is proven to have rebooted since the remediation was created: either
// its agent confirmed it (the node booted after the remediation was created, see confirmNodeRebooted), or the node's
// current boot ID differs from the one recorded before the reboot. Without a recorded boot ID only the agent's
// confirmation counts: the safe time alone proves nothing once the release is gated, since the watchdog may be armed
// only for the reboot on the node, whatever the configuration said when the reboot was prepared (the option may have
// been turned on since, and the agent that held the device may have been replaced, or may still run the old
// template after the option was turned off), and a node whose agent kept the device closed was not reset when the
// agent died.
func isNodeRebootConfirmed(status v1alpha1.SelfNodeRemediationStatus, currentBootID string) bool {
	if status.NodeRebootConfirmedAt != nil {
		return true
	}
	return status.BeforeBootID != "" && currentBootID != "" && currentBootID != status.BeforeBootID
}

// isRebootProofRequired tells whether the remediation may only be released on proof of the reboot: what
// status.rebootProofRequired recorded when the reboot was prepared, or, for a remediation prepared without it (by an
// older manager), whether the watchdog is armed only for the reboot now. The recorded value wins over the
// configuration: the agent DaemonSet rolls on a configuration change, and until the rollout is done the agents still
// running with the old template keep the watchdog closed, so a remediation prepared under the option must not be
// released on the safe time alone because the option was turned off meanwhile.
func isRebootProofRequired(status v1alpha1.SelfNodeRemediationStatus, snrConfig *v1alpha1.SelfNodeRemediationConfig) bool {
	if status.RebootProofRequired != nil {
		return *status.RebootProofRequired
	}
	return snrConfig.Spec.ArmWatchdogOnlyForReboot
}

// pinRebootProofRequirement records on the remediation, once, whether the watchdog is armed only for the reboot at
// the time the reboot is prepared, so that the release of the node's workloads keeps requiring proof of the reboot
// after the option is turned off (see isRebootProofRequired)
func (r *SelfNodeRemediationReconciler) pinRebootProofRequirement(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation, snrConfig *v1alpha1.SelfNodeRemediationConfig) {
	if snr.Status.RebootProofRequired != nil {
		return
	}
	proofRequired := snrConfig.Spec.ArmWatchdogOnlyForReboot
	snr.Status.RebootProofRequired = &proofRequired
	if proofRequired {
		r.logger.Info("the watchdog is armed only for the reboot, the node's workloads will be released only on proof of the reboot", "node name", node.Name)
	}
}

// confirmNodeRebooted records on the remediation that the node booted after the remediation was created. The agent
// knows this from the node's uptime; the manager cannot, when the node rebooted before the manager recorded its boot
// ID, and would otherwise wait for a boot ID change that never comes. Recorded once; an error is retried by the next
// reconcile.
func (r *SelfNodeRemediationReconciler) confirmNodeRebooted(ctx context.Context, snr *v1alpha1.SelfNodeRemediation) error {
	if snr.Status.NodeRebootConfirmedAt != nil {
		return nil
	}
	patch := client.MergeFrom(snr.DeepCopy())
	now := metav1.Now()
	snr.Status.NodeRebootConfirmedAt = &now
	if err := r.Client.Status().Patch(ctx, snr, patch); err != nil {
		r.logger.Error(err, "failed to record that the node already rebooted")
		return err
	}
	r.logger.Info("the node booted after the remediation was created, recorded it as rebooted", "node name", r.MyNodeName)
	return nil
}

// isRemediatedNode tells whether the given Node object is the one the reboot was prepared for: the one whose UID was
// recorded then. A Node object with the same name but another UID replaced it, and the replaced node may still run, so
// nothing the new one reports (its boot ID, its agent's uptime) proves the reboot. Without a recorded UID (a remediation
// prepared by an older manager) there is nothing to compare and the node is taken as the remediated one, as before.
func isRemediatedNode(status v1alpha1.SelfNodeRemediationStatus, node *corev1.Node) bool {
	return status.NodeUID == "" || string(node.UID) == status.NodeUID
}

// recordNodeIdentity stores the node's identity on the remediation, once: its UID, so that a node that replaces it
// under the same name is not taken for it, and its current boot ID, so that a different one later proves that the node
// rebooted
func (r *SelfNodeRemediationReconciler) recordNodeIdentity(node *corev1.Node, snr *v1alpha1.SelfNodeRemediation) {
	if snr.Status.NodeUID == "" && node.UID != "" {
		snr.Status.NodeUID = string(node.UID)
		r.logger.Info("recorded the node's UID before the reboot", "node name", node.Name, "UID", node.UID)
	}
	if snr.Status.BeforeBootID != "" {
		return
	}
	bootID := node.Status.NodeInfo.BootID
	if bootID == "" {
		r.logger.Info("the node reports no boot ID, its reboot cannot be confirmed by a boot ID change", "node name", node.Name)
		return
	}
	snr.Status.BeforeBootID = bootID
	r.logger.Info("recorded the node's boot ID before the reboot", "node name", node.Name, "boot ID", bootID)
}

// wasNodeRebooted returns true if the node assumed to been rebooted.
// if not, it will also return the remaining time for that to happen
func (r *SelfNodeRemediationReconciler) wasNodeRebooted(snr *v1alpha1.SelfNodeRemediation) (bool, time.Duration) {
	maxNodeRebootTime := snr.Status.TimeAssumedRebooted

	if maxNodeRebootTime.After(time.Now()) {
		return false, maxNodeRebootTime.Sub(time.Now()) + time.Second
	}

	return true, 0
}

// didIRebootMyself returns true if system uptime is less than the time from SNR creation timestamp
// which means that the host was already rebooted (at least) once during this SNR lifecycle
func (r *SelfNodeRemediationReconciler) didIRebootMyself(snr *v1alpha1.SelfNodeRemediation) (bool, error) {
	uptime, err := r.uptime()
	if err != nil {
		r.logger.Error(err, "failed to get node's uptime")
		return false, err
	}

	return uptime < time.Since(snr.CreationTimestamp.Time), nil
}

// uptime returns the node's uptime from GetUptime when set, otherwise the Linux uptime
func (r *SelfNodeRemediationReconciler) uptime() (time.Duration, error) {
	if r.GetUptime != nil {
		return r.GetUptime()
	}
	return utils.GetLinuxUptime()
}

// isNodeRebootCapable checks if the node is capable to reboot itself when it becomes unhealthy
// this boils down to check if it has an assigned self node remediation pod, and the reboot-capable annotation
func (r *SelfNodeRemediationReconciler) isNodeRebootCapable(node *corev1.Node) bool {
	//make sure that the unhealthy node has self node remediation pod on it which can reboot it
	if _, err := utils.GetSelfNodeRemediationAgentPod(node.Name, r.Client); err != nil {
		r.logger.Error(err, "failed to get self node remediation agent pod resource")
		return false
	}

	// if the unhealthy node has the self node remediation agent pod, but the is-reboot-capable annotation is unknown/false/doesn't exist
	// the node might not reboot, and we might end up in deleting a running node
	if node.Annotations == nil || node.Annotations[utils.IsRebootCapableAnnotation] != "true" {
		annVal := ""
		if node.Annotations != nil {
			annVal = node.Annotations[utils.IsRebootCapableAnnotation]
		}

		r.logger.Error(errors.New("node's isRebootCapable annotation is not `true`, which means the node might not reboot when we'll delete the node. Skipping remediation"),
			"", "annotation value", annVal)
		return false
	}

	return true
}

func (r *SelfNodeRemediationReconciler) removeFinalizer(snr *v1alpha1.SelfNodeRemediation) error {
	controllerutil.RemoveFinalizer(snr, SNRFinalizer)
	if err := r.Client.Update(context.Background(), snr); err != nil {
		if apiErrors.IsConflict(err) {
			// we don't need to log anything as conflict is expected, but we do want to return an err
			// to trigger a requeue
			return err
		}
		r.logger.Error(err, "failed to remove finalizer from snr")
		return err
	}
	r.logger.Info("finalizer removed")
	return nil
}

func (r *SelfNodeRemediationReconciler) addFinalizer(snr *v1alpha1.SelfNodeRemediation) (ctrl.Result, error) {
	if !snr.DeletionTimestamp.IsZero() {
		// snr is going to be deleted before we started any remediation action, so taking no-op
		// otherwise we continue the remediation even if the deletionTimestamp is not zero
		r.logger.Info("snr is about to be deleted, which means the resource is healthy again. taking no-op")
		return ctrl.Result{}, nil
	}

	controllerutil.AddFinalizer(snr, SNRFinalizer)
	if err := r.Client.Update(context.Background(), snr); err != nil {
		if apiErrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
		}
		r.logger.Error(err, "failed to add finalizer to snr")
		return ctrl.Result{}, err
	}
	r.logger.Info("finalizer added")
	events.NormalEvent(r.Recorder, snr, eventReasonAddFinalizer, "Remediation process - successful adding finalizer")

	return ctrl.Result{Requeue: true}, nil
}

func (r *SelfNodeRemediationReconciler) updateSnrStatus(ctx context.Context, snr *v1alpha1.SelfNodeRemediation) error {
	if err := r.Client.Status().Update(ctx, snr); err != nil {
		if !apiErrors.IsConflict(err) {
			r.logger.Error(err, "failed to update snr status")
		}
		return err
	}
	return nil
}

func (r *SelfNodeRemediationReconciler) setTimeAssumedRebooted(ctx context.Context, node *corev1.Node, snr *v1alpha1.SelfNodeRemediation) error {
	if snr.Status.TimeAssumedRebooted != nil {
		// timeAssumedRebooted already set, nothing to do
		return nil
	}
	// get reboot duration
	rebootDuration, err := r.RebootDurationCalculator.GetRebootDuration(ctx, node)
	if err != nil {
		r.logger.Error(err, "failed to get assumed reboot duration")
		return err
	}
	// calculate rebooted time
	timeAssumedRebooted := metav1.NewTime(metav1.Now().Add(rebootDuration))
	snr.Status.TimeAssumedRebooted = &timeAssumedRebooted
	r.logger.Info("setting SNR's time to assume node has been rebooted", "node name", node.Name, "time", timeAssumedRebooted)
	events.NormalEvent(r.Recorder, snr, eventReasonUpdateTimeAssumedRebooted, "Remediation process - about to update required fencing time on snr")
	return nil
}

// getNodeFromSnr returns the unhealthy node reported in the given snr
func (r *SelfNodeRemediationReconciler) getNodeFromSnr(ctx context.Context, snr *v1alpha1.SelfNodeRemediation) (*corev1.Node, error) {
	nodeName, err := getNodeName(ctx, r.Client, snr, r.logger)
	if err != nil {
		return nil, err
	}

	node := &corev1.Node{}
	key := client.ObjectKey{
		Name:      nodeName,
		Namespace: "",
	}
	if err := r.Get(ctx, key, node); err != nil {
		return nil, err
	}
	return node, nil
}

func (r *SelfNodeRemediationReconciler) updateSnrStatusLastError(snr *v1alpha1.SelfNodeRemediation, err error) error {
	var lastErrorVal string
	patch := client.MergeFrom(snr.DeepCopy())

	if err != nil {
		lastErrorVal = err.Error()
	} else {
		lastErrorVal = ""
	}

	if snr.Status.LastError != lastErrorVal {
		snr.Status.LastError = lastErrorVal
		updateErr := r.Client.Status().Patch(context.Background(), snr, patch)
		if updateErr != nil {
			r.logger.Error(updateErr, "Failed to update SelfNodeRemediation status")
			return updateErr
		}
	}

	_, isUnrecognisableError := err.(*UnreconcilableError)

	if isUnrecognisableError {
		// return nil to not enter reconcile again
		return nil
	}

	return err
}

func (r *SelfNodeRemediationReconciler) addNoScheduleTaint(node *corev1.Node) error {
	if utils.TaintExists(node.Spec.Taints, NodeNoScheduleTaint) {
		return nil
	}

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	taint := *NodeNoScheduleTaint
	now := metav1.Now()
	taint.TimeAdded = &now
	node.Spec.Taints = append(node.Spec.Taints, taint)
	if err := r.Client.Patch(context.Background(), node, patch); err != nil {
		r.logger.Error(err, "Failed to add taint on node", "node name", node.Name, "taint key", NodeNoScheduleTaint.Key, "taint effect", NodeNoScheduleTaint.Effect)
		return err
	}
	r.logger.Info("NoSchedule taint added", "new taints", node.Spec.Taints)
	events.NormalEvent(r.Recorder, node, eventReasonAddNoSchedule, "Remediation process - NoSchedule taint added to the unhealthy node")
	return nil
}

func (r *SelfNodeRemediationReconciler) removeNoScheduleTaint(node *corev1.Node) error {
	if !utils.TaintExists(node.Spec.Taints, NodeNoScheduleTaint) {
		return nil
	}

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if taints, deleted := utils.DeleteTaint(node.Spec.Taints, NodeNoScheduleTaint); !deleted {
		r.logger.Info("Failed to remove taint from node, taint not found", "node name", node.Name, "taint key", NodeNoScheduleTaint.Key, "taint effect", NodeNoScheduleTaint.Effect)
		return nil
	} else {
		node.Spec.Taints = taints
	}

	if err := r.Client.Patch(context.Background(), node, patch); err != nil {
		r.logger.Error(err, "Failed to remove taint from node,", "node name", node.Name, "taint key", NodeNoScheduleTaint.Key, "taint effect", NodeNoScheduleTaint.Effect)
		return err
	}
	r.logger.Info("NoSchedule taint removed", "new taints", node.Spec.Taints)
	events.NormalEvent(r.Recorder, node, eventReasonRemoveNoSchedule, "Remediation process - remove NoSchedule taint from healthy remediated node")

	return nil
}

func (r *SelfNodeRemediationReconciler) isStoppedByNHC(snr *v1alpha1.SelfNodeRemediation) bool {
	if snr != nil && snr.Annotations != nil {
		_, isTimeoutIssued := snr.Annotations[nhcTimeOutAnnotation]
		return isTimeoutIssued
	}
	return false
}

func (r *SelfNodeRemediationReconciler) addOutOfServiceTaint(node *corev1.Node) error {
	if utils.TaintExists(node.Spec.Taints, OutOfServiceTaint) {
		return nil
	}

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	taint := *OutOfServiceTaint
	now := metav1.Now()
	taint.TimeAdded = &now
	node.Spec.Taints = append(node.Spec.Taints, taint)
	if err := r.Client.Patch(context.Background(), node, patch); err != nil {
		r.logger.Error(err, "Failed to add out-of-service taint on node", "node name", node.Name)
		return err
	}
	events.NormalEvent(r.Recorder, node, eventReasonAddOutOfService, "Remediation process - add out-of-service taint to unhealthy node")
	r.logger.Info("out-of-service taint added", "new taints", node.Spec.Taints)
	return nil
}

func (r *SelfNodeRemediationReconciler) removeOutOfServiceTaint(node *corev1.Node) error {

	if !utils.TaintExists(node.Spec.Taints, OutOfServiceTaint) {
		return nil
	}

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if taints, deleted := utils.DeleteTaint(node.Spec.Taints, OutOfServiceTaint); !deleted {
		r.logger.Info("Failed to remove taint from node, taint not found", "node name", node.Name, "taint key", OutOfServiceTaint.Key, "taint effect", OutOfServiceTaint.Effect)
		return nil
	} else {
		node.Spec.Taints = taints
	}
	if err := r.Client.Patch(context.Background(), node, patch); err != nil {
		r.logger.Error(err, "Failed to remove taint from node,", "node name", node.Name, "taint key", OutOfServiceTaint.Key, "taint effect", OutOfServiceTaint.Effect)
		return err
	}
	events.NormalEvent(r.Recorder, node, eventReasonRemoveOutOfService, "Remediation process - remove out-of-service taint from node")
	r.logger.Info("out-of-service taint removed", "new taints", node.Spec.Taints)
	return nil
}

func (r *SelfNodeRemediationReconciler) isResourceDeletionCompleted(node *corev1.Node) bool {
	pods := &corev1.PodList{}
	if err := r.Client.List(context.Background(), pods); err != nil {
		r.logger.Error(err, "failed to get pod list")
		return false
	}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName == node.Name && r.isPodTerminating(&pod) {
			r.logger.Info("waiting for terminating pod ", "pod name", pod.Name, "phase", pod.Status.Phase)
			return false
		}
	}
	volumeAttachments := &storagev1.VolumeAttachmentList{}
	if err := r.Client.List(context.Background(), volumeAttachments); err != nil {
		r.logger.Error(err, "failed to get volumeAttachments list")
		return false
	}
	for _, va := range volumeAttachments.Items {
		if va.Spec.NodeName == node.Name {
			r.logger.Info("waiting for deleting volumeAttachement", "name", va.Name)
			return false
		}
	}

	return true
}

func (r *SelfNodeRemediationReconciler) isPodTerminating(pod *corev1.Pod) bool {
	return pod.ObjectMeta.DeletionTimestamp != nil
}

func (r *SelfNodeRemediationReconciler) isResourceDeletionExpired(snr *v1alpha1.SelfNodeRemediation) (bool, time.Duration) {
	waitTime := snr.Status.TimeAssumedRebooted.Add(OutOfServiceTimeoutDuration)

	if waitTime.After(time.Now()) {
		return false, 5 * time.Second
	}

	return true, 0
}

func (r *SelfNodeRemediationReconciler) getRuntimeStrategy(snr *v1alpha1.SelfNodeRemediation) v1alpha1.RemediationStrategyType {
	strategy := snr.Spec.RemediationStrategy
	if strategy != v1alpha1.AutomaticRemediationStrategy {
		return strategy
	}

	remediationStrategy := v1alpha1.ResourceDeletionRemediationStrategy
	if utils.IsOutOfServiceTaintGA {
		remediationStrategy = v1alpha1.OutOfServiceTaintRemediationStrategy
	}

	r.logger.Info(fmt.Sprintf("Remediating with %s Remediation strategy (auto-selected)", remediationStrategy))

	return remediationStrategy

}
