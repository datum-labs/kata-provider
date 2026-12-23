// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/pkg/instancepod"
	"go.datum.net/compute/pkg/instancetype"

	"go.datum.net/kata-provider/internal/config"
)

// videoInstanceType is a project-published InstanceType shaped like the one
// production video instances run on.
const videoInstanceType = "datumcloud-video-project-cl5ft-16"

func publishedVideoInstanceType() *computev1alpha.InstanceType {
	return &computev1alpha.InstanceType{
		ObjectMeta: metav1.ObjectMeta{Name: videoInstanceType},
		Spec: computev1alpha.InstanceTypeSpec{
			Resources: computev1alpha.InstanceTypeResources{
				CPU:    resource.MustParse("16"),
				Memory: resource.MustParse("32Gi"),
			},
			Lifecycle: computev1alpha.InstanceTypeLifecycle{Phase: computev1alpha.InstanceTypePhaseActive},
		},
	}
}

func sizingContainer(name, cpu, memory string) computev1alpha.SandboxContainer {
	c := computev1alpha.SandboxContainer{Name: name, Image: "ghcr.io/example/" + name + ":latest"}
	if cpu != "" || memory != "" {
		c.Resources = &computev1alpha.ContainerResourceRequirements{Limits: core.ResourceList{}}
		if cpu != "" {
			c.Resources.Limits[core.ResourceCPU] = resource.MustParse(cpu)
		}
		if memory != "" {
			c.Resources.Limits[core.ResourceMemory] = resource.MustParse(memory)
		}
	}
	return c
}

// videoContainers mirrors a production video Instance: five containers, none
// of which sets resources unless limits are given for it by name.
func videoContainers(limits map[string][2]string) []computev1alpha.SandboxContainer {
	names := []string{"media", "studio", "moq-relay", "srt-relay", "router"}
	containers := make([]computev1alpha.SandboxContainer, 0, len(names))
	for _, name := range names {
		l := limits[name]
		containers = append(containers, sizingContainer(name, l[0], l[1]))
	}
	return containers
}

func sixContainers() []computev1alpha.SandboxContainer {
	names := []string{"app", "worker", "cache", "proxy", "metrics", "logs"}
	containers := make([]computev1alpha.SandboxContainer, 0, len(names))
	for _, name := range names {
		containers = append(containers, sizingContainer(name, "", ""))
	}
	return containers
}

// assertPodResourcesAdmissible applies the API server's Pod-level resource
// rules, so a test fails where the API server would refuse the Pod.
func assertPodResourcesAdmissible(t *testing.T, spec *core.PodSpec) {
	t.Helper()
	if spec.Resources == nil {
		return
	}
	for _, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
		podLimit, hasLimit := spec.Resources.Limits[name]
		podRequest, hasRequest := spec.Resources.Requests[name]
		if hasLimit && hasRequest && podRequest.Cmp(podLimit) > 0 {
			t.Errorf("Pod %s request %s exceeds its limit %s", name, podRequest.String(), podLimit.String())
		}
		var requests resource.Quantity
		for _, container := range spec.Containers {
			limit, ok := container.Resources.Limits[name]
			if ok && hasLimit && limit.Cmp(podLimit) > 0 {
				t.Errorf("container %s %s limit %s exceeds the Pod limit %s", container.Name, name, limit.String(), podLimit.String())
			}
			request, ok := container.Resources.Requests[name]
			if !ok {
				// The API server defaults a missing request to the limit.
				request, ok = container.Resources.Limits[name]
			}
			if ok {
				requests.Add(request)
			}
		}
		if hasRequest && requests.Cmp(podRequest) > 0 {
			t.Errorf("container %s requests total %s, more than the Pod request %s", name, requests.String(), podRequest.String())
		}
		for _, container := range spec.InitContainers {
			limit, ok := container.Resources.Limits[name]
			if ok && hasLimit && limit.Cmp(podLimit) > 0 {
				t.Errorf("init container %s %s limit %s exceeds the Pod limit %s", container.Name, name, limit.String(), podLimit.String())
			}
			request, ok := container.Resources.Requests[name]
			if !ok {
				request, ok = container.Resources.Limits[name]
			}
			if ok && hasRequest && request.Cmp(podRequest) > 0 {
				t.Errorf("init container %s %s request %s exceeds the Pod request %s", container.Name, name, request.String(), podRequest.String())
			}
		}
	}
}

