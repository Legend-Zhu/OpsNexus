// Package config defines the configuration contract pushed by the management
// side (OpsGuardWeb) to a Worker. A single Config drives both orchestration
// (the Service block, mapped to a swarm.ServiceSpec by the orchestrator) and
// monitoring (the Monitoring block, consumed by the monitor).
//
// The schema is documented in docs/Worker-设计方案.md §4.2.
package config

// Config is the root configuration object.
type Config struct {
	Service    Service    `yaml:"service" json:"service"`
	Monitoring Monitoring `yaml:"monitoring" json:"monitoring"`

	// monitoringExplicit records that the source document carried an explicit
	// `monitoring.enabled` key. `enabled: false` alone is otherwise
	// indistinguishable from a block that was never mentioned — both parse to
	// the zero Monitoring. Set by LoadBytes; read through MonitoringMentioned.
	monitoringExplicit bool
}

// MonitoringMentioned reports whether the config states a monitoring block to
// apply: any check, or an explicit `enabled` key — turning monitoring off is a
// statement, not an omission. An absent block, `monitoring: {}`, empty check
// lists, and the empty block a reverse-translated prefill ends with all mean
// "not mentioned": the engine holds no monitoring, so such a config must
// leave the monitoring registered elsewhere (alert rules) untouched.
func (c *Config) MonitoringMentioned() bool {
	if c == nil {
		return false
	}
	m := c.Monitoring
	return c.monitoringExplicit ||
		len(m.PortChecks) > 0 || len(m.HTTPChecks) > 0 || len(m.LogChecks) > 0 ||
		len(m.ResourceThresholds) > 0 || len(m.PostDeployChecks) > 0
}

