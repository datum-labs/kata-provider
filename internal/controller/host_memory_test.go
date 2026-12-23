// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	computev1alpha "go.datum.net/compute/api/v1alpha"

	"go.datum.net/kata-provider/internal/config"
)

func kataNode(name string, memory string, extraLabels map[string]string) *core.Node {
	return kataNodeWithAllocatable(name, memory, memory, extraLabels)
}

func kataNodeWithAllocatable(name, capacity, allocatable string, extraLabels map[string]string) *core.Node {
	nodeLabels := map[string]string{}
	for key, value := range DefaultNodeSelector {
		nodeLabels[key] = value
	}
	for key, value := range extraLabels {
		nodeLabels[key] = value
	}
	return &core.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels},
		Status: core.NodeStatus{
			Capacity:    core.ResourceList{core.ResourceMemory: resource.MustParse(capacity)},
			Allocatable: core.ResourceList{core.ResourceMemory: resource.MustParse(allocatable)},
		},
	}
}

func TestGuestMemoryMiB(t *testing.T) {
	limits := func(memory string) core.ResourceRequirements {
		return core.ResourceRequirements{Limits: core.ResourceList{core.ResourceMemory: resource.MustParse(memory)}}
	}
	tests := []struct {
		name     string
		spec     core.PodSpec
		overhead int64
		want     int64
	}{
		{
			name:     "one container",
			spec:     core.PodSpec{Containers: []core.Container{{Resources: limits("4Gi")}}},
			overhead: 2048,
			want:     4096 + 2048,
		},
		{
			name:     "a d1-standard-2 guest under the runtime-rs installer",
			spec:     core.PodSpec{Containers: []core.Container{{Resources: limits("2Gi")}}},
			overhead: 192,
			want:     2240,
		},
		{
			name: "five containers sum",
			spec: core.PodSpec{Containers: []core.Container{
				{Resources: limits("32Gi")}, {Resources: limits("32Gi")}, {Resources: limits("32Gi")},
				{Resources: limits("32Gi")}, {Resources: limits("32Gi")},
			}},
			overhead: 2048,
			want:     5*32*1024 + 2048,
		},
		{
			name: "the Pod-level limit sizes the guest, not uncapped containers",
			spec: core.PodSpec{
				Resources:  &core.ResourceRequirements{Limits: core.ResourceList{core.ResourceMemory: resource.MustParse("32Gi")}},
				Containers: []core.Container{{}, {}, {}, {}, {}},
			},
			overhead: 192,
			want:     32*1024 + 192,
		},
		{
			name: "a capped container does not add to the Pod-level limit",
			spec: core.PodSpec{
				Resources:  &core.ResourceRequirements{Limits: core.ResourceList{core.ResourceMemory: resource.MustParse("32Gi")}},
				Containers: []core.Container{{Resources: limits("8Gi")}, {}},
			},
			overhead: 2048,
			want:     32*1024 + 2048,
		},
		{
			name:     "partial mebibyte rounds up",
			spec:     core.PodSpec{Containers: []core.Container{{Resources: limits("1000k")}}},
			overhead: 0,
			want:     1,
		},
		{
			name: "init containers do not count",
			spec: core.PodSpec{
				InitContainers: []core.Container{{Resources: limits("8Gi")}},
				Containers:     []core.Container{{Resources: limits("1Gi")}},
			},
			overhead: 512,
			want:     1024 + 512,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := guestMemoryMiB(&tc.spec, tc.overhead); got != tc.want {
				t.Errorf("guestMemoryMiB = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGuestMemoryOverheadMiB(t *testing.T) {
	if got := guestMemoryOverheadMiB(nil); got != defaultGuestMemoryOverheadMiB {
		t.Errorf("nil config = %d, want %d", got, defaultGuestMemoryOverheadMiB)
	}
	cfg := &config.KataProvider{}
	cfg.DownstreamResourceManagement.GuestMemoryOverheadMiB = 256
	if got := guestMemoryOverheadMiB(cfg); got != 256 {
		t.Errorf("configured = %d, want 256", got)
	}
}

func TestReadmeOverheadMatchesInstallerDefaultMemory(t *testing.T) {
	installer, err := os.ReadFile("../../config/overlays/runtime-rs-installer/configuration.toml")
	if err != nil {
		t.Fatalf("read installer configuration: %v", err)
	}
	defaultMemory := regexp.MustCompile(`(?m)^default_memory\s*=\s*(\d+)`).FindSubmatch(installer)
	if defaultMemory == nil {
		t.Fatal("installer configuration sets no default_memory")
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	documented := regexp.MustCompile(`(?m)^\s*guestMemoryOverheadMiB:\s*(\d+)`).FindSubmatch(readme)
	if documented == nil {
		t.Fatal("README documents no guestMemoryOverheadMiB for the runtime-rs installer")
	}
	if string(documented[1]) != string(defaultMemory[1]) {
		t.Errorf("README guestMemoryOverheadMiB = %s, installer default_memory = %s", documented[1], defaultMemory[1])
	}
}

func TestRequireHostMemory(t *testing.T) {
	want := core.NodeSelectorRequirement{Key: HostMemoryLabel, Operator: core.NodeSelectorOpGt, Values: []string{"165887"}}

	t.Run("no affinity", func(t *testing.T) {
		spec := core.PodSpec{}
		requireHostMemory(&spec, 165888)
		terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
			t.Fatalf("terms = %+v, want one term with one requirement", terms)
		}
		got := terms[0].MatchExpressions[0]
		if got.Key != want.Key || got.Operator != want.Operator || got.Values[0] != want.Values[0] {
			t.Errorf("requirement = %+v, want %+v", got, want)
		}
	})

	t.Run("existing terms each gain the requirement", func(t *testing.T) {
		other := core.NodeSelectorRequirement{Key: "zone", Operator: core.NodeSelectorOpIn, Values: []string{"a"}}
		spec := core.PodSpec{Affinity: &core.Affinity{NodeAffinity: &core.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
				{MatchExpressions: []core.NodeSelectorRequirement{other}},
				{MatchExpressions: []core.NodeSelectorRequirement{other}},
			}},
		}}}
		requireHostMemory(&spec, 165888)
		for i, term := range spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			if len(term.MatchExpressions) != 2 || term.MatchExpressions[1].Key != HostMemoryLabel {
				t.Errorf("term %d = %+v, want the zone requirement and the memory requirement", i, term)
			}
		}
	})
}

