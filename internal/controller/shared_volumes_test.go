// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	computev1alpha "go.datum.net/compute/api/v1alpha"
)

func configMapVolume(name, configMap string) core.Volume {
	return core.Volume{Name: name, VolumeSource: core.VolumeSource{
		ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: configMap}},
	}}
}

func secretVolume(name, secret string) core.Volume {
	return core.Volume{Name: name, VolumeSource: core.VolumeSource{
		Secret: &core.SecretVolumeSource{SecretName: secret},
	}}
}

func mounting(name string, volumes ...string) core.Container {
	c := core.Container{Name: name}
	for _, v := range volumes {
		c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: v, MountPath: "/mnt/" + v})
	}
	return c
}

// volumeFor returns the volume a container's mount at path refers to.
func volumeFor(t *testing.T, spec *core.PodSpec, container core.Container, path string) core.Volume {
	t.Helper()
	for _, m := range container.VolumeMounts {
		if m.MountPath != path {
			continue
		}
		for _, v := range spec.Volumes {
			if v.Name == m.Name {
				return v
			}
		}
		t.Fatalf("container %s mounts %q at %s, and the Pod has no such volume", container.Name, m.Name, path)
	}
	t.Fatalf("container %s has no mount at %s", container.Name, path)
	return core.Volume{}
}

