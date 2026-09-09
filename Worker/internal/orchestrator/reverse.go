package orchestrator

import (
	"fmt"
	"strconv"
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
	spec := svc.Spec
	cs := spec.TaskTemplate.ContainerSpec
	if cs.Image == "" {
		return nil, fmt.Errorf("service %q has no image", svc.Spec.Name)
	}
	s := config.Service{
		Name:     spec.Name,
		Image:    cs.Image,
		Hostname: cs.Hostname,
		Env:      cs.Env,
		Command:  cs.Command,
		Args:     cs.Args,
		Workdir:  cs.Dir,
		User:     cs.User,
		Labels:   spec.Labels,
	}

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
		if sec != nil {
			s.Secrets = append(s.Secrets, sec.SecretName)
		}
	}
	for _, cf := range cs.Configs {
		if cf != nil {
			s.Configs = append(s.Configs, cf.ConfigName)
		}
	}
	if priv := cs.Privileges; priv != nil {
		s.SecurityOpt = priv.SecurityOpt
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
		if len(p.Constraints) > 0 || len(p.Preferences) > 0 {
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

	for _, n := range spec.Networks {
		s.Networks = append(s.Networks, n.Target)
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
// (Mi/Ki when exact, else plain bytes).
func formatMemory(bytes int64) string {
	if bytes == 0 {
		return ""
	}
	const mib = 1024 * 1024
	switch {
	case bytes%mib == 0:
		return strconv.FormatInt(bytes/mib, 10) + "Mi"
	case bytes%1024 == 0:
		return strconv.FormatInt(bytes/1024, 10) + "Ki"
	default:
		return strconv.FormatInt(bytes, 10)
	}
}