func TestNodeMemoryReconciler(t *testing.T) {
	tests := []struct {
		name      string
		node      *core.Node
		wantLabel string
	}{
		{
			name:      "a kata node is labeled with its allocatable memory, not its capacity",
			node:      kataNodeWithAllocatable("small", "131428176Ki", "130932560Ki", nil),
			wantLabel: "127863",
		},
		{
			name:      "a stale label is corrected",
			node:      kataNode("grown", "256Gi", map[string]string{HostMemoryLabel: "128"}),
			wantLabel: "262144",
		},
		{
			name: "a node outside the selector is left alone",
			node: &core.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "plain"},
				Status:     core.NodeStatus{Capacity: core.ResourceList{core.ResourceMemory: resource.MustParse("64Gi")}},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(tc.node).Build()
			r := &NodeMemoryReconciler{Client: c}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.node.Name}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			var got core.Node
			if err := c.Get(context.Background(), client.ObjectKey{Name: tc.node.Name}, &got); err != nil {
				t.Fatalf("get node: %v", err)
			}
			if label := got.Labels[HostMemoryLabel]; label != tc.wantLabel {
				t.Errorf("label = %q, want %q", label, tc.wantLabel)
			}
		})
	}
}

func TestReconcile_PodRequiresAHostThatHoldsTheGuest(t *testing.T) {
	r, c := newReconciler(t, nil, newTestInstance(), kataNode("big", "256Gi", map[string]string{HostMemoryLabel: "262144"}))
	if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	pod, ok := getPod(t, c)
	if !ok {
		t.Fatal("expected a pod")
	}
	guest := guestMemoryMiB(&pod.Spec, defaultGuestMemoryOverheadMiB)
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatal("expected a required node affinity")
	}
	found := false
	for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, requirement := range term.MatchExpressions {
			if requirement.Key == HostMemoryLabel && requirement.Operator == core.NodeSelectorOpGt {
				found = true
				if want := guest - 1; requirement.Values[0] != strconv.FormatInt(want, 10) {
					t.Errorf("requirement value = %s, want %d", requirement.Values[0], want)
				}
			}
		}
	}
	if !found {
		t.Error("expected the host memory requirement")
	}
}

