// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"time"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	computev1alpha "go.datum.net/compute/api/v1alpha"
)

// allocationError is permanent for a given instance spec. Reporting it as a
// configuration condition gives customers a remedy instead of an endless retry.
type allocationError struct {
	message string
}

func (e *allocationError) Error() string { return e.message }

func invalidAllocation(format string, args ...any) error {
	return &allocationError{message: fmt.Sprintf(format, args...)}
}

// instanceBudget is the CPU and memory Compute claims quota for. It is the
// whole instance: the Pod-level limits that size the Kata guest, which every
// container shares.
type instanceBudget struct {
	cpu    resource.Quantity
	memory resource.Quantity
}

// The shared Pod builder and quota resolve CPU in millicores and memory in
// MiB, so the budget and explicit limits are compared in those units. Rounding
// then cannot make a container's limit exceed the Pod's.
func allocationUnits(name core.ResourceName, quantity resource.Quantity) int64 {
	if name == core.ResourceMemory {
		return quantity.Value() / mebibyte
	}
	return quantity.MilliValue()
}

func newInstanceBudget(cpu, memory resource.Quantity) (*instanceBudget, error) {
	cpuMilli := allocationUnits(core.ResourceCPU, cpu)
	memoryMiB := allocationUnits(core.ResourceMemory, memory)
	if cpu.Sign() <= 0 || cpuMilli <= 0 || memory.Sign() <= 0 || memoryMiB <= 0 {
		return nil, invalidAllocation("instance allocation is below the supported allocation unit")
	}
	return &instanceBudget{
		cpu:    *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI),
		memory: *resource.NewQuantity(memoryMiB*mebibyte, resource.BinarySI),
	}, nil
}

func (b *instanceBudget) units(name core.ResourceName) int64 {
	if name == core.ResourceMemory {
		return allocationUnits(name, b.memory)
	}
	return allocationUnits(name, b.cpu)
}

// explicitInstanceBudget is the budget of an instance whose InstanceType is
// unset or does not resolve. It follows the rest of Compute quota's
// precedence: complete instance-level requests, then complete limits on every
// container. An InstanceType that resolves takes precedence over both.
func explicitInstanceBudget(instance *computev1alpha.Instance) (cpu, memory resource.Quantity, ok bool) {
	cpu, hasCPU := instance.Spec.Runtime.Resources.Requests[core.ResourceCPU]
	memory, hasMemory := instance.Spec.Runtime.Resources.Requests[core.ResourceMemory]
	if hasCPU && hasMemory {
		return cpu, memory, true
	}

	cpu, memory = resource.Quantity{}, resource.Quantity{}
	for _, container := range instance.Spec.Runtime.Sandbox.Containers {
		if container.Resources == nil {
			return resource.Quantity{}, resource.Quantity{}, false
		}
		c, hasCPU := container.Resources.Limits[core.ResourceCPU]
		m, hasMemory := container.Resources.Limits[core.ResourceMemory]
		if !hasCPU || !hasMemory {
			return resource.Quantity{}, resource.Quantity{}, false
		}
		cpu.Add(c)
		memory.Add(m)
	}
	return cpu, memory, true
}

// explicitLimit reports the limit a customer set on container for name.
func explicitLimit(container *computev1alpha.SandboxContainer, name core.ResourceName) (resource.Quantity, bool) {
	if container == nil || container.Resources == nil {
		return resource.Quantity{}, false
	}
	limit, ok := container.Resources.Limits[name]
	return limit, ok
}

// validateExplicitLimits checks that the containers that cap themselves fit
// inside the instance together. Compute admission rejects these too; the
// provider checks again because a Pod built from them would be refused by the
// API server or would pin more than quota claimed. A zero or sub-unit limit is
// refused rather than ignored, because the Pod builder treats it as unset and
// would quietly substitute a different size.
func validateExplicitLimits(instance *computev1alpha.Instance, budget *instanceBudget) error {
	for _, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
		var total int64
		for i := range instance.Spec.Runtime.Sandbox.Containers {
			container := &instance.Spec.Runtime.Sandbox.Containers[i]
			limit, ok := explicitLimit(container, name)
			if !ok {
				continue
			}
			units := allocationUnits(name, limit)
			if limit.Sign() <= 0 || units <= 0 {
				return invalidAllocation("container %q has a %s limit below the supported allocation unit", container.Name, name)
			}
			total += units
		}
		if total > budget.units(name) {
			return invalidAllocation("container %s limits add up to more than the instance allocation", name)
		}
	}
	return nil
}

