package orchestrator

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

// ReverseTranslate converts a live docker service back into a Config, the
// inverse of Translate. It is the correctness anchor for two flows:
//
//   - Edit prefill: the management page prefills from the LIVE spec (via
//     ServiceDetail.config_yaml) instead of a possibly stale server-side text
//     snapshot — editing opsguard_worker with a snapshot left over from an
//     older version once rolled a wrong image + wrong command onto every task
//     and took the management plane down.
//   - No-op detection: Update compares Translate(ReverseTranslate(live))
//     against the incoming spec; a save without changes becomes a no-op.
//
// The result is passed through ApplyDefaults so it normalizes exactly like a
// page-submitted config does. Reverse is faithful for every field the schema
// models; fields outside the schema (custom secret targets, registry auth…)
// are not represented and would be lost by a subsequent full-spec replace —
// acceptable because the no-op path never writes.

// ReverseTranslate maps svc.Spec back into a Config (defaults applied).
func ReverseTranslate(svc docker.Service) (*config.Config, error) {
	return reverseTranslate(svc, nil)
}

// ReverseTranslateResolved is ReverseTranslate with swarm network IDs resolved
// back to names: the engine stores NetworkAttachmentConfig.Target as a network
// ID while configs (and the translator) speak names — without resolution every
// prefill/adopt/diff would show phantom network drift on stack-deployed
// services (azbx/nxyj worker services carry aliases on overlay networks).
// Resolution is best-effort: a target the network list does not cover (the
// predefined host network of a host-network service is the known case) is
// looked up with a network inspect; on failure the raw ID is kept.
func ReverseTranslateResolved(ctx context.Context, cli docker.Client, svc docker.Service) (*config.Config, error) {
	idToName := map[string]string{}
	if nets, err := cli.ListNetworks(ctx); err == nil {
		for _, n := range nets {
			idToName[n.ID] = n.Name
		}
	}
	// One lookup per distinct unresolved target: the same network is attached
	// once per service, but a failed list would otherwise re-inspect every one.
	inspected := map[string]bool{}
	for _, n := range specNetworks(svc.Spec) {
		if n.Target == "" || idToName[n.Target] != "" || inspected[n.Target] {
			continue
		}
		inspected[n.Target] = true
		if nw, err := cli.InspectNetwork(ctx, n.Target); err == nil && nw.Name != "" {
			idToName[n.Target] = nw.Name
		}
	}
	return reverseTranslate(svc, idToName)
}

// specNetworks returns the service's network attachments from their
// engine-canonical place in TaskTemplate; the ServiceSpec-level field is a
// deprecated alias some old writers may still use — read both.
func specNetworks(spec docker.ServiceSpec) []docker.NetworkAttachmentConfig {
	if len(spec.TaskTemplate.Networks) > 0 {
		return spec.TaskTemplate.Networks
	}
	return spec.Networks
}