func TestReconcile_GuestLargerThanEveryHostIsReported(t *testing.T) {
	instance := newTestInstance(func(instance *computev1alpha.Instance) {
		// With no instance type, the container limits size the guest.
		instance.Spec.Runtime.Resources.InstanceType = ""
		instance.Spec.Runtime.Sandbox.Containers[0].Resources = &computev1alpha.ContainerResourceRequirements{
			Limits: core.ResourceList{
				core.ResourceCPU:    resource.MustParse("1"),
				core.ResourceMemory: resource.MustParse("160Gi"),
			},
		}
	})
	r, c := newReconciler(t, nil, instance, kataNode("small", "128Gi", map[string]string{HostMemoryLabel: "131072"}))
	result, err := r.Reconcile(context.Background(), instanceRequest())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, ok := getPod(t, c); ok {
		t.Error("expected no pod for a guest no host can boot")
	}
	if result.RequeueAfter == 0 {
		t.Error("expected a requeue so a larger host can still take the guest")
	}
	condition := meta.FindStatusCondition(getInstance(t, c).Status.Conditions, computev1alpha.InstanceProgrammed)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != computev1alpha.InstanceProgrammedReasonConfigurationError {
		t.Fatalf("Programmed = %+v, want False with ConfigurationError", condition)
	}
}

// instanceWithMemory returns an instance sized by its container limits alone,
// since an instance type would take precedence over them.
func instanceWithMemory(memory string) *computev1alpha.Instance {
	return newTestInstance(func(instance *computev1alpha.Instance) {
		instance.Spec.Runtime.Resources.InstanceType = ""
		instance.Spec.Runtime.Sandbox.Containers[0].Resources = &computev1alpha.ContainerResourceRequirements{
			Limits: core.ResourceList{
				core.ResourceCPU:    resource.MustParse("1"),
				core.ResourceMemory: resource.MustParse(memory),
			},
		}
	})
}

func TestReconcile_HostSizeCheck(t *testing.T) {
	tests := []struct {
		name    string
		guest   string
		nodes   []client.Object
		wantPod bool
	}{
		{
			name:  "a partly labeled fleet places a guest that fits the unlabeled host",
			guest: "16Gi",
			nodes: []client.Object{
				kataNode("small", "8Gi", map[string]string{HostMemoryLabel: "8192"}),
				kataNode("large", "32Gi", nil),
			},
			wantPod: true,
		},
		{
			name:  "an unlabeled fleet still refuses a guest no host can hold",
			guest: "160Gi",
			nodes: []client.Object{kataNode("unlabeled", "128Gi", nil)},
		},
		{
			name:  "a guest between allocatable and capacity is refused",
			guest: "62Gi",
			nodes: []client.Object{kataNodeWithAllocatable("host", "64Gi", "60Gi", nil)},
		},
		{
			name:    "hosts that report no memory do not block placement",
			guest:   "160Gi",
			nodes:   []client.Object{&core.Node{ObjectMeta: metav1.ObjectMeta{Name: "new", Labels: DefaultNodeSelector}}},
			wantPod: true,
		},
		{
			name:  "a host that has not reported memory yet defers the refusal",
			guest: "16Gi",
			nodes: []client.Object{
				kataNode("small", "8Gi", nil),
				&core.Node{ObjectMeta: metav1.ObjectMeta{Name: "new", Labels: DefaultNodeSelector}},
			},
			wantPod: true,
		},
		{
			name:    "no kata hosts at all do not block placement",
			guest:   "160Gi",
			wantPod: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := append([]client.Object{instanceWithMemory(tc.guest)}, tc.nodes...)
			r, c := newReconciler(t, nil, objects...)
			if _, err := r.Reconcile(context.Background(), instanceRequest()); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if _, ok := getPod(t, c); ok != tc.wantPod {
				t.Errorf("pod created = %v, want %v", ok, tc.wantPod)
			}
		})
	}
}

func TestSyncInstanceStatus_UnschedulablePodSaysWhy(t *testing.T) {
	instance := newTestInstance()
	r, c := newReconciler(t, nil, instance)
	pod := &core.Pod{Status: core.PodStatus{
		Phase: core.PodPending,
		Conditions: []core.PodCondition{{
			Type:   core.PodScheduled,
			Status: core.ConditionFalse,
			Reason: core.PodReasonUnschedulable,
		}},
	}}
	if err := r.syncInstanceStatus(context.Background(), instance, pod); err != nil {
		t.Fatalf("sync: %v", err)
	}
	condition := meta.FindStatusCondition(getInstance(t, c).Status.Conditions, computev1alpha.InstanceAvailable)
	if condition == nil || condition.Message != unschedulableMessage {
		t.Fatalf("Available = %+v, want message %q", condition, unschedulableMessage)
	}
}