// applyInstanceBudget sizes the Pod as a whole from the budget. Kata sizes the
// guest from the Pod-level limits, and each container without its own limit
// may use all of them. The Pod builder gives every container the whole
// catalog size, or a fallback memory size, as requests and limits. Those are
// removed from containers that set no limit for the resource, since per
// container they would cap the container below the instance and their sum
// would oversize the guest.
func applyInstanceBudget(spec *core.PodSpec, instance *computev1alpha.Instance, budget *instanceBudget) {
	spec.Resources = &core.ResourceRequirements{
		Limits: core.ResourceList{
			core.ResourceCPU:    budget.cpu.DeepCopy(),
			core.ResourceMemory: budget.memory.DeepCopy(),
		},
	}

	sandbox := make(map[string]*computev1alpha.SandboxContainer, len(instance.Spec.Runtime.Sandbox.Containers))
	for i := range instance.Spec.Runtime.Sandbox.Containers {
		sandbox[instance.Spec.Runtime.Sandbox.Containers[i].Name] = &instance.Spec.Runtime.Sandbox.Containers[i]
	}
	for i := range spec.Containers {
		res := &spec.Containers[i].Resources
		for _, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
			if _, ok := explicitLimit(sandbox[spec.Containers[i].Name], name); ok {
				continue
			}
			delete(res.Limits, name)
			delete(res.Requests, name)
		}
		if len(res.Limits) == 0 {
			res.Limits = nil
		}
		if len(res.Requests) == 0 {
			res.Requests = nil
		}
	}
}

const (
	podLevelResourcesUnsupportedMessage = "The instance cannot start because its location cannot size instances yet. " +
		"The location's Kubernetes API server must have Pod-level resources (the PodLevelResources feature gate) enabled."

	// podLevelResourcesRetry spaces out attempts to create sized Pods once the
	// API server has dropped Pod-level resources from one. The feature gate is
	// cluster-wide, so every instance waits rather than each probing on its
	// own.
	podLevelResourcesRetry = time.Minute
)

func hasPodLevelLimits(pod *core.Pod) bool {
	if pod.Spec.Resources == nil {
		return false
	}
	_, hasCPU := pod.Spec.Resources.Limits[core.ResourceCPU]
	_, hasMemory := pod.Spec.Resources.Limits[core.ResourceMemory]
	return hasCPU && hasMemory
}

// podLevelResourcesBackoff reports how long to wait before creating another
// sized Pod.
func (r *InstanceReconciler) podLevelResourcesBackoff() time.Duration {
	droppedAt := r.podLevelResourcesDroppedAt.Load()
	if droppedAt == 0 {
		return 0
	}
	return time.Until(time.Unix(0, droppedAt).Add(podLevelResourcesRetry))
}

// rejectUnsizedPod handles an API server that dropped the Pod-level resources
// from a Pod just created, as one with the PodLevelResources feature gate off
// does without an error. Such a Pod would boot a guest of Kata's default size
// with no limits, and usage could not bill it, so it is removed before it
// runs. The cell needs an operator, not a customer change, so the condition
// says so.
func (r *InstanceReconciler) rejectUnsizedPod(ctx context.Context, instance *computev1alpha.Instance, pod *core.Pod) (ctrl.Result, error) {
	log.FromContext(ctx).Info("API server dropped the Pod-level resources that size the instance; is PodLevelResources enabled?",
		"instance", instance.Name, "pod", pod.Name)
	r.podLevelResourcesDroppedAt.Store(time.Now().UnixNano())

	unsized := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}
	if err := r.Delete(ctx, unsized); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("failed to delete unsized pod %s: %w", pod.Name, err)
	}
	return ctrl.Result{RequeueAfter: podLevelResourcesRetry}, r.reportConfigurationError(ctx, instance, podLevelResourcesUnsupportedMessage)
}