func reverseTranslate(svc docker.Service, netNames map[string]string) (*config.Config, error) {
	spec := svc.Spec
	cs := spec.TaskTemplate.ContainerSpec
	if cs.Image == "" {
		return nil, fmt.Errorf("service %q has no image", svc.Spec.Name)
	}
	s := config.Service{
		Name:     spec.Name,
		Image:    stripImageDigest(cs.Image),
		Hostname: cs.Hostname,
		Env:      cs.Env,
		Command:  cs.Command,
		Args:     cs.Args,
		Workdir:  cs.Dir,
		User:     cs.User,
		Labels:   spec.Labels,
		Hosts:    cs.Hosts,
		ReadOnly: cs.ReadOnly,
	}
	// An engine-stored spec can carry an empty-but-present DNSConfig wrapper
	// (stack deploys); treat it as unset so the reverse config omits `dns`
	// (a `dns: {}` block would fail Validate's empty-dns check on save).
	if dc := cs.DNSConfig; dc != nil && (len(dc.Nameservers) > 0 || len(dc.Search) > 0 || len(dc.Options) > 0) {
		s.DNS = &config.DNSConfig{
			Nameservers: dc.Nameservers,
			Search:      dc.Search,
			Options:     dc.Options,
		}
	}
	if cs.StopGracePeriod != nil {
		// 0 is meaningful here ("no grace period", unlike other duration fields
		// where 0 = unset), so it must survive the round-trip explicitly. The
		// engine's 10s default is dropped: configs relying on the default must
		// compare equal to engine-stored specs that pinned 10s (azbx/nxyj/portal
		// worker specs all carry it).
		switch *cs.StopGracePeriod {
		case 0:
			s.StopGracePeriod = "0s"
		case int64(10 * time.Second):
			s.StopGracePeriod = ""
		default:
			s.StopGracePeriod = formatDurationNS(*cs.StopGracePeriod)
		}
	}
	s.StopSignal = cs.StopSignal

	for _, m := range cs.Mounts {
		s.Mounts = append(s.Mounts, config.MountConfig{
			Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly,
		})
	}
	if hc := cs.Healthcheck; hc != nil {
		h := &config.Healthcheck{Test: hc.Test, Retries: hc.Retries}
		h.Interval = formatDurationNS(hc.Interval)
		h.Timeout = formatDurationNS(hc.Timeout)
		h.StartPeriod = formatDurationNS(hc.StartPeriod)
		s.Healthcheck = h
	}
	for _, sec := range cs.Secrets {
		if sec == nil {
			continue
		}
		b := config.SecretBinding{Name: sec.SecretName}
		if f := sec.File; f != nil {
			b.Target = f.Name
			b.UID, b.GID, b.Mode = f.UID, f.GID, f.Mode
			if b.Target == sec.SecretName {
				b.Target = ""
			}
			if b.UID == "0" && b.GID == "0" {
				b.UID, b.GID = "", ""
			}
			if b.Mode == 0o444 {
				b.Mode = 0
			}
		}
		s.Secrets = append(s.Secrets, b)
	}
	for _, cf := range cs.Configs {
		if cf == nil {
			continue
		}
		b := config.SecretBinding{Name: cf.ConfigName}
		if f := cf.File; f != nil {
			b.Target = f.Name
			b.UID, b.GID, b.Mode = f.UID, f.GID, f.Mode
			if b.Target == cf.ConfigName {
				b.Target = ""
			}
			if b.UID == "0" && b.GID == "0" {
				b.UID, b.GID = "", ""
			}
			if b.Mode == 0o444 {
				b.Mode = 0
			}
		}
		s.Configs = append(s.Configs, b)
	}
	if priv := cs.Privileges; priv != nil {
		s.SecurityOpt = priv.SecurityOpt
		if cap := priv.Capabilities; cap != nil {
			s.Capabilities = &config.Capabilities{Add: cap.Add, Drop: cap.Drop}
		}
	}
	s.PidMode = cs.PidMode

	if rr := spec.TaskTemplate.Resources; rr != nil {
		res := &config.Resources{}
		if rr.Limits != nil {
			res.Limits = &config.ResourceQuantities{
				CPU:    formatCPU(rr.Limits.NanoCPUs),
				Memory: formatMemory(rr.Limits.MemoryBytes),
			}
		}
		if rr.Reservations != nil {
			res.Reservations = &config.ResourceQuantities{
				CPU:    formatCPU(rr.Reservations.NanoCPUs),
				Memory: formatMemory(rr.Reservations.MemoryBytes),
			}
		}
		if res.Limits != nil || res.Reservations != nil {
			s.Resources = res
		}
	}
	if rp := spec.TaskTemplate.RestartPolicy; rp != nil {
		r := &config.RestartPolicy{Condition: rp.Condition, MaxAttempts: uint64(rp.MaxAttempts)}
		r.Delay = formatDurationNS(rp.Delay)
		r.Window = formatDurationNS(rp.Window)
		s.Restart = r
	}
	if pl := spec.TaskTemplate.Placement; pl != nil {
		p := &config.Placement{Constraints: pl.Constraints}
		for _, pref := range pl.Preferences {
			if pref.Spread != nil {
				p.Preferences = append(p.Preferences, config.Preference{Spread: pref.Spread.SpreadDescriptor})
			}
		}
		for _, pf := range pl.Platforms {
			p.Platforms = append(p.Platforms, config.Platform{Architecture: pf.Architecture, OS: pf.OS})
		}
		if len(p.Constraints) > 0 || len(p.Preferences) > 0 || len(p.Platforms) > 0 {
			s.Placement = p
		}
	}
	if ld := spec.TaskTemplate.LogDriver; ld != nil {
		s.LogDriver = &config.LogDriver{Name: ld.Name, Options: ld.Options}
	}

	switch {
	case spec.Mode.Global != nil:
		s.Mode = "global"
	case spec.Mode.Replicated != nil && spec.Mode.Replicated.Replicas != nil:
		reps := *spec.Mode.Replicated.Replicas
		s.Replicas = &reps
	}

	if uc := spec.UpdateConfig; uc != nil {
		s.Update = fromDockerUpdateConfig(uc)
	}
	if rc := spec.RollbackConfig; rc != nil {
		s.Rollback = fromDockerUpdateConfig(rc)
	}

	// Networks live in TaskTemplate (engine-canonical); the ServiceSpec-level
	// field is a deprecated alias some old writers may still use — read both.
	for _, n := range specNetworks(spec) {
		target := n.Target
		if name, ok := netNames[target]; ok && name != "" {
			target = name
		}
		s.Networks = append(s.Networks, config.NetworkAttachment{Network: target, Aliases: n.Aliases})
	}
	if spec.EndpointSpec != nil {
		for _, p := range spec.EndpointSpec.Ports {
			s.Ports = append(s.Ports, config.PortConfig{
				Published: p.PublishedPort,
				Target:    p.TargetPort,
				Protocol:  p.Protocol,
				Mode:      p.PublishMode,
			})
		}
	}

	cfg := &config.Config{Service: s}
	cfg.ApplyDefaults()
	return cfg, nil
}