// Service describes the desired swarm service.
type Service struct {
	Name  string `yaml:"name" json:"name"`
	Image string `yaml:"image" json:"image"`
	// Hostname maps to ContainerSpec.Hostname and supports swarm's templates
	// verbatim (e.g. "{{.Node.Hostname}}" for per-node hostnames on global
	// services). Must stay in the schema: a full-spec replace would otherwise
	// silently drop the template from stack-deployed services.
	Hostname        string        `yaml:"hostname,omitempty" json:"hostname,omitempty"`
	Mode            string        `yaml:"mode,omitempty" json:"mode,omitempty"`                       // replicated | global
	Replicas        *uint64       `yaml:"replicas,omitempty" json:"replicas,omitempty"`               // replicated only
	ImagePullPolicy string        `yaml:"imagePullPolicy,omitempty" json:"imagePullPolicy,omitempty"` // always | missing | never
	RegistryAuth    *RegistryAuth `yaml:"registryAuth,omitempty" json:"registryAuth,omitempty"`
	// Networks attaches the service to overlay networks. A plain string is the
	// shorthand for {network} (no aliases); the mapping form carries the
	// per-network aliases stack deploys rely on:
	//
	//	networks: [opsguard_default]
	//	networks: [{ network: opsguard_default, aliases: [worker] }]
	//
	// Aliases must round-trip: a full-spec replace silently dropping them
	// breaks overlay DNS consumers (seen on the azbx/nxyj worker services).
	Networks []NetworkAttachment `yaml:"networks,omitempty" json:"networks,omitempty"`
	Ports    []PortConfig        `yaml:"ports,omitempty" json:"ports,omitempty"`
	Env      []string            `yaml:"env,omitempty" json:"env,omitempty"`
	Command  []string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args     []string            `yaml:"args,omitempty" json:"args,omitempty"`
	Workdir  string              `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	User     string              `yaml:"user,omitempty" json:"user,omitempty"`
	// Hosts maps to ContainerSpec.Hosts (Engine API v1.30+): extra /etc/hosts
	// entries, K8s hostAliases equivalent. Format matches docker CLI
	// --add-host: "openplatform.nxnzt.cn:172.31.121.45".
	Hosts []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	// DNS maps to ContainerSpec.DNSConfig (Engine API v1.44+): pod-level
	// dnsConfig equivalent. When unset the container follows the daemon's
	// embedded DNS / host resolv.conf chain — see Validate + docs for the
	// "empty host resolv.conf falls back to 8.8.8.8" trap.
	DNS *DNSConfig `yaml:"dns,omitempty" json:"dns,omitempty"`
	// StopGracePeriod maps to ContainerSpec.StopGracePeriod: how long the
	// engine waits between SIGTERM/SIGSTOP before killing the task
	// (terminationGracePeriodSeconds equivalent; default 10s is not always
	// enough for Spring shutdown). "0s" disables the grace period.
	StopGracePeriod string `yaml:"stopGracePeriod,omitempty" json:"stopGracePeriod,omitempty"`
	// StopSignal overrides the task-terminating signal (default SIGTERM).
	StopSignal string        `yaml:"stopSignal,omitempty" json:"stopSignal,omitempty"`
	Mounts     []MountConfig `yaml:"mounts,omitempty" json:"mounts,omitempty"`
	// ReadOnly maps to ContainerSpec.ReadOnly: read-only root filesystem
	// (readOnlyRootFilesystem equivalent).
	ReadOnly bool `yaml:"readOnly,omitempty" json:"readOnly,omitempty"`
	// Capabilities maps to ContainerSpec.Privileges.Capabilities (Engine API
	// v1.45+): securityContext.capabilities equivalent (add/drop lists).
	Capabilities *Capabilities     `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	Secrets      []SecretBinding   `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Configs      []SecretBinding   `yaml:"configs,omitempty" json:"configs,omitempty"`
	Labels       map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Resources    *Resources        `yaml:"resources,omitempty" json:"resources,omitempty"`
	Healthcheck  *Healthcheck      `yaml:"healthcheck,omitempty" json:"healthcheck,omitempty"`
	Placement    *Placement        `yaml:"placement,omitempty" json:"placement,omitempty"`
	Update       *UpdateConfig     `yaml:"update,omitempty" json:"update,omitempty"`
	Rollback     *UpdateConfig     `yaml:"rollback,omitempty" json:"rollback,omitempty"`
	Restart      *RestartPolicy    `yaml:"restart,omitempty" json:"restart,omitempty"`
	LogDriver    *LogDriver        `yaml:"logDriver,omitempty" json:"logDriver,omitempty"`
	// SecurityOpt maps to ContainerSpec.Privileges.SecurityOpt (Docker API
	// v1.40+). Needed for Rust services like r-nacos that require
	// "seccomp=unconfined" — docker service create does not expose --security-opt,
	// but the Engine API accepts it under Privileges.
	SecurityOpt []string `yaml:"securityOpt,omitempty" json:"securityOpt,omitempty"`
	// PidMode maps to ContainerSpec.PidMode (Docker API v1.46+, Docker 26.0+).
	// "host" lets a service see host processes (e.g. worker pid=host). On older
	// daemons the field is ignored silently.
	PidMode string `yaml:"pidMode,omitempty"   json:"pidMode,omitempty"` // "" | "host"
}

// RegistryAuth references credentials for pulling from a private registry.
type RegistryAuth struct {
	SecretRef string `yaml:"secretRef,omitempty" json:"secretRef,omitempty"` // swarm secret name holding ~/.docker/config.json
	Inline    string `yaml:"inline,omitempty" json:"inline,omitempty"`       // base64 of ~/.docker/config.json (convenience, not for prod)
}

// DNSConfig maps to ContainerSpec.DNSConfig (Engine API v1.44+), the K8s
// pod-level dnsConfig equivalent.
//
// ⚠ Deployment trap (2026-09 portal migration incident): when the daemon has
// no host DNS configured, the embedded DNS falls back to 8.8.8.8/8.8.4.4 —
// unreachable from an air-gapped intranet. If a service relies on the host
// resolv.conf convention, the deployment precheck warns when a target node's
// resolv.conf carries no nameserver (see orchestrator postDeploy/precheck).
type DNSConfig struct {
	Nameservers []string `yaml:"nameservers,omitempty" json:"nameservers,omitempty"` // e.g. ["59.255.61.160"]
	Search      []string `yaml:"search,omitempty" json:"search,omitempty"`           // search domains
	Options     []string `yaml:"options,omitempty" json:"options,omitempty"`         // e.g. ["ndots:2"]
}

// (Empty means "not configured"; a DNSConfig with all-empty lists is treated
// as unset by the translator.)

// Capabilities maps to ContainerSpec.Privileges.Capabilities (Engine API
// v1.45+), the securityContext.capabilities equivalent.
type Capabilities struct {
	Add  []string `yaml:"add,omitempty" json:"add,omitempty"`   // e.g. ["NET_ADMIN"]
	Drop []string `yaml:"drop,omitempty" json:"drop,omitempty"` // e.g. ["ALL"]
}

// SecretBinding references a swarm secret/config. A plain string is accepted
// as shorthand for {name}: the file lands at /run/secrets/<name> (mode 0444).
// The mapping form refines the target (K8s ConfigMap/Secret items equivalent):
//
//	secrets: [registry-auth]
//	secrets: [{ name: tls-cert, target: certs/cert.pem, uid: "0", gid: "0", mode: 0o400 }]
type SecretBinding struct {
	// Name is the swarm secret/config name (required).
	Name string `yaml:"name" json:"name"`
	// Target is the file name relative to /run/secrets (defaults to Name).
	Target string `yaml:"target,omitempty" json:"target,omitempty"`
	// UID/GID of the file (defaults: "0"/"0" engine-side).
	UID string `yaml:"uid,omitempty" json:"uid,omitempty"`
	GID string `yaml:"gid,omitempty" json:"gid,omitempty"`
	// Mode is the file permission bits (e.g. 0o400 = 256; 0 = engine default 0444).
	Mode uint32 `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// plain reports whether the binding carries only the name (the string-shorthand
// form). Reverse-translate emits the shorthand for plain bindings so adopted
// configs stay minimal.
func (b SecretBinding) plain() bool {
	return b.Target == "" && b.UID == "" && b.GID == "" && b.Mode == 0
}

// PortConfig maps to swarm.EndpointSpec.Ports.
type PortConfig struct {
	Published uint32 `yaml:"published,omitempty" json:"published,omitempty"`
	Target    uint32 `yaml:"target" json:"target"`
	Protocol  string `yaml:"protocol,omitempty" json:"protocol,omitempty"` // tcp | udp | sctp
	Mode      string `yaml:"mode,omitempty" json:"mode,omitempty"`         // ingress | host
}

// MountConfig maps to mount.Mount.
type MountConfig struct {
	Type     string `yaml:"type" json:"type"` // volume | bind | tmpfs
	Source   string `yaml:"source,omitempty" json:"source,omitempty"`
	Target   string `yaml:"target" json:"target"`
	ReadOnly bool   `yaml:"readonly,omitempty" json:"readonly,omitempty"`
}

// Resources maps to swarm.ResourceRequirements.
type Resources struct {
	Limits       *ResourceQuantities `yaml:"limits,omitempty" json:"limits,omitempty"`
	Reservations *ResourceQuantities `yaml:"reservations,omitempty" json:"reservations,omitempty"`
}

// ResourceQuantities holds CPU/memory limits or reservations.
type ResourceQuantities struct {
	CPU    string `yaml:"cpu,omitempty" json:"cpu,omitempty"`       // "1.0" or "500m"
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty"` // "512Mi"
}

// Healthcheck maps to container.HealthConfig.
type Healthcheck struct {
	Test        []string `yaml:"test,omitempty" json:"test,omitempty"` // e.g. ["CMD-SHELL","curl -f ..."]
	Interval    string   `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout     string   `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Retries     int      `yaml:"retries,omitempty" json:"retries,omitempty"`
	StartPeriod string   `yaml:"startPeriod,omitempty" json:"startPeriod,omitempty"`
}

// NetworkAttachment references an overlay network; see Service.Networks for
// the two accepted config shapes.
type NetworkAttachment struct {
	// Network is the network name or ID (required).
	Network string `yaml:"network" json:"network"`
	// Aliases are extra DNS names the service's tasks answer to on this
	// network (swarm NetworkAttachmentConfig.Aliases).
	Aliases []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
}

// plain reports whether the attachment is the string-shorthand form.
func (n NetworkAttachment) plain() bool { return len(n.Aliases) == 0 }

// Placement maps to swarm.Placement.
type Placement struct {
	Constraints []string     `yaml:"constraints,omitempty" json:"constraints,omitempty"`
	Preferences []Preference `yaml:"preferences,omitempty" json:"preferences,omitempty"`
	// Platforms constrains the image platform (swarm Placement.Platforms).
	// Present in engine-stored specs of stack-deployed services; must
	// round-trip or every console save would look like a change.
	Platforms []Platform `yaml:"platforms,omitempty" json:"platforms,omitempty"`
}

// Platform is one image-platform constraint.
type Platform struct {
	Architecture string `yaml:"architecture,omitempty" json:"architecture,omitempty"`
	OS           string `yaml:"os,omitempty" json:"os,omitempty"`
}

// Preference maps to swarm.PlacementPreference (spread only for now).
type Preference struct {
	Spread string `yaml:"spread,omitempty" json:"spread,omitempty"`
}

// UpdateConfig maps to swarm.UpdateConfig / RollbackConfig.
type UpdateConfig struct {
	Parallelism     uint64  `yaml:"parallelism,omitempty" json:"parallelism,omitempty"`
	Delay           string  `yaml:"delay,omitempty" json:"delay,omitempty"`
	FailureAction   string  `yaml:"failureAction,omitempty" json:"failureAction,omitempty"` // pause | continue | rollback
	Monitor         string  `yaml:"monitor,omitempty" json:"monitor,omitempty"`
	MaxFailureRatio float32 `yaml:"maxFailureRatio,omitempty" json:"maxFailureRatio,omitempty"`
	Order           string  `yaml:"order,omitempty" json:"order,omitempty"` // start-first | stop-first
}

// RestartPolicy maps to swarm.RestartPolicy.
type RestartPolicy struct {
	Condition   string `yaml:"condition,omitempty" json:"condition,omitempty"` // any | on-failure | none
	Delay       string `yaml:"delay,omitempty" json:"delay,omitempty"`
	MaxAttempts uint64 `yaml:"maxAttempts,omitempty" json:"maxAttempts,omitempty"`
	Window      string `yaml:"window,omitempty" json:"window,omitempty"`
}

// LogDriver maps to swarm.Driver (TaskTemplate.LogDriver).
type LogDriver struct {
	Name    string            `yaml:"name,omitempty" json:"name,omitempty"`
	Options map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

// ---- Monitoring block (module ②) ----

// Monitoring drives the monitor subsystem.
type Monitoring struct {
	Enabled            bool                `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	PortChecks         []PortCheck         `yaml:"portChecks,omitempty" json:"portChecks,omitempty"`
	HTTPChecks         []HTTPCheck         `yaml:"httpChecks,omitempty" json:"httpChecks,omitempty"`
	LogChecks          []LogCheck          `yaml:"logChecks,omitempty" json:"logChecks,omitempty"`
	ResourceThresholds []ResourceThreshold `yaml:"resourceThresholds,omitempty" json:"resourceThresholds,omitempty"`
	// PostDeployChecks are one-shot egress smoke tests run after a deploy or
	// update converges (P1-8). Unlike healthchecks they NEVER kill tasks: a
	// failure only raises a post_deploy_failed event so intranet/DNS-class
	// outages (healthy task, broken outbound calls) surface at deploy time.
	PostDeployChecks []PostDeployCheck `yaml:"postDeployChecks,omitempty" json:"postDeployChecks,omitempty"`
}

// PostDeployCheck is a single post-deploy egress smoke check. It runs inside a
// one-shot container on a node running the service (sharing the service's
// networks and DNS view), so it reproduces the container's real egress path.
type PostDeployCheck struct {
	URL            string            `yaml:"url" json:"url"` // e.g. https://xc-web.nxnzt.cn:10443/health
	Method         string            `yaml:"method,omitempty" json:"method,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body           string            `yaml:"body,omitempty" json:"body,omitempty"`
	ExpectedStatus []int             `yaml:"expectedStatus,omitempty" json:"expectedStatus,omitempty"` // empty = any 2xx
	// Timeout bounds one check (default 10s).
	Timeout string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// Image overrides the one-shot container image (default: the service's own
	// image, which is already present on the node). Set a curl-capable image
	// (e.g. curlimages/curl) when the service image has no curl/wget.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// Command overrides the probe command (default: curl -kfsS -m <t> <url>,
	// with wget fallback handled by the runner). `{url}` is substituted.
	Command []string `yaml:"command,omitempty" json:"command,omitempty"`
}

// PortCheck is a TCP connectivity probe.
type PortCheck struct {
	Port     string `yaml:"port" json:"port"` // published port to probe
	Protocol string `yaml:"protocol,omitempty" json:"protocol,omitempty"`
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout  string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Retries  int    `yaml:"retries,omitempty" json:"retries,omitempty"`
}

// HTTPCheck is an HTTP liveness/readiness probe.
type HTTPCheck struct {
	URL            string            `yaml:"url" json:"url"`
	Method         string            `yaml:"method,omitempty" json:"method,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	ExpectedStatus []int             `yaml:"expectedStatus,omitempty" json:"expectedStatus,omitempty"`
	ExpectedBody   string            `yaml:"expectedBody,omitempty" json:"expectedBody,omitempty"` // regex
	Interval       string            `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout        string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// LogCheck matches log lines against patterns.
type LogCheck struct {
	Pattern string   `yaml:"pattern" json:"pattern"` // Go regex
	Level   string   `yaml:"level,omitempty" json:"level,omitempty"`
	Ignore  []string `yaml:"ignore,omitempty" json:"ignore,omitempty"`
	Action  string   `yaml:"action,omitempty" json:"action,omitempty"` // alert | restart
}

// ResourceThreshold triggers when a resource metric crosses a percentage threshold.
type ResourceThreshold struct {
	Metric    string `yaml:"metric" json:"metric"`                     // cpu | memory
	Threshold int    `yaml:"threshold" json:"threshold"`               // percent 0-100
	Action    string `yaml:"action,omitempty" json:"action,omitempty"` // alert | restart
}
