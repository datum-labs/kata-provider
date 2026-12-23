# Kata Provider

The Datum compute provider for the **`general-purpose` runtime class**: an
instance runs the customer's own Linux container image, isolated in its own
kernel by [Kata Containers](https://katacontainers.io) rather than sharing the
host's.

A runtime class is a published promise about isolation, image compatibility,
startup latency, and price, and a customer selects one on their workload. The
platform owns the catalog of classes; this repository is one provider serving
one entry in it. The `unikernel` class — very fast starts, very low per-instance
overhead, narrow image compatibility — is served by a separate provider,
released and operated separately, so a fault in one class cannot take the other
down.

What this class offers, and what it does not:

| | |
| --- | --- |
| **Isolation** | A per-instance kernel and virtual machine boundary, not a shared kernel. |
| **Compatibility** | Ordinary Linux container images. No position-independent binary requirement, no RAM-resident root filesystem. The class publishes the capabilities it grants by default — enough for a stock image to start — and a container can request any other Linux capability it needs. A capability applies only inside the instance's own virtual machine. |
| **Startup** | Slower than the unikernel class: a guest kernel boots per instance. |
| **Not served** | Virtual machine instances booting a customer-supplied image, and disk-backed volumes. Both are refused at apply time, naming the class, rather than quietly dropped. |

The provider only ever claims the Instances labelled with the class it serves.
Instances of another class in the same cell are not read, not cached, and not
touched.

## What it requires from the cluster

The provider realizes an instance as a Pod on a real kubelet node, so the cell
cluster it runs in must already provide:

1. **Kata Containers installed on the nodes** that will run instances — normally
   via [`kata-deploy`](https://github.com/kata-containers/kata-containers/tree/main/tools/packaging/kata-deploy).
   The nodes must support hardware virtualization.
2. **A Kubernetes `RuntimeClass` object** naming the Kata handler. This is *not*
   Datum's runtime class: it is the node-level binding that points the kubelet
   at Kata. `kata-deploy` creates it; where the runtime is installed by other
   means, enable the `kata_runtimeclass` component. The handler defaults to
   `kata-clh`, Cloud Hypervisor, which reserves far less memory per instance
   than QEMU and so raises instance density. The handler stays configurable,
   because it is a deployment choice — and an arm64 cluster must set
   `kata-qemu`, since Kata 4.x builds Cloud Hypervisor for x86_64 only.
3. **Labelled nodes.** Instance Pods select `katacontainers.io/kata-runtime=true`,
   which `kata-deploy` applies to every node it has installed the runtime on.
   Override the selector, and add tolerations, in the provider's config.
4. **A cell that exempts this runtime class from the PodSecurity profile it
   enforces.** The class publishes the security configuration it grants a
   container that asks for nothing, and the platform writes that configuration
   onto the container, so a customer reads on their own workload exactly what
   their instance runs with. The provider adds nothing of its own.

   The published default drops every capability and adds back ten: `CHOWN`,
   `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `NET_BIND_SERVICE`, `SETFCAP`,
   `SETGID`, `SETPCAP`, `SETUID`. That is Docker's default capability set less
   the four that reach past an ordinary application — `NET_RAW`, `SYS_CHROOT`,
   `MKNOD`, `AUDIT_WRITE` — and it is what nginx, Postgres, and any image that
   uses `gosu` or `su-exec` to drop from root to a service account need in
   order to start. Privilege escalation is denied and the runtime's own seccomp
   profile applies. A container needing anything beyond that asks for it, and
   the class grants any Linux capability on request.

   Those ten sit inside what `baseline` already permits, so the published
   default starts on an unexempted cell. A cell's profile must still admit the
   root user that most stock images start as, and whatever a customer's
   containers request beyond the baseline list, such as `SYS_ADMIN` or
   `NET_ADMIN`. `restricted` permits only `NET_BIND_SERVICE` and refuses root.
   A cell therefore exempts the Kata runtime class itself, through the API
   server's PodSecurity admission configuration, rather than exempting
   namespaces: the exemption then covers exactly the Pods that run in a virtual
   machine and leaves every other Pod in the same tenant namespace enforced.

   The exemption is safe because an instance is a virtual machine: capabilities,
   root, and system calls act on the guest kernel, not the host. What a guest
   does not confine is host namespaces, host ports, host paths, and privileged
   host containers, and the provider never produces any of them; a unit test
   pins that. Keep the Kata runtime handler's
   `privileged_without_host_devices` set, so that even a privileged guest
   receives no host devices. Until a cell is exempted, an instance that requests
   a capability the profile refuses reports a configuration error rather than
   starting. A request the class itself refuses, such as adding `ALL` or a
   `CAP_`-prefixed name, also reports a configuration error that says how to fix
   it; the provider then waits for the instance to change instead of retrying.
5. **Kubelets that admit the class's three namespaced forwarding sysctls.** Add
   these exact names to `allowedUnsafeSysctls` on every node selected by this
   provider:

   - `net.ipv4.ip_forward`
   - `net.ipv6.conf.all.forwarding`
   - `net.ipv6.conf.default.forwarding`

   Do not use a wildcard. Kubernetes classifies these as unsafe even though
   they are network-namespace scoped, so publishing them in the Datum runtime
   class is necessary for Compute admission but does not replace kubelet
   admission. Kata's [sysctl guide][kata-sysctls] confirms that namespaced Pod
   sysctls are applied inside the guest and documents the same kubelet
   prerequisite. The cell's PodSecurity configuration must also admit them for
   the Kata runtime class. The provider changes neither node sysctls nor the
   host network namespace.

   A router normally requests value `"1"` for all three. The IPv6 `all` value
   covers interfaces present at sandbox startup and `default` makes later
   interfaces, including TUN devices, inherit forwarding. Enabling IPv6
   forwarding also changes Linux Router Advertisement acceptance; the workload
   must preserve its uplink route explicitly if that route came from RA. This
   class does not expose `accept_ra`, and sysctl support alone does not promise
   broader VPC routing.
6. **The compute CRDs**, which are owned and published by the compute control
   plane, not by this repository.

## Deploying

The manifests are kustomize base + components + overlays:

```
config/base/manager      the Deployment, its Service, ServiceAccount, and config file
config/components/       opt-in pieces: controller_rbac, leader_election, kata_runtimeclass
config/overlays/cell     what a cell runs: leader election, RBAC, control-plane scheduling
config/overlays/dev      a single dev cluster: RBAC and a locally declared RuntimeClass
config/overlays/runtime-rs-installer   places the Kata runtime-rs shim on Talos nodes
config/components/node-telemetry     Kata pipeline for the shared compute collector
config/components/resource-metrics   CPU and memory recording rules for Kata instances
```

Create the provider namespace before applying the cell or dev overlay; neither
creates it automatically.

```bash
kubectl create namespace kata-provider-system
kubectl apply -k config/overlays/cell
```

### Instance DNS

By default an instance inherits the resolver configuration the cluster hands a
Pod. A guest runs its own network stack, so a cluster-local resolver is often
unreachable from inside it, and a cell whose instances must resolve names
configures resolvers once, for every instance the provider creates, in the
provider's config file:

```yaml
downstreamResourceManagement:
  instanceDNS:
    nameservers:
      - 2606:4700:4700::1111
      - 2001:4860:4860::8888
```

The setting has the shape of a Pod's `dnsConfig`: `nameservers`, optional
`searches`, and optional `options`. When it is set, an instance resolves names
through exactly those nameservers; the cluster's resolver and the node's
`resolv.conf` play no part. Nameservers may be IPv4 or IPv6, and an IPv6-only
list is valid. At least one nameserver is required, and the provider refuses to
start without one. A tenant cannot change this per instance.

### Instance IPv6 DAD

The provider sets `net.ipv6.conf.all.accept_dad=0` and
`net.ipv6.conf.default.accept_dad=0` on each instance Pod. Tenants cannot
request a different DAD value through the class's supported sandbox sysctls.
These are unsafe Pod sysctls in Kubernetes. Before rolling out this provider, allow both
names in the kubelet's `allowedUnsafeSysctls` on every node that runs Kata
instances. The existing PodSecurity runtime-class exemption must also cover
these Pods. Without the kubelet allow-list, new instances cannot start. The
provider replaces existing instance Pods to apply the immutable sysctls, so
rolling out this change restarts running instances.

The class continues to grant `NET_ADMIN` on request. A container with guest
network administration privileges can change network settings after startup;
the provider enforces the Pod configuration, not immutable guest kernel state.

The ClusterRole in `config/components/controller_rbac/role.yaml` is generated
from the kubebuilder markers in `internal/`. Change the markers and run
`make manifests`; a hand-edit there disappears on the next regeneration and
leaves the controller wedged on a denied informer.

## Instance logs

The [node telemetry component](config/components/node-telemetry/README.md)
adds a Kata pipeline to the shared compute collector. It sends application
output to Datum's project log service with instance, container, and project
identity. Infra composes this component with the platform collector base and
other runtime components. The provider always marks instance Pods for the Kata
pipeline. Deploy that collector on every Kata node before rolling out the
provider. The component does not deploy another collector.

## Instance CPU and memory metrics

The [resource metrics component](config/components/resource-metrics/README.md)
records per-container CPU and memory usage from kubelet `/metrics/resource`.
The cell overlay ships its `VMRule`. Infra must scrape that kubelet endpoint
and select rules from the Kata provider namespace before the rule publishes
samples. Customer metrics expose the container name as `instance_container`.

## Usage metering

The usage controller bills each instance for the time its containers actually
run, at the instance size held in the Pod-level limits (not the overcommitted
requests). Pods created without Pod-level resources are billed at their largest
container's limits. Each window becomes two billing CloudEvents,
`compute.datumapis.com/instance/milli-cpu-seconds` (millicore-seconds) and
`compute.datumapis.com/instance/memory-seconds` (byte-seconds), tagged
`runtime_class=general-purpose` and attributed to the project decoded from
the Namespace's `meta.datumapis.com/upstream-cluster-name` label. The
controller sends them to the node-local billing collector set in
`usageMetering.endpoint`.

- **Deterministic windows.** Running time is reported on a wall-clock grid of
  `usageMetering.flushInterval` (5m by default). A final window ends at the
  container's `FinishedAt`, or at the Pod's `DeletionTimestamp` when a lost
  node never reports one. Every event id is derived from (Pod UID, meter,
  window), so a retry, a conflict, a stale read or a leader change resends
  identical events, which the gateway deduplicates.
- **State on the Pod.** The `kata.datumapis.com/usage-reported-until`
  annotation is the watermark. The `kata.datumapis.com/usage-finalizer`
  finalizer holds a deleted Pod until its guest has stopped and its last
  window is delivered. After `usageMetering.emitGiveUp` (30m) past the
  deletion, undeliverable usage is dropped so a collector outage cannot block
  deletions indefinitely.
- **Only running time.** Time spent pending, suspended, or waiting in
  CrashLoopBackOff is not billed. A Pod first seen long after it started
  (such as Pods already running when metering is rolled out) is billed from
  at most `usageMetering.maxBackfill` (15m) ago.
- **Loud drops.** Usage that is not billed, because the Namespace has no
  project label, the Pod has no size, or delivery gave up, is logged as an
  error, recorded as a Warning Event on the Pod (`UsageUnattributable`,
  `UsageUnsized`, `UsageDropped`) and counted in
  `kata_provider_usage_windows_dropped_total{reason}`.

Operating it (alerts, stuck Pods, collector outages, removing the finalizer,
decommissioning a cell) is covered in the
[usage metering runbook](docs/runbooks/usage-metering.md).

## Installing the runtime-rs shim on Talos

Talos takes its container runtimes from the machine image, and the Kata system
extension it ships carries the Go shim only. `config/overlays/runtime-rs-installer`
adds a DaemonSet that places the Rust shim, `runtime-rs`, and a matching
configuration on each compute node, from an image that carries both so nothing
is fetched at boot. The shim is installed under a distinct name and reads its
own configuration, so the Go shim the extension provides keeps working
untouched.

The image also carries the Cloud Hypervisor binary, guest kernel and guest
image from the shim's Kata release, and the installer places them under
`/opt/kata/runtime-rs`. The extension ships its own copies under `/usr/local`,
but those move with the Talos release, and a Cloud Hypervisor newer than the
shim rejects the VM configuration the shim sends. Only virtiofsd still comes
from the extension.

The overlay is independent of the provider overlays: it targets nodes rather
than the control plane, needs a namespace that admits privileged pods, and only
belongs on a cell whose machine image carries the Kata extension.

Create `kata-runtime-install` with privileged Pod Security first, or explicitly
include `config/components/runtime_rs_namespace` in a standalone overlay.
Datum's infra repository owns this namespace.

```bash
kubectl apply -k config/overlays/runtime-rs-installer
```

Placing the shim does not by itself make it reachable. containerd has to
register a runtime handler that names it, which on Talos is a machine
configuration change and a node reboot, and a `RuntimeClass` has to point at
that handler. Until both exist the installed files are inert.

That `RuntimeClass` also has to reserve memory for the VM. The provider sets
the instance's size as Pod-level limits (`spec.resources`), which needs the
`PodLevelResources` feature gate. A container gets a limit of its own only when
the customer set one, so every other container can use the whole instance. The
shim sizes each VM as the Pod-level limits plus `default_memory`, 192 MiB of
room for the guest kernel and agent. A Pod without Pod-level limits gets the
sum of its container limits instead. Guest RAM is shared memory on the host, so
every page the guest touches is charged to the Pod's host cgroup, and nothing
gives it back. That cgroup's limit is the Pod's limits plus the `RuntimeClass`
`overhead.podFixed`, so `podFixed` must cover `default_memory` plus the shim,
virtiofsd, Cloud Hypervisor and their kernel memory, which grow with the VM.
`config/components/katars_runtimeclass` sets 320Mi. With too little, a guest
that fills its memory makes the host OOM killer stop Cloud Hypervisor, and the
instance dies, instead of the guest's OOM killer stopping one of its
processes.

The host-side part is about 20 MiB for a 2 GiB VM and grows by about 4 MiB for
each GiB of guest memory the VM has touched, mostly page tables. So 320Mi holds
for a VM of up to about 28 GiB. A Pod whose limits are larger can still
outgrow its host cgroup once its guest fills.

The provider places each instance on a host with room for its VM, and estimates
the VM as the Pod-level memory limit plus `guestMemoryOverheadMiB`. That
defaults to 2048, kata-deploy's `default_memory` for `kata-clh`. With this
installer, set it to the installer's `default_memory` in the provider's
configuration, beside the `katars` runtime handler:

```yaml
downstreamResourceManagement:
  runtimeHandler: katars
  guestMemoryOverheadMiB: 192
```

## Running locally

```bash
make install                     # compute CRDs into the current cluster
make run                         # the provider, against config/base/manager/config.yaml
kubectl apply -f config/samples/instance.yaml
kubectl get instances.compute.datumapis.com
```

The sample shows the three sandbox-level settings for an instance acting as a
dual-stack router. Compute rejects every other name and every value other than
`"0"` or `"1"` against the class's published exact allowlist before the
provider creates a Pod.

[kata-sysctls]: https://github.com/kata-containers/kata-containers/blob/main/docs/how-to/how-to-use-sysctls-with-kata.md

Without Kata on the node the Pod will not be admitted, which is the correct
outcome: this provider will not fall back to a shared kernel.

## Testing

```bash
make test    # unit tests
make lint
```

When developing against an unreleased Compute API change, verify both modules
through a temporary Go workspace instead of adding a local `replace` or a
fabricated Compute version to this repository:

```bash
compute_checkout=/absolute/path/to/compute
provider_checkout=$(pwd)
verification_workspace=$(mktemp -d)
(cd "$verification_workspace" && go work init "$compute_checkout" "$provider_checkout")
GOWORK="$verification_workspace/go.work" go test ./...
```

Release ordering matters: publish the Compute API first, then update this
provider's `go.datum.net/compute` requirement to that real released version and
run the tests without the temporary workspace. Provider code using an
unreleased API is not independently buildable from its pinned dependency, and
the pin must not claim a version that does not exist.

### End-to-end

The end-to-end suites run the provider in a real cluster and assert on what a
customer and an operator would see: an instance that starts behind the runtime
its class promised, at the size it was sold, reachable at an address, stopped
when suspended, and never reported gone while it is still running.

They run in two tiers, and the tiers share their suites rather than duplicating
them.

| | `runc` | `kata` |
| --- | --- | --- |
| What executes an instance | A `RuntimeClass` named as the provider expects, handled by runc | Real Kata Containers |
| Needs hardware virtualization | No | Yes |
| Runs in CI | Yes — this is the gate | Yes, but non-blocking |
| Proves | Everything the provider decides | The above, plus isolation |

The portable tier is not a weaker version of the same test. Which instances the
provider claims, the instance it builds, the runtime class it names, where it
schedules, what it strips, what it reports, and the order it tears things down
in are all decided before any runtime executes anything, so they are provable
without a hypervisor — on any laptop, and on a GitHub runner. What genuinely
needs a guest is labelled `tier=kata` and is excluded from the portable tier
rather than softened to pass in it.

```bash
task e2e                # portable tier: create or reuse the cluster, deploy, run
task e2e TIER=kata      # every suite, against real Kata Containers
task e2e:test           # just the suites, against an environment already up
task e2e:down           # delete that tier's cluster
```

Each step is create-or-reuse, so the normal loop is `task e2e` again rather than
a cluster rebuild. The compute CRDs are installed from the exact module version
in `go.mod`, not from a branch, so the cluster's schema and the compiled API
cannot disagree. The provider is deployed in-cluster from `test/e2e/deploy`,
which is the real base and the real generated RBAC — a missing grant fails a
test here instead of shipping.

`.status.Ready` and `.status.QuotaGranted` stay Pending throughout, and the
suites assert that. Both belong to compute, no compute controller runs in this
environment, and a provider writing them would be a bug rather than a
convenience.

#### Prerequisite for the Kata tier

The Kata tier needs a Linux host with KVM. On a Mac that means a VM with nested
virtualization, which is a dedicated colima profile — never the default one:

```bash
colima start kata --vm-type vz --nested-virtualization \
  --cpu 8 --memory 16 --disk 60 --runtime docker
```

The e2e scripts find that profile's socket themselves and pass it through the
environment, so they change neither your `docker context` nor your
`~/.kube/config`.

The tier installs Cloud Hypervisor, the hypervisor the provider targets by
default, and the suites assert that instances name its RuntimeClass. Kata 4.x
builds the Cloud Hypervisor shim for x86_64 only, so an arm64 host — an Apple
silicon Mac, for example — runs the tier under QEMU instead:

```bash
task e2e TIER=kata E2E_KATA_SHIM=qemu
```

That variable picks the shim `kata-deploy` installs, the RuntimeClass name the
suites assert on, and the handler the provider is configured with, together. It
is the same override an arm64 cell makes in the provider's configuration.

CI runs this tier too, on the KVM that GitHub's standard Linux runners expose.
It is kept non-blocking anyway: that KVM is not a documented guarantee, and a
change in GitHub's fleet should not be able to block every merge.

Two things about that environment are worth knowing, because both are fatal and
neither reports itself clearly. Kata's arm64 defaults ask QEMU for a performance
monitoring unit the guest CPU does not have under nested virtualization, and a
container's 64 MB `/dev/shm` is too small to back a guest's RAM — the first
fails with a missing QEMU property, the second with what looks like a KVM fault.
Both are reapplied to the node on every `task e2e:up`, in
`hack/e2e/kata-workarounds.sh`, because both are lost whenever the thing that
owns them is rebuilt. The first applies to QEMU alone, so it is skipped where
the node runs Cloud Hypervisor.