// stripImageDigest removes the "@sha256:..." pin the engine stores after
// resolving an image reference ("repo:tag@sha256:X" → "repo:tag"): configs
// speak tags, and keeping the pin would turn every prefill/diff/no-op
// comparison into phantom drift. A digest-ONLY reference (no tag) is kept —
// the tag cannot be reconstructed.
func stripImageDigest(image string) string {
	if i := strings.Index(image, "@sha256:"); i > 0 && strings.Contains(image[:i], ":") {
		return image[:i]
	}
	return image
}

// fromDockerUpdateConfig mirrors toDockerUpdateConfig. Engine-side defaults
// (parallelism 1 / failureAction pause) are emitted explicitly so the result
// compares equal to a defaults-applied page config.
func fromDockerUpdateConfig(uc *docker.UpdateConfig) *config.UpdateConfig {
	u := &config.UpdateConfig{
		Parallelism:     uc.Parallelism,
		FailureAction:   uc.FailureAction,
		MaxFailureRatio: uc.MaxFailureRatio,
		Order:           uc.Order,
	}
	if u.Parallelism == 0 {
		u.Parallelism = 1
	}
	if u.FailureAction == "" {
		u.FailureAction = "pause"
	}
	u.Delay = formatDurationNS(uc.Delay)
	u.Monitor = formatDurationNS(uc.Monitor)
	return u
}

// formatDurationNS renders nanoseconds as a config duration string; zero
// stays "" (omitted in YAML, parsed back as 0).
func formatDurationNS(ns int64) string {
	if ns == 0 {
		return ""
	}
	return time.Duration(ns).String()
}

// formatCPU renders NanoCPUs back into a parseCPU-accepted string (millicores
// when exact, else decimal CPUs).
func formatCPU(nano int64) string {
	if nano == 0 {
		return ""
	}
	if nano%1e6 == 0 {
		return strconv.FormatInt(nano/1e6, 10) + "m"
	}
	return strconv.FormatFloat(float64(nano)/1e9, 'f', -1, 64)
}

// formatMemory renders bytes back into a parseMemory-accepted string
// (Gi/Mi/Ki when exact, else plain bytes). Gi takes precedence so a stored
// "1Gi" and the reverse of its spec render identically — the diff comparator
// (and the no-op guard) rely on byte-stable round-trips.
func formatMemory(bytes int64) string {
	if bytes == 0 {
		return ""
	}
	const kib = 1024
	const mib = 1024 * kib
	const gib = 1024 * mib
	switch {
	case bytes%gib == 0:
		return strconv.FormatInt(bytes/gib, 10) + "Gi"
	case bytes%mib == 0:
		return strconv.FormatInt(bytes/mib, 10) + "Mi"
	case bytes%kib == 0:
		return strconv.FormatInt(bytes/kib, 10) + "Ki"
	default:
		return strconv.FormatInt(bytes, 10)
	}
}