func TestReconcile_ContainersShareTheInstanceBudget(t *testing.T) {
	type caps map[string][2]string
	tests := []struct {
		name         string
		instanceType string
		containers   []computev1alpha.SandboxContainer
		requests     core.ResourceList
		objects      []client.Object
		wantCPU      string
		wantMemory   string
		// wantCaps lists the containers that keep their own limits, as
		// {cpu, memory}; an empty value means no limit or request for it.
		wantCaps caps
	}{
		{
			name:         "five video containers each may use the whole instance",
			instanceType: videoInstanceType,
			containers:   videoContainers(nil),
			objects:      []client.Object{publishedVideoInstanceType()},
			wantCPU:      "16", wantMemory: "32Gi",
		},
		{
			name:         "six containers share a catalog d1-standard-2",
			instanceType: instancetype.D1Standard2,
			containers:   sixContainers(),
			wantCPU:      "1", wantMemory: "2Gi",
		},
		{
			name:         "one capped container leaves its siblings uncapped",
			instanceType: videoInstanceType,
			containers:   videoContainers(caps{"media": {"4", "8Gi"}}),
			objects:      []client.Object{publishedVideoInstanceType()},
			wantCPU:      "16", wantMemory: "32Gi",
			wantCaps: caps{"media": {"4", "8Gi"}},
		},
		{
			name:         "caps below the instance type keep the guest the size of the type",
			instanceType: videoInstanceType,
			containers: videoContainers(caps{
				"media": {"4", "8Gi"}, "studio": {"2", "4Gi"}, "moq-relay": {"1", "2Gi"},
				"srt-relay": {"1", "2Gi"}, "router": {"500m", "512Mi"},
			}),
			objects: []client.Object{publishedVideoInstanceType()},
			wantCPU: "16", wantMemory: "32Gi",
			wantCaps: caps{
				"media": {"4", "8Gi"}, "studio": {"2", "4Gi"}, "moq-relay": {"1", "2Gi"},
				"srt-relay": {"1", "2Gi"}, "router": {"500m", "512Mi"},
			},
		},
		{
			name:         "a memory-only cap leaves the container's CPU uncapped",
			instanceType: videoInstanceType,
			containers:   videoContainers(caps{"router": {"", "512Mi"}}),
			objects:      []client.Object{publishedVideoInstanceType()},
			wantCPU:      "16", wantMemory: "32Gi",
			wantCaps: caps{"router": {"", "512Mi"}},
		},
		{
			name:         "the instance type wins over instance requests",
			instanceType: instancetype.D1Standard2,
			containers:   sixContainers(),
			requests:     core.ResourceList{core.ResourceCPU: resource.MustParse("100"), core.ResourceMemory: resource.MustParse("100Gi")},
			wantCPU:      "1", wantMemory: "2Gi",
		},
		{
			name:       "complete instance requests size an instance without a type",
			containers: []computev1alpha.SandboxContainer{sizingContainer("app", "", ""), sizingContainer("sidecar", "", "")},
			requests:   core.ResourceList{core.ResourceCPU: resource.MustParse("1500m"), core.ResourceMemory: resource.MustParse("3Gi")},
			wantCPU:    "1500m", wantMemory: "3Gi",
		},
		{
			name:       "complete container limits size an instance without a type",
			containers: []computev1alpha.SandboxContainer{sizingContainer("app", "100m", "128Mi"), sizingContainer("sidecar", "300m", "256Mi")},
			wantCPU:    "400m", wantMemory: "384Mi",
			wantCaps: caps{"app": {"100m", "128Mi"}, "sidecar": {"300m", "256Mi"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := newTestInstance(func(i *computev1alpha.Instance) {
				i.Spec.Runtime.Resources.InstanceType = tt.instanceType
				i.Spec.Runtime.Resources.Requests = tt.requests
				i.Spec.Runtime.Sandbox.Containers = tt.containers
			})
			r, c := newReconciler(t, nil, append([]client.Object{instance}, tt.objects...)...)
			before := instance.DeepCopy()
			if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
				t.Fatal(err)
			}
			pod, found := getPod(t, c)
			if !found || len(pod.Spec.Containers) != len(tt.containers) {
				t.Fatal("expected all containers in the backing Pod")
			}
			if pod.Spec.Resources == nil {
				t.Fatal("expected Pod-level resources")
			}
			wantCPU, wantMemory := resource.MustParse(tt.wantCPU), resource.MustParse(tt.wantMemory)
			for _, list := range []core.ResourceList{pod.Spec.Resources.Limits, pod.Spec.Resources.Requests} {
				assertLimitEqual(t, list, core.ResourceCPU, wantCPU)
				assertLimitEqual(t, list, core.ResourceMemory, wantMemory)
			}
			if got, want := guestMemoryMiB(&pod.Spec, defaultGuestMemoryOverheadMiB), wantMemory.Value()/mebibyte+defaultGuestMemoryOverheadMiB; got != want {
				t.Errorf("guestMemoryMiB = %d, want %d", got, want)
			}
			for _, container := range pod.Spec.Containers {
				want := tt.wantCaps[container.Name]
				for i, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
					limit, hasLimit := container.Resources.Limits[name]
					request, hasRequest := container.Resources.Requests[name]
					if want[i] == "" {
						if hasLimit || hasRequest {
							t.Errorf("container %s carries a %s limit %v or request %v; want neither", container.Name, name, container.Resources.Limits, container.Resources.Requests)
						}
						continue
					}
					wantQuantity := resource.MustParse(want[i])
					if !hasLimit || limit.Cmp(wantQuantity) != 0 || !hasRequest || request.Cmp(wantQuantity) != 0 {
						t.Errorf("container %s %s = limit %s request %s, want %s", container.Name, name, limit.String(), request.String(), want[i])
					}
				}
			}
			assertPodResourcesAdmissible(t, &pod.Spec)
			if !reflect.DeepEqual(instance, before) {
				t.Fatal("sizing mutated the caller's instance")
			}
			if stored := getInstance(t, c); !reflect.DeepEqual(stored.Spec, before.Spec) {
				t.Fatal("sizing changed the stored instance spec")
			}
		})
	}
}

