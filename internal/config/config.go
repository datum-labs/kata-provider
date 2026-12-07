// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:defaulter-gen=true

// KataProvider defines the configuration for the provider serving the
// general-purpose runtime class.
type KataProvider struct {
	metav1.TypeMeta

	MetricsServer MetricsServerConfig `json:"metricsServer"`

	WebhookServer WebhookServerConfig `json:"webhookServer"`

	DownstreamResourceManagement DownstreamResourceManagementConfig `json:"downstreamResourceManagement"`

	UsageMetering UsageMeteringConfig `json:"usageMetering"`
}

// +k8s:deepcopy-gen=true

// UsageMeteringConfig configures how the provider emits compute usage events
// to the billing pipeline.
type UsageMeteringConfig struct {
	// Endpoint is the HTTP URL of the Vector usage collector receiving
	// CloudEvents.
	//
	// +optional
	// +default="http://billing-usage-collector-vector.billing-system.svc.cluster.local:9880/cloudevents"
	Endpoint string `json:"endpoint,omitempty"`

	// FlushInterval is the width of the wall-clock aligned grid that running
	// usage is reported on. Each running instance costs one Pod patch per
	// interval. Defaults to 5m.
	//
	// +optional
	FlushInterval metav1.Duration `json:"flushInterval,omitempty"`

	// MaxBackfill caps how far in the past the first usage window of a Pod
	// the provider never tracked may start, such as the Pods already running
	// when metering is rolled out. Defaults to 15m.
	//
	// +optional
	MaxBackfill metav1.Duration `json:"maxBackfill,omitempty"`

	// TerminationGrace is how long past a deleted Pod's DeletionTimestamp the
	// provider waits for the kubelet to report its containers terminated
	// before it closes the final window at the DeletionTimestamp. Defaults to
	// 2m.
	//
	// +optional
	TerminationGrace metav1.Duration `json:"terminationGrace,omitempty"`

	// EmitGiveUp is how long past a deleted Pod's DeletionTimestamp the
	// provider keeps retrying undeliverable usage before it drops the usage
	// and lets the Pod go, so a collector outage cannot block deletions
	// forever. Defaults to 30m.
	//
	// +optional
	EmitGiveUp metav1.Duration `json:"emitGiveUp,omitempty"`
}

// +k8s:deepcopy-gen=true

// WebhookServerConfig configures the webhook server.
type WebhookServerConfig struct {
	// Host is the address that the server listens on. An empty value means all
	// addresses.
	Host string `json:"host"`

	// Port is the port number that the server listens on.
	// +default=9443
	Port int `json:"port"`

	// CertDir is the directory that contains the server key and certificate.
	CertDir string `json:"certDir"`

	// CertName is the server certificate name. Defaults to tls.crt.
	CertName string `json:"certName"`

	// KeyName is the server key name. Defaults to tls.key.
	KeyName string `json:"keyName"`
}

func (w *WebhookServerConfig) Options(_ context.Context, _ client.Client) webhook.Options {
	return webhook.Options{
		Host:     w.Host,
		Port:     w.Port,
		CertDir:  w.CertDir,
		CertName: w.CertName,
		KeyName:  w.KeyName,
	}
}

// +k8s:deepcopy-gen=true

// MetricsServerConfig configures the metrics server.
type MetricsServerConfig struct {
	// BindAddress is the TCP address that the server binds to.
	// +default=":8080"
	BindAddress string `json:"bindAddress"`

	// SecureServing configures the secure serving options.
	SecureServing bool `json:"secureServing"`

	// CertDir is the directory that contains the server key and certificate.
	CertDir string `json:"certDir"`

	// CertName is the server certificate name. Defaults to tls.crt.
	CertName string `json:"certName"`

	// KeyName is the server key name. Defaults to tls.key.
	KeyName string `json:"keyName"`
}