func TestIsolateSharedConfigVolumes(t *testing.T) {
	t.Run("each container gets its own ConfigMap and Secret volume", func(t *testing.T) {
		spec := &core.PodSpec{
			Volumes: []core.Volume{configMapVolume("config", "app-config"), secretVolume("creds", "app-creds")},
			Containers: []core.Container{
				mounting("media", "config", "creds"),
				mounting("studio", "config", "creds"),
				mounting("router", "config"),
			},
		}

		isolateSharedConfigVolumes(spec)

		if len(spec.Volumes) != 5 {
			t.Fatalf("got %d volumes, want 5 (2 originals, 2 ConfigMap copies, 1 Secret copy)", len(spec.Volumes))
		}
		seen := map[string]string{}
		for _, c := range spec.Containers {
			for _, path := range []string{"/mnt/config", "/mnt/creds"} {
				if !strings.Contains(strings.Join(mountPaths(c), ","), path) {
					continue
				}
				v := volumeFor(t, spec, c, path)
				if owner, ok := seen[v.Name]; ok {
					t.Errorf("containers %s and %s share volume %s", owner, c.Name, v.Name)
				}
				seen[v.Name] = c.Name
				if errs := validation.IsDNS1123Label(v.Name); len(errs) > 0 {
					t.Errorf("volume name %q is invalid: %v", v.Name, errs)
				}
				switch path {
				case "/mnt/config":
					if v.ConfigMap == nil || v.ConfigMap.Name != "app-config" {
						t.Errorf("%s's config volume %s does not source ConfigMap app-config: %+v", c.Name, v.Name, v.VolumeSource)
					}
				case "/mnt/creds":
					if v.Secret == nil || v.Secret.SecretName != "app-creds" {
						t.Errorf("%s's creds volume %s does not source Secret app-creds: %+v", c.Name, v.Name, v.VolumeSource)
					}
				}
			}
		}
		if got := spec.Containers[0].VolumeMounts[0].Name; got != "config" {
			t.Errorf("first container's mount = %q, want the original volume", got)
		}
	})

	t.Run("an init container counts as a user", func(t *testing.T) {
		spec := &core.PodSpec{
			Volumes:        []core.Volume{configMapVolume("config", "app-config")},
			InitContainers: []core.Container{mounting("setup", "config")},
			Containers:     []core.Container{mounting("app", "config")},
		}

		isolateSharedConfigVolumes(spec)

		if spec.InitContainers[0].VolumeMounts[0].Name == spec.Containers[0].VolumeMounts[0].Name {
			t.Errorf("init container and app still share volume %q", spec.Containers[0].VolumeMounts[0].Name)
		}
	})

	t.Run("volumes Kata shares safely are left alone", func(t *testing.T) {
		spec := &core.PodSpec{
			Volumes: []core.Volume{
				configMapVolume("solo", "solo-config"),
				{Name: "scratch", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
				{Name: "token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{}}},
			},
			Containers: []core.Container{
				mounting("a", "solo", "scratch", "token"),
				mounting("b", "scratch", "token"),
			},
		}

		isolateSharedConfigVolumes(spec)

		if len(spec.Volumes) != 3 {
			t.Errorf("got %d volumes, want the 3 originals untouched: %+v", len(spec.Volumes), spec.Volumes)
		}
	})

	t.Run("a long name stays valid and does not collide", func(t *testing.T) {
		long := strings.Repeat("v", maxVolumeNameLength)
		spec := &core.PodSpec{
			Volumes:    []core.Volume{configMapVolume(long, "app-config")},
			Containers: []core.Container{mounting("a", long), mounting("b", long), mounting("c", long)},
		}

		isolateSharedConfigVolumes(spec)

		names := map[string]bool{}
		for _, v := range spec.Volumes {
			if errs := validation.IsDNS1123Label(v.Name); len(errs) > 0 {
				t.Errorf("volume name %q is invalid: %v", v.Name, errs)
			}
			if names[v.Name] {
				t.Errorf("duplicate volume name %q", v.Name)
			}
			names[v.Name] = true
		}
		if len(names) != 3 {
			t.Errorf("got %d volumes, want 3", len(names))
		}
	})
}

func mountPaths(c core.Container) []string {
	paths := make([]string, 0, len(c.VolumeMounts))
	for _, m := range c.VolumeMounts {
		paths = append(paths, m.MountPath)
	}
	return paths
}

// TestReconcile_SharedConfigMapGetsAVolumePerContainer runs an instance shaped
// like a multi-container media workload, where every container mounts the
// same ConfigMap and two share a Secret, through the platform's Pod builder.
func TestReconcile_SharedConfigMapGetsAVolumePerContainer(t *testing.T) {
	instance := newTestInstance(func(i *computev1alpha.Instance) {
		i.Spec.Volumes = []computev1alpha.InstanceVolume{
			{Name: "wrapper", VolumeSource: computev1alpha.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
				LocalObjectReference: core.LocalObjectReference{Name: "wrapper"},
			}}},
			{Name: "licence", VolumeSource: computev1alpha.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: "licence"}}},
		}
		attach := func(names ...string) []computev1alpha.VolumeAttachment {
			out := make([]computev1alpha.VolumeAttachment, 0, len(names))
			for _, n := range names {
				out = append(out, computev1alpha.VolumeAttachment{Name: n, MountPath: ptr.To("/mnt/" + n)})
			}
			return out
		}
		i.Spec.Runtime.Sandbox.Containers = []computev1alpha.SandboxContainer{
			{Name: "media", Image: "docker.io/library/alpine:3.20", VolumeAttachments: attach("wrapper", "licence")},
			{Name: "studio", Image: "docker.io/library/alpine:3.20", VolumeAttachments: attach("wrapper", "licence")},
			{Name: "router", Image: "docker.io/library/alpine:3.20", VolumeAttachments: attach("wrapper")},
		}
	})
	reconciler, fakeClient := newReconciler(t, nil, instance)

	if _, err := reconciler.Reconcile(context.Background(), instanceRequest()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	pod, found := getPod(t, fakeClient)
	if !found {
		t.Fatal("expected the instance to be backed by a pod")
	}

	for _, path := range []string{"/mnt/wrapper", "/mnt/licence"} {
		owners := map[string]string{}
		for _, c := range pod.Spec.Containers {
			if !strings.Contains(strings.Join(mountPaths(c), ","), path) {
				continue
			}
			v := volumeFor(t, &pod.Spec, c, path)
			if owner, ok := owners[v.Name]; ok {
				t.Errorf("containers %s and %s share volume %s at %s", owner, c.Name, v.Name, path)
			}
			owners[v.Name] = c.Name
		}
	}
}