func TestResolveInstanceBudget_RejectsLimitsTheInstanceCannotHold(t *testing.T) {
	tests := []struct {
		name, wantError string
		containers      []computev1alpha.SandboxContainer
	}{
		{"one limit exceeds the type", "add up to more", []computev1alpha.SandboxContainer{sizingContainer("a", "1200m", ""), sizingContainer("b", "", "")}},
		{"limits together exceed the type", "add up to more", []computev1alpha.SandboxContainer{sizingContainer("a", "600m", ""), sizingContainer("b", "600m", "")}},
		{"memory limits together exceed the type", "add up to more", []computev1alpha.SandboxContainer{sizingContainer("a", "", "1Gi"), sizingContainer("b", "", "1536Mi")}},
		{"explicit zero is not a fallback", "below the supported", []computev1alpha.SandboxContainer{sizingContainer("a", "0", "1Gi")}},
		{"negative limit is rejected", "below the supported", []computev1alpha.SandboxContainer{sizingContainer("a", "-1", "1Gi")}},
		{"sub-MiB memory limit is rejected", "below the supported", []computev1alpha.SandboxContainer{sizingContainer("a", "", "512Ki")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := newTestInstance()
			instance.Spec.Runtime.Sandbox.Containers = tt.containers
			r, c := newReconciler(t, nil, instance)
			before := instance.DeepCopy()
			if result, err := r.Reconcile(context.Background(), instanceRequest()); err != nil || result.RequeueAfter != 0 {
				t.Fatalf("permanent allocation refusal must not retry: result=%v error=%v", result, err)
			}
			stored := getInstance(t, c)
			for _, conditionType := range []string{computev1alpha.InstanceProgrammed, computev1alpha.InstanceAvailable} {
				condition := apimeta.FindStatusCondition(stored.Status.Conditions, conditionType)
				if condition == nil || condition.Status != metav1.ConditionFalse ||
					condition.Reason != computev1alpha.InstanceProgrammedReasonConfigurationError ||
					!strings.Contains(condition.Message, tt.wantError) || !strings.Contains(condition.Message, "Adjust container limits") {
					t.Fatalf("%s must explain how to fix allocation: %+v", conditionType, condition)
				}
			}
			if _, found := getPod(t, c); found {
				t.Fatal("invalid sizing created a Pod")
			}
			if !reflect.DeepEqual(instance, before) {
				t.Fatal("failed sizing mutated the caller's instance")
			}
		})
	}
}