func (m *MetricsServerConfig) Options(_ context.Context, _ client.Client) metricsserver.Options {
	opts := metricsserver.Options{
		BindAddress:   m.BindAddress,
		SecureServing: m.SecureServing,
		CertDir:       m.CertDir,
		CertName:      m.CertName,
		KeyName:       m.KeyName,
	}

	if m.SecureServing {
		opts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	return opts
}

// +k8s:deepcopy-gen=true

// DownstreamResourceManagementConfig configures how the provider places
// instance Pods in the cell cluster that hosts them.
//
// Instance Pods run on ordinary kubelet nodes in the same cluster as the
// provider. A Pod therefore refers to ConfigMap and Secret volumes by name, and
// the kubelet resolves them under its own node identity. The provider never
// reads or mirrors their contents.
type DownstreamResourceManagementConfig struct {
	// ShellReaperImage is an immutable compute release image containing the
	// /shell-reaper binary. Setting it opts instance Pods into process-safe
	// shell sessions. Existing Pods are replaced during the opt-in rollout.
	// +optional
	ShellReaperImage string `json:"shellReaperImage,omitempty"`
	// NodeSelector overrides the node selector that the provider applies to
	// every instance Pod. When the field is unset, the provider selects
	// DefaultNodeSelector, which is the label that kata-deploy applies to every
	// node where it installed the runtime. Override the field where another
	// mechanism installs the runtime, or where a deployment reserves a subset
	// of the Kata-capable nodes for this class.
	//
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations overrides the tolerations that the provider applies to every
	// instance Pod. Kata-capable nodes carry no taint by default, so the
	// provider adds none. Set this field where a deployment taints the nodes
	// reserved for tenant instances.
	//
	// +optional
	Tolerations []core.Toleration `json:"tolerations,omitempty"`

	// RuntimeHandler is the name of the Kubernetes RuntimeClass that the
	// instance Pods run under. Which hypervisor and which shim a site runs are
	// deployment decisions, so this field is configurable rather than compiled
	// in. Every handler kata-deploy installs is selectable by name, and the
	// provider treats the value as opaque. Defaults to DefaultRuntimeHandler,
	// which is the Cloud Hypervisor handler.
	//
	// Set this field to kata-qemu on arm64. Kata 4.x ships Cloud Hypervisor for
	// x86_64 only, so the default handler resolves to nothing on an arm64 node,
	// and every instance on that node stays unschedulable.
	//
	// Set this field to katars to run instances on the Rust runtime-rs shim,
	// which Kata 4.x makes the upstream default. A RuntimeClass of that name
	// must exist in the cluster.
	//
	// A tenant cannot influence this value. The value comes from provider
	// configuration, never from the Instance.
	//
	// +optional
	// +default="kata-clh"
	RuntimeHandler string `json:"runtimeHandler,omitempty"`

	// EnableVPCNetworking attaches every instance to the tenant network its
	// interfaces belong to. The provider marks the Pod of an instance that
	// requests an interface, and the networking stack wires the interface up
	// from there. A cell without that stack leaves the instance on the
	// cluster's own network, where nothing outside the cell can reach it.
	//
	// The setting also decides who publishes the instance's addresses. See
	// providerOwnsInterfaceStatus.
	//
	// A tenant cannot turn this on or off. Defaults to disabled. Enable it only
	// in a cell that runs the VPC controller.
	//
	// +optional
	// +default=false
	EnableVPCNetworking bool `json:"enableVPCNetworking,omitempty"`

	// InstanceDNS is the resolver configuration that every instance receives.
	// The field has the same shape and meaning as a Pod's dnsConfig:
	// nameservers, search domains, and resolver options. When the field is set,
	// an instance resolves names through exactly these nameservers, and the
	// cluster's own resolver and the node's resolv.conf play no part. When the
	// field is unset, an instance inherits whatever the cluster hands a Pod.
	//
	// An instance's guest runs its own network stack, so a cluster-local
	// resolver is often unreachable from inside it, and a deployment points
	// instances at public resolvers instead. Nameservers may be IPv4 or IPv6
	// addresses, and a list of only IPv6 addresses is valid.
	//
	// At least one nameserver is required whenever the field is set. A tenant
	// cannot influence this value. The value comes from provider configuration,
	// never from the Instance.
	//
	// +optional
	InstanceDNS *core.PodDNSConfig `json:"instanceDNS,omitempty"`

	// +optional
	// +default=2048
	GuestMemoryOverheadMiB int64 `json:"guestMemoryOverheadMiB,omitempty"`
}

// Validate reports configuration that would make every instance Pod fail
// admission. Reporting it at startup, rather than on the first instance, keeps
// a misconfigured deployment from looking healthy until a tenant arrives.
func (c *DownstreamResourceManagementConfig) Validate() error {
	if c.ShellReaperImage != "" && !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(c.ShellReaperImage) {
		return errors.New("shellReaperImage must be pinned to a sha256 image digest")
	}
	if c.InstanceDNS == nil {
		return nil
	}
	// The API server refuses dnsPolicy None without a nameserver, and refuses
	// a nameserver that is not an IP address. Hostnames cannot be resolved
	// before a resolver exists.
	if len(c.InstanceDNS.Nameservers) == 0 {
		return errors.New("instanceDNS requires at least one nameserver")
	}
	for _, nameserver := range c.InstanceDNS.Nameservers {
		if net.ParseIP(nameserver) == nil {
			return fmt.Errorf("instanceDNS nameserver %q is not an IP address", nameserver)
		}
	}
	return nil
}
