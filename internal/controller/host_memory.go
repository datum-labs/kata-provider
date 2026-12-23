// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"strconv"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/kata-provider/internal/config"
)

const (
	HostMemoryLabel = "kata.datumapis.com/memory-mib"

	defaultGuestMemoryOverheadMiB = 2048
	mebibyte                      = 1024 * 1024
)

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch

type NodeMemoryReconciler struct {
	client.Client
	Config *config.KataProvider
}

func (r *NodeMemoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var node core.Node
	if err := r.Get(ctx, req.NamespacedName, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get node %s: %w", req.Name, err)
	}

	if !labels.SelectorFromSet(nodeSelectorFor(r.Config)).Matches(labels.Set(node.Labels)) {
		return ctrl.Result{}, nil
	}

	allocatable := allocatableMiB(&node)
	if allocatable == 0 {
		return ctrl.Result{}, nil
	}
	want := strconv.FormatInt(allocatable, 10)
	if node.Labels[HostMemoryLabel] == want {
		return ctrl.Result{}, nil
	}

	base := node.DeepCopy()
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	node.Labels[HostMemoryLabel] = want
	if err := r.Patch(ctx, &node, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to label node %s with its memory: %w", node.Name, err)
	}
	return ctrl.Result{}, nil
}

func (r *NodeMemoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&core.Node{}).
		Named("node-memory").
		Complete(r)
}

func nodeSelectorFor(cfg *config.KataProvider) map[string]string {
	if cfg != nil && len(cfg.DownstreamResourceManagement.NodeSelector) > 0 {
		return cfg.DownstreamResourceManagement.NodeSelector
	}
	return DefaultNodeSelector
}

func guestMemoryOverheadMiB(cfg *config.KataProvider) int64 {
	if cfg != nil && cfg.DownstreamResourceManagement.GuestMemoryOverheadMiB > 0 {
		return cfg.DownstreamResourceManagement.GuestMemoryOverheadMiB
	}
	return defaultGuestMemoryOverheadMiB
}

// guestMemoryMiB estimates the Kata guest's memory. Kata sizes the guest from
// the Pod-level memory limit when the Pod has one, and from the sum of the
// container limits otherwise.
func guestMemoryMiB(spec *core.PodSpec, overheadMiB int64) int64 {
	if spec.Resources != nil {
		if limit, ok := spec.Resources.Limits[core.ResourceMemory]; ok {
			return (limit.Value()+mebibyte-1)/mebibyte + overheadMiB
		}
	}
	var total int64
	for _, container := range spec.Containers {
		if limit, ok := container.Resources.Limits[core.ResourceMemory]; ok {
			total += (limit.Value() + mebibyte - 1) / mebibyte
		}
	}
	return total + overheadMiB
}

func requireHostMemory(spec *core.PodSpec, guestMiB int64) {
	requirement := core.NodeSelectorRequirement{
		Key:      HostMemoryLabel,
		Operator: core.NodeSelectorOpGt,
		Values:   []string{strconv.FormatInt(guestMiB-1, 10)},
	}

	if spec.Affinity == nil {
		spec.Affinity = &core.Affinity{}
	}
	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	required := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil || len(required.NodeSelectorTerms) == 0 {
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &core.NodeSelector{
			NodeSelectorTerms: []core.NodeSelectorTerm{{MatchExpressions: []core.NodeSelectorRequirement{requirement}}},
		}
		return
	}
	for i := range required.NodeSelectorTerms {
		required.NodeSelectorTerms[i].MatchExpressions = append(required.NodeSelectorTerms[i].MatchExpressions, requirement)
	}
}

func allocatableMiB(node *core.Node) int64 {
	allocatable := node.Status.Allocatable.Memory()
	if allocatable == nil {
		return 0
	}
	return allocatable.Value() / mebibyte
}

func (r *InstanceReconciler) largestHostMiB(ctx context.Context) (largest int64, everyHostReported bool, err error) {
	var nodes core.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels(nodeSelectorFor(r.Config))); err != nil {
		return 0, false, fmt.Errorf("failed to list instance nodes: %w", err)
	}
	everyHostReported = true
	for i := range nodes.Items {
		allocatable := allocatableMiB(&nodes.Items[i])
		if allocatable == 0 {
			everyHostReported = false
		}
		largest = max(largest, allocatable)
	}
	return largest, everyHostReported, nil
}

func (r *InstanceReconciler) guestExceedsEveryHost(ctx context.Context, guestMiB int64) (largestMiB int64, tooLarge bool, err error) {
	largestMiB, everyHostReported, err := r.largestHostMiB(ctx)
	if err != nil {
		return 0, false, err
	}
	return largestMiB, everyHostReported && largestMiB > 0 && guestMiB > largestMiB, nil
}

func guestTooLargeMessage(guestMiB, largestMiB int64) string {
	return fmt.Sprintf(
		"The instance needs %d MiB of memory, more than the %d MiB the largest host in its location can give it, so it cannot start. "+
			"Select a smaller instance type, or lower its containers' memory limits so their sum fits.",
		guestMiB, largestMiB)
}