// An instance type no catalog knows leaves sizing to the instance's own
// resources, the same as having no type.
func TestResolveInstanceBudget_UnknownTypeFallsBackToContainerLimits(t *testing.T) {
	instance := newTestInstance()
	instance.Spec.Runtime.Resources.InstanceType = "custom-unavailable"
	instance.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{sizingContainer("a", "100m", "64Mi")}
	r, _ := newReconciler(t, nil, instance)
	budget, err := r.resolveInstanceBudget(context.Background(), instance)
	if err != nil {
		t.Fatal(err)
	}
	if budget == nil || budget.cpu.Cmp(resource.MustParse("100m")) != 0 || budget.memory.Cmp(resource.MustParse("64Mi")) != 0 {
		t.Fatalf("budget = %+v, want the container limits 100m/64Mi", budget)
	}
}

// Without anything to size the instance from, the Pod builder sizes each
// container on its own and the Pod carries no Pod-level resources.
func TestReconcile_UnsizedInstanceKeepsContainerSizing(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = ""
		i.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{sizingContainer("app", "", ""), sizingContainer("sidecar", "", "")}
	})
	r, c := newReconciler(t, nil, instance)
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	pod, found := getPod(t, c)
	if !found {
		t.Fatal("expected a Pod")
	}
	if pod.Spec.Resources != nil {
		t.Errorf("Pod-level resources = %+v, want none", pod.Spec.Resources)
	}
	for _, container := range pod.Spec.Containers {
		if _, ok := container.Resources.Limits[core.ResourceMemory]; !ok {
			t.Errorf("container %s lost the builder's fallback memory limit", container.Name)
		}
	}
}

func TestReconcile_OvercommitRequestsAtThePodLevel(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = videoInstanceType
		i.Spec.Runtime.Sandbox.Containers = videoContainers(map[string][2]string{"media": {"4", "8Gi"}})
	})
	r, c := newReconciler(t, nil, instance, publishedVideoInstanceType())
	r.CPURequestPercent = 10
	r.MemoryRequestPercent = 50
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	pod, found := getPod(t, c)
	if !found {
		t.Fatal("expected a Pod")
	}
	assertLimitEqual(t, pod.Spec.Resources.Limits, core.ResourceCPU, resource.MustParse("16"))
	assertLimitEqual(t, pod.Spec.Resources.Limits, core.ResourceMemory, resource.MustParse("32Gi"))
	assertLimitEqual(t, pod.Spec.Resources.Requests, core.ResourceCPU, resource.MustParse("1600m"))
	assertLimitEqual(t, pod.Spec.Resources.Requests, core.ResourceMemory, resource.MustParse("16Gi"))
	media := pod.Spec.Containers[0]
	assertLimitEqual(t, media.Resources.Requests, core.ResourceCPU, resource.MustParse("400m"))
	assertLimitEqual(t, media.Resources.Requests, core.ResourceMemory, resource.MustParse("4Gi"))
	for _, container := range pod.Spec.Containers[1:] {
		if len(container.Resources.Requests) != 0 || len(container.Resources.Limits) != 0 {
			t.Errorf("container %s carries resources %+v, want none", container.Name, container.Resources)
		}
	}
	assertPodResourcesAdmissible(t, &pod.Spec)
}

