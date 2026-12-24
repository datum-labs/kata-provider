// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"crypto/sha256"
	"encoding/hex"

	core "k8s.io/api/core/v1"
)

// maxVolumeNameLength is the longest name the API server accepts for a Pod
// volume, a DNS-1123 label.
const maxVolumeNameLength = 63

// isolateSharedConfigVolumes gives each container its own copy of a ConfigMap
// or Secret volume that several containers mount. The first container keeps
// the original volume, and each later one gets a copy with the same source.
//
// Kata runtime-rs registers a shared ConfigMap or Secret volume with the guest
// agent only for the first container that mounts it. When that container
// exits, the agent deletes the volume's guest copy while the others still use
// it, and every restart of the first container fails with "No such file or
// directory" (kata-containers/kata-containers#14142). The kubelet gives each
// Pod volume its own host directory, so with one volume per container Kata
// never shares one between them. Remove this once the installed Kata release
// carries the upstream fix (datum-labs/kata-provider#98).
//
// Init containers count as users too. One that exits would leave a later
// container sharing its volume unable to start at all.
func isolateSharedConfigVolumes(spec *core.PodSpec) {
	names := make(map[string]bool, len(spec.Volumes))
	for _, volume := range spec.Volumes {
		names[volume.Name] = true
	}

	containers := make([]*core.Container, 0, len(spec.InitContainers)+len(spec.Containers))
	for i := range spec.InitContainers {
		containers = append(containers, &spec.InitContainers[i])
	}
	for i := range spec.Containers {
		containers = append(containers, &spec.Containers[i])
	}

	volumes := len(spec.Volumes)
	for i := 0; i < volumes; i++ {
		volume := spec.Volumes[i]
		if volume.ConfigMap == nil && volume.Secret == nil {
			continue
		}
		first := true
		for _, container := range containers {
			if !mountsVolume(container, volume.Name) {
				continue
			}
			if first {
				first = false
				continue
			}
			copyName := uniqueVolumeName(volume.Name, container.Name, names)
			names[copyName] = true
			copied := *volume.DeepCopy()
			copied.Name = copyName
			spec.Volumes = append(spec.Volumes, copied)
			for j := range container.VolumeMounts {
				if container.VolumeMounts[j].Name == volume.Name {
					container.VolumeMounts[j].Name = copyName
				}
			}
		}
	}
}

func mountsVolume(container *core.Container, name string) bool {
	for _, mount := range container.VolumeMounts {
		if mount.Name == name {
			return true
		}
	}
	return false
}

// uniqueVolumeName names a container's copy of a volume. The original name
// stays as a prefix so an operator reading the Pod can tell where the copy
// came from. A hash of the volume and container names keeps it under the
// length limit and unique.
func uniqueVolumeName(volume, container string, taken map[string]bool) string {
	sum := sha256.Sum256([]byte(volume + "/" + container))
	suffix := hex.EncodeToString(sum[:])
	for n := 8; n <= len(suffix); n++ {
		prefix := volume
		if limit := maxVolumeNameLength - n - 1; len(prefix) > limit {
			prefix = prefix[:limit]
		}
		name := prefix + "-" + suffix[:n]
		if !taken[name] {
			return name
		}
	}
	// Unreachable in practice: a Pod holds far fewer volumes than the
	// prefixes of a SHA-256 digest.
	return suffix[:maxVolumeNameLength]
}
