package utils

import (
	"context"
	"errors"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func GetSelfNodeRemediationAgentPod(nodeName string, r client.Reader) (*v1.Pod, error) {
	podList := &v1.PodList{}

	selector := labels.NewSelector()
	nameRequirement, _ := labels.NewRequirement("app.kubernetes.io/name", selection.Equals, []string{"self-node-remediation"})
	componentRequirement, _ := labels.NewRequirement("app.kubernetes.io/component", selection.Equals, []string{"agent"})
	selector = selector.Add(*nameRequirement, *componentRequirement)

	err := r.List(context.Background(), podList, &client.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}

	for _, pod := range podList.Items {
		if pod.Spec.NodeName == nodeName {
			return &pod, nil
		}
	}

	return nil, errors.New("failed to find self node remediation pod matching the given node")
}

// IsAgentPodStarted returns false as long as the containers of the given agent pod didn't start, or wait for a restart.
// Note that the Ready condition can't be used for this: it is set to false for all pods of an unreachable node.
func IsAgentPodStarted(pod *v1.Pod) bool {
	if pod.Status.Phase == v1.PodPending {
		return false
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Waiting != nil {
			return false
		}
	}
	return true
}