func TestApplyResourceOvercommit(t *testing.T) {
	limits := func(cpu, memory string) core.ResourceRequirements {
		return core.ResourceRequirements{
			Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse(cpu), core.ResourceMemory: resource.MustParse(memory)},
			Requests: core.ResourceList{core.ResourceCPU: resource.MustParse(cpu), core.ResourceMemory: resource.MustParse(memory)},
		}
	}
	podLevel := func(cpu, memory string) *core.ResourceRequirements {
		return &core.ResourceRequirements{Limits: core.ResourceList{core.ResourceCPU: resource.MustParse(cpu), core.ResourceMemory: resource.MustParse(memory)}}
	}
	shellHelper := core.Container{Name: "datum-shell-install", Resources: limits("10m", "64Mi")}
	tests := []struct {
		name string
		spec core.PodSpec
		// inadmissible marks a Pod the API server refuses whatever its
		// requests, which the test only checks for its requests.
		inadmissible              bool
		cpuPercent, memoryPercent int
		wantPodCPU, wantPodMemory string
		wantContainerCPU          []string
	}{
		{
			name:       "off sets Pod requests to its limits",
			spec:       core.PodSpec{Resources: podLevel("2", "4Gi"), Containers: []core.Container{{Name: "a"}, {Name: "b"}}},
			wantPodCPU: "2", wantPodMemory: "4Gi",
			wantContainerCPU: []string{"", ""},
		},
		{
			name:       "100 percent is off",
			spec:       core.PodSpec{Resources: podLevel("2", "4Gi"), Containers: []core.Container{{Name: "a", Resources: limits("1", "1Gi")}}},
			cpuPercent: 100, memoryPercent: 100,
			wantPodCPU: "2", wantPodMemory: "4Gi",
			wantContainerCPU: []string{"1"},
		},
		{
			name:       "Pod requests round up",
			spec:       core.PodSpec{Resources: podLevel("1", "1Gi"), Containers: []core.Container{{Name: "a"}}},
			cpuPercent: 33, memoryPercent: 33,
			wantPodCPU: "330m", wantPodMemory: "354334802",
			wantContainerCPU: []string{""},
		},
		{
			name: "container requests rounding past the Pod's are trimmed",
			spec: core.PodSpec{Resources: podLevel("1", "3Gi"), Containers: []core.Container{
				{Name: "a", Resources: limits("333m", "1Gi")}, {Name: "b", Resources: limits("333m", "1Gi")}, {Name: "c", Resources: limits("334m", "1Gi")},
			}},
			cpuPercent: 10,
			wantPodCPU: "100m", wantPodMemory: "3Gi",
			wantContainerCPU: []string{"34m", "34m", "32m"},
		},
		{
			name: "the Pod request covers the largest init container",
			spec: core.PodSpec{
				Resources:      podLevel("50m", "128Mi"),
				InitContainers: []core.Container{shellHelper},
				Containers:     []core.Container{{Name: "a"}},
			},
			cpuPercent: 10,
			wantPodCPU: "10m", wantPodMemory: "128Mi",
			wantContainerCPU: []string{""},
		},
		{
			name: "the init container floor never exceeds the Pod limit",
			spec: core.PodSpec{
				Resources:      podLevel("5m", "128Mi"),
				InitContainers: []core.Container{shellHelper},
				Containers:     []core.Container{{Name: "a"}},
			},
			cpuPercent:   10,
			inadmissible: true,
			wantPodCPU:   "5m", wantPodMemory: "128Mi",
			wantContainerCPU: []string{""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			applyResourceOvercommit(&tt.spec, tt.cpuPercent, tt.memoryPercent)
			assertLimitEqual(t, tt.spec.Resources.Requests, core.ResourceCPU, resource.MustParse(tt.wantPodCPU))
			assertLimitEqual(t, tt.spec.Resources.Requests, core.ResourceMemory, resource.MustParse(tt.wantPodMemory))
			for i, want := range tt.wantContainerCPU {
				request, ok := tt.spec.Containers[i].Resources.Requests[core.ResourceCPU]
				if want == "" {
					if ok {
						t.Errorf("container %d CPU request = %s, want none", i, request.String())
					}
					continue
				}
				if !ok || request.Cmp(resource.MustParse(want)) != 0 {
					t.Errorf("container %d CPU request = %s, want %s", i, request.String(), want)
				}
			}
			if !tt.inadmissible {
				assertPodResourcesAdmissible(t, &tt.spec)
			}
		})
	}
}

