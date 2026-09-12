// Package orchestrator maps a Worker Config into Docker Engine API request
// structs (docker.ServiceSpec) and (in later phases) drives service lifecycle.
// P0 ships the translator only.
package orchestrator

import (
	"fmt"
	"net"
	"strings"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// Translate converts a validated Config into a docker.ServiceSpec request body.
//
// Note on image pull policy: the Engine API has no per-service PullMode field
// exposed in a stable way; the lifecycle layer performs an explicit ImagePull
// when policy == "always" (see design doc §4.4). This corrects the §4.3 table.
func Translate(cfg *config.Config) (docker.ServiceSpec, error) {
	s := cfg.Service
	spec := docker.ServiceSpec{}
	spec.Name = s.Name
	if s.Labels != nil {
		spec.Labels = s.Labels
	}

	// ---- ContainerSpec ----
	cs := docker.ContainerSpec{
		Image:     s.Image,
		Hostname:  s.Hostname,
		Env:       s.Env,
		Command:   s.Command,
		Args:      s.Args,
		Dir:       s.Workdir,
		User:      s.User,
		Hosts:     engineHostEntries(s.Hosts),
		ReadOnly:  s.ReadOnly,
	}
	if s.DNS != nil && (len(s.DNS.Nameservers) > 0 || len(s.DNS.Search) > 0 || len(s.DNS.Options) > 0) {
		cs.DNSConfig = &docker.DNSConfig{
			Nameservers: s.DNS.Nameservers,
			Search:      s.DNS.Search,
			Options:     s.DNS.Options,
		}
	}
	if s.StopGracePeriod != "" {
		if d, err := time.ParseDuration(s.StopGracePeriod); err == nil {
			grace := d.Nanoseconds()
			cs.StopGracePeriod = &grace
		}
	}
	cs.StopSignal = s.StopSignal
	for _, m := range s.Mounts {
		cs.Mounts = append(cs.Mounts, docker.Mount{
			Type:     m.Type,
			Source:   m.Source,
			Target:   m.Target,
			ReadOnly: m.ReadOnly,
		})
	}
	if s.Healthcheck != nil {
		hc := &docker.HealthConfig{
			Test:    s.Healthcheck.Test,
			Retries: s.Healthcheck.Retries,
		}
		if d, err := time.ParseDuration(s.Healthcheck.Interval); err == nil {
			hc.Interval = d.Nanoseconds()
		}
		if d, err := time.ParseDuration(s.Healthcheck.Timeout); err == nil {
			hc.Timeout = d.Nanoseconds()
		}
		if d, err := time.ParseDuration(s.Healthcheck.StartPeriod); err == nil {
			hc.StartPeriod = d.Nanoseconds()
		}
		cs.Healthcheck = hc
	}
	for _, sec := range s.Secrets {
		cs.Secrets = append(cs.Secrets, &docker.SecretReference{
			SecretName: sec.Name,
			File: &docker.SecretReferenceFileTarget{
				Name: secretTargetName(sec, sec.Name),
				UID:  defaultUID(sec.UID), GID: defaultUID(sec.GID), Mode: defaultFileMode(sec.Mode),
			},
		})
	}
	for _, cf := range s.Configs {
		cs.Configs = append(cs.Configs, &docker.ConfigReference{
			ConfigName: cf.Name,
			File: &docker.ConfigReferenceFileTarget{
				Name: secretTargetName(cf, cf.Name),
				UID:  defaultUID(cf.UID), GID: defaultUID(cf.GID), Mode: defaultFileMode(cf.Mode),
			},
		})
	}
	// ---- SecurityOpt / Capabilities / PidMode ----
	priv := &docker.Privileges{SecurityOpt: s.SecurityOpt}
	if s.Capabilities != nil && (len(s.Capabilities.Add) > 0 || len(s.Capabilities.Drop) > 0) {
		priv.Capabilities = &docker.Capabilities{Add: s.Capabilities.Add, Drop: s.Capabilities.Drop}
	}
	if priv.SecurityOpt != nil || priv.Capabilities != nil {
		cs.Privileges = priv
	}
	cs.PidMode = s.PidMode

	spec.TaskTemplate.ContainerSpec = cs

	// ---- Resources ----
	if s.Resources != nil {
		rr := &docker.ResourceRequirements{}
		if s.Resources.Limits != nil {
			r, err := toDockerResources(s.Resources.Limits)
			if err != nil {
				return docker.ServiceSpec{}, fmt.Errorf("resources.limits: %w", err)
			}
			rr.Limits = r
		}
		if s.Resources.Reservations != nil {
			r, err := toDockerResources(s.Resources.Reservations)
			if err != nil {
				return docker.ServiceSpec{}, fmt.Errorf("resources.reservations: %w", err)
			}
			rr.Reservations = r
		}
		spec.TaskTemplate.Resources = rr
	}

	// ---- Restart policy ----
	if s.Restart != nil {
		rp := &docker.RestartPolicy{Condition: s.Restart.Condition}
		if s.Restart.Delay != "" {
			if d, err := time.ParseDuration(s.Restart.Delay); err == nil {
				rp.Delay = d.Nanoseconds()
			}
		}
		if s.Restart.MaxAttempts > 0 {
			rp.MaxAttempts = int64(s.Restart.MaxAttempts)
		}
		if s.Restart.Window != "" {
			if d, err := time.ParseDuration(s.Restart.Window); err == nil {
				rp.Window = d.Nanoseconds()
			}
		}
		spec.TaskTemplate.RestartPolicy = rp
	}

	// ---- Placement ----
	if s.Placement != nil && (len(s.Placement.Constraints) > 0 || len(s.Placement.Preferences) > 0 || len(s.Placement.Platforms) > 0) {
		pl := &docker.Placement{Constraints: s.Placement.Constraints}
		for _, p := range s.Placement.Preferences {
			if p.Spread != "" {
				pl.Preferences = append(pl.Preferences, docker.PlacementPreference{
					Spread: &docker.SpreadOverTag{SpreadDescriptor: p.Spread},
				})
			}
		}
		for _, pf := range s.Placement.Platforms {
			pl.Platforms = append(pl.Platforms, docker.Platform{Architecture: pf.Architecture, OS: pf.OS})
		}
		spec.TaskTemplate.Placement = pl
	}

	// ---- Log driver ----
	if s.LogDriver != nil {
		spec.TaskTemplate.LogDriver = &docker.Driver{
			Name:    s.LogDriver.Name,
			Options: s.LogDriver.Options,
		}
	}

	// ---- Mode ----
	switch s.Mode {
	case "global":
		spec.Mode = docker.ServiceMode{Global: &docker.GlobalService{}}
	default: // replicated (ApplyDefaults guarantees Mode != "")
		reps := uint64(1)
		if s.Replicas != nil {
			reps = *s.Replicas
		}
		spec.Mode = docker.ServiceMode{Replicated: &docker.ReplicatedService{Replicas: &reps}}
	}

	// ---- Update / Rollback ----
	if s.Update != nil {
		spec.UpdateConfig = toDockerUpdateConfig(s.Update)
	}
	if s.Rollback != nil {
		spec.RollbackConfig = toDockerUpdateConfig(s.Rollback)
	}

	// ---- Networks ----
	// TaskTemplate.Networks is the only location engine 27.x honors (the
	// ServiceSpec-level field is deprecated since API 1.29 and ignored on
	// update — see docker/types.go TaskSpec.Networks).
	for _, n := range s.Networks {
		spec.TaskTemplate.Networks = append(spec.TaskTemplate.Networks, docker.NetworkAttachmentConfig{Target: n.Network, Aliases: n.Aliases})
	}

	// ---- Endpoint / Ports ----
	if len(s.Ports) > 0 {
		ep := &docker.EndpointSpec{}
		for _, p := range s.Ports {
			ep.Ports = append(ep.Ports, docker.PortConfig{
				PublishedPort: p.Published,
				TargetPort:    p.Target,
				Protocol:      p.Protocol,
				PublishMode:   p.Mode,
			})
		}
		spec.EndpointSpec = ep
	}

	return spec, nil
}

// toDockerResources converts CPU/memory quantity strings into docker.Resources
// (NanoCPUs / MemoryBytes). Empty strings are left as zero.
func toDockerResources(q *config.ResourceQuantities) (*docker.Resources, error) {
	r := &docker.Resources{}
	if q.CPU != "" {
		n, err := config.ParseCPU(q.CPU)
		if err != nil {
			return nil, err
		}
		r.NanoCPUs = n
	}
	if q.Memory != "" {
		n, err := config.ParseMemory(q.Memory)
		if err != nil {
			return nil, err
		}
		r.MemoryBytes = n
	}
	return r, nil
}

// secretTargetName resolves the in-container file name of a secret/config
// binding: the explicit Target, else the swarm object name. Path separators in
// Target are rejected in Validate (the Engine API wants a file NAME relative
// to /run/secrets).
func secretTargetName(b config.SecretBinding, def string) string {
	if b.Target == "" {
		return def
	}
	return b.Target
}

// defaultUID normalizes an empty uid/gid to the engine default ("0") so a
// translated spec compares byte-equal to the live one the engine persists
// (Update's no-op guard relies on DeepEqual).
func defaultUID(v string) string {
	if v == "" {
		return "0"
	}
	return v
}

// defaultFileMode normalizes 0 to the engine CLI default (0444) for the same
// byte-equality reason as defaultUID.
func defaultFileMode(m uint32) uint32 {
	if m == 0 {
		return 0o444
	}
	return m
}

// toDockerUpdateConfig maps config.UpdateConfig to docker.UpdateConfig. Invalid
// durations are silently dropped (config.Validate should have caught them).
// Engine-default fields (parallelism 1 / failureAction pause / order stop-first)
// are materialized explicitly: the engine always stores them, so leaving them
// empty on the config side makes Translate(config) differ from the reverse of
// the live spec and turns a save-without-changes into a spurious roll and a
// permanent phantom drift entry.
func toDockerUpdateConfig(u *config.UpdateConfig) *docker.UpdateConfig {
	sc := &docker.UpdateConfig{
		Parallelism:     u.Parallelism,
		FailureAction:   u.FailureAction,
		MaxFailureRatio: u.MaxFailureRatio,
		Order:           u.Order,
	}
	if sc.Parallelism == 0 {
		sc.Parallelism = 1
	}
	if sc.FailureAction == "" {
		sc.FailureAction = "pause"
	}
	if sc.Order == "" {
		sc.Order = "stop-first"
	}
	if d, err := time.ParseDuration(u.Delay); err == nil {
		sc.Delay = d.Nanoseconds()
	}
	if d, err := time.ParseDuration(u.Monitor); err == nil {
		sc.Monitor = d.Nanoseconds()
	}
	return sc
}

// engineHostEntries converts user-facing "hostname:IP" host entries into the
// engine's stored "IP hostname" line form — the shape `docker service update
// --host-add hostname:IP` persists, and the only form engine 27.x is known to
// honor at task start. Entries already in engine form (adopted live specs)
// pass through unchanged so a translated spec stays byte-equal to live.
func engineHostEntries(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, h := range in {
		if i := strings.LastIndex(h, ":"); i > 0 && !strings.ContainsAny(h[:i], " \t") {
			if ip := net.ParseIP(h[i+1:]); ip != nil {
				out = append(out, h[i+1:]+" "+h[:i])
				continue
			}
		}
		out = append(out, h)
	}
	return out
}
