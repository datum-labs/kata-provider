// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"fmt"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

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