// A Pod built with per-container shares keeps running untouched: Pod and
// container resources are immutable, so patching the Pod-level shape onto it
// would be refused on every reconcile. The shape applies when the Pod is next
// created.
func TestReconcile_ExistingSplitPodIsNotResized(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = videoInstanceType
		i.Spec.Runtime.Sandbox.Containers = videoContainers(nil)
	})
	share := core.ResourceList{core.ResourceCPU: resource.MustParse("3200m"), core.ResourceMemory: resource.MustParse("6553Mi")}
	existing := &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testInstanceName,
			Namespace:         testInstanceNamespace,
			CreationTimestamp: metav1.Now(),
			Labels:            map[string]string{managedByLabel: managedByValue, instanceLabel: testInstanceName},
		},
		Spec: core.PodSpec{SecurityContext: &core.PodSecurityContext{Sysctls: append([]core.Sysctl(nil), guestDADSysctls...)}},
	}
	for _, container := range instance.Spec.Runtime.Sandbox.Containers {
		existing.Spec.Containers = append(existing.Spec.Containers, core.Container{
			Name: container.Name, Image: container.Image,
			Resources: core.ResourceRequirements{Limits: share.DeepCopy(), Requests: share.DeepCopy()},
		})
	}
	before := existing.Spec.DeepCopy()

	var patches []string
	r, c := newInterceptedReconciler(t, nil, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*core.Pod); ok {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				patches = append(patches, string(data))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, instance, publishedVideoInstanceType(), existing)
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	if len(patches) == 0 {
		t.Fatal("expected the reconcile to patch the existing Pod's metadata")
	}
	for _, data := range patches {
		if strings.Contains(data, `"spec"`) {
			t.Errorf("reconcile patched the existing Pod's spec: %s", data)
		}
	}
	pod, found := getPod(t, c)
	if !found {
		t.Fatal("expected the existing Pod to remain")
	}
	if !reflect.DeepEqual(pod.Spec.Containers, before.Containers) || pod.Spec.Resources != nil {
		t.Errorf("existing Pod resources changed: Pod-level %+v, containers %+v", pod.Spec.Resources, pod.Spec.Containers)
	}
}

// The shell helper init container requests 10m of CPU, more than a small
// instance's overcommitted Pod request.
func TestReconcile_SmallInstanceRequestCoversTheShellHelper(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = ""
		i.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{sizingContainer("app", "50m", "128Mi")}
	})
	cfg := &config.KataProvider{}
	cfg.DownstreamResourceManagement.ShellReaperImage = "ghcr.io/datum-cloud/compute@sha256:" + strings.Repeat("a", 64)
	r, c := newReconciler(t, cfg, instance)
	r.CPURequestPercent = 10
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	pod, found := getPod(t, c)
	if !found || len(pod.Spec.InitContainers) == 0 {
		t.Fatal("expected a Pod with the shell helper")
	}
	assertLimitEqual(t, pod.Spec.Resources.Requests, core.ResourceCPU, resource.MustParse("10m"))
	assertPodResourcesAdmissible(t, &pod.Spec)
}

// dropPodLevelResources fakes an API server with the PodLevelResources
// feature gate off, which drops the field from a Pod it creates.
func dropPodLevelResources(creates *int) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*core.Pod); ok {
				*creates++
				pod.Spec.Resources = nil
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

func TestReconcile_DroppedPodLevelResourcesStopTheInstance(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = videoInstanceType
		i.Spec.Runtime.Sandbox.Containers = videoContainers(nil)
	})
	var creates int
	r, c := newInterceptedReconciler(t, nil, dropPodLevelResources(&creates), instance, publishedVideoInstanceType())

	result, err := r.Reconcile(context.Background(), instanceRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter <= 0 {
		t.Error("expected a requeue so the instance starts once the cell is fixed")
	}
	if _, found := getPod(t, c); found {
		t.Fatal("an unsized Pod was left running")
	}
	for _, conditionType := range []string{computev1alpha.InstanceProgrammed, computev1alpha.InstanceAvailable} {
		condition := apimeta.FindStatusCondition(getInstance(t, c).Status.Conditions, conditionType)
		if condition == nil || condition.Status != metav1.ConditionFalse ||
			condition.Reason != computev1alpha.InstanceProgrammedReasonConfigurationError ||
			condition.Message != podLevelResourcesUnsupportedMessage {
			t.Fatalf("%s = %+v, want a ConfigurationError naming Pod-level resources", conditionType, condition)
		}
	}

	// The Pod's deletion re-triggers the reconcile. It must not create another
	// Pod for the API server to strip.
	if result, err := r.Reconcile(context.Background(), instanceRequest()); err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("second reconcile: result=%v error=%v, want a requeue", result, err)
	}
	if creates != 1 {
		t.Errorf("created %d Pods, want 1 while the cell drops Pod-level resources", creates)
	}
}

func TestReconcile_DroppedPodLevelResourcesSpareUnsizedInstances(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = ""
	})
	var creates int
	r, c := newInterceptedReconciler(t, nil, dropPodLevelResources(&creates), instance)
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	if _, found := getPod(t, c); !found {
		t.Fatal("an instance sized per container needs no Pod-level resources")
	}
}

// Limits can outgrow an instance after its Pod booted, for example when a
// published type shrinks. The running Pod keeps its size and the instance
// keeps reporting from it; only a new Pod is refused.
func TestReconcile_OverBudgetLimitsKeepARunningPod(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{
			sizingContainer("app", "1200m", ""), sizingContainer("sidecar", "", ""),
		}
	})
	booted := core.ResourceList{core.ResourceCPU: resource.MustParse("1"), core.ResourceMemory: resource.MustParse("2Gi")}
	existing := &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testInstanceName,
			Namespace:         testInstanceNamespace,
			CreationTimestamp: metav1.Now(),
			Labels:            map[string]string{managedByLabel: managedByValue, instanceLabel: testInstanceName},
		},
		Spec: core.PodSpec{
			SecurityContext: &core.PodSecurityContext{Sysctls: append([]core.Sysctl(nil), guestDADSysctls...)},
			Resources:       &core.ResourceRequirements{Limits: booted.DeepCopy(), Requests: booted.DeepCopy()},
			Containers: []core.Container{
				{Name: "app", Image: "ghcr.io/example/app:latest"},
				{Name: "sidecar", Image: "ghcr.io/example/sidecar:latest"},
			},
		},
		Status: core.PodStatus{Phase: core.PodRunning},
	}
	before := existing.Spec.DeepCopy()
	r, c := newReconciler(t, nil, instance, existing)

	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	pod, found := getPod(t, c)
	if !found {
		t.Fatal("the running Pod was removed")
	}
	if !reflect.DeepEqual(pod.Spec, *before) {
		t.Errorf("the running Pod's spec changed: %+v", pod.Spec)
	}
	for _, conditionType := range []string{computev1alpha.InstanceProgrammed, computev1alpha.InstanceAvailable} {
		condition := apimeta.FindStatusCondition(getInstance(t, c).Status.Conditions, conditionType)
		if condition == nil || condition.Status != metav1.ConditionTrue {
			t.Errorf("%s = %+v, want True from the running Pod", conditionType, condition)
		}
	}

	// Once the Pod is gone, the next one would be built from limits the
	// instance cannot hold, so it is refused.
	if err := c.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	if _, found := getPod(t, c); found {
		t.Fatal("a Pod was created from limits the instance cannot hold")
	}
	condition := apimeta.FindStatusCondition(getInstance(t, c).Status.Conditions, computev1alpha.InstanceProgrammed)
	if condition == nil || condition.Reason != computev1alpha.InstanceProgrammedReasonConfigurationError ||
		!strings.Contains(condition.Message, "add up to more") {
		t.Fatalf("Programmed = %+v, want a ConfigurationError for the new Pod", condition)
	}
}

// The shared Pod builder refuses container limits on a class that does not
// declare containerResourceLimits, so this proves the class declares it and
// the capped container is built within the instance type.
func TestReconcile_CappedContainerBuildsWithinTheInstanceType(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Runtime.Resources.InstanceType = instancetype.D1Standard2
		i.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{
			sizingContainer("app", "", ""), sizingContainer("sidecar", "500m", "512Mi"),
		}
	})
	r, c := newReconciler(t, nil, instance)
	if _, err := instancepod.BuildPod(instance, r.podOptions(instance)); err != nil {
		t.Fatalf("the Pod builder refused a capped container: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatal(err)
	}
	pod, found := getPod(t, c)
	if !found {
		t.Fatalf("no Pod; Programmed = %+v", apimeta.FindStatusCondition(getInstance(t, c).Status.Conditions, computev1alpha.InstanceProgrammed))
	}
	assertLimitEqual(t, pod.Spec.Resources.Limits, core.ResourceCPU, resource.MustParse("1"))
	assertLimitEqual(t, pod.Spec.Resources.Limits, core.ResourceMemory, resource.MustParse("2Gi"))
	app, sidecar := pod.Spec.Containers[0], pod.Spec.Containers[1]
	if len(app.Resources.Limits) != 0 || len(app.Resources.Requests) != 0 {
		t.Errorf("uncapped container carries resources %+v, want none", app.Resources)
	}
	assertLimitEqual(t, sidecar.Resources.Limits, core.ResourceCPU, resource.MustParse("500m"))
	assertLimitEqual(t, sidecar.Resources.Limits, core.ResourceMemory, resource.MustParse("512Mi"))
	assertPodResourcesAdmissible(t, &pod.Spec)
}
