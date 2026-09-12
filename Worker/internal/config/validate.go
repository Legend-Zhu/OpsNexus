package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Validate checks the config for semantic errors. ApplyDefaults should be
// called first. It returns a multi-line error describing all problems found.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	var problems []string

	// ---- Service ----
	s := c.Service
	if s.Name == "" {
		problems = append(problems, "service.name is required")
	} else if !svcNameRe.MatchString(s.Name) {
		problems = append(problems, fmt.Sprintf("service.name %q must match [a-z0-9][a-z0-9_.-]{0,62}", s.Name))
	}
	if s.Image == "" {
		problems = append(problems, "service.image is required")
	}
	switch s.Mode {
	case "replicated", "global":
	default:
		problems = append(problems, fmt.Sprintf("service.mode %q must be replicated|global", s.Mode))
	}
	if s.Mode == "replicated" && s.Replicas != nil && *s.Replicas == 0 {
		// 0 is the "stop" sentinel; allowed only via explicit scale, but reject in deploy config.
		problems = append(problems, "service.replicas must be > 0 (use scale_service to stop)")
	}
	switch s.ImagePullPolicy {
	case "", "always", "missing", "never":
	default:
		problems = append(problems, fmt.Sprintf("service.imagePullPolicy %q must be always|missing|never", s.ImagePullPolicy))
	}
	if s.RegistryAuth != nil && s.RegistryAuth.SecretRef == "" && s.RegistryAuth.Inline == "" {
		problems = append(problems, "service.registryAuth requires secretRef or inline")
	}
	for i, p := range s.Ports {
		if p.Target == 0 {
			problems = append(problems, fmt.Sprintf("service.ports[%d].target is required", i))
		}
		switch p.Protocol {
		case "", "tcp", "udp", "sctp":
		default:
			problems = append(problems, fmt.Sprintf("service.ports[%d].protocol %q invalid", i, p.Protocol))
		}
		switch p.Mode {
		case "", "ingress", "host":
		default:
			problems = append(problems, fmt.Sprintf("service.ports[%d].mode %q invalid", i, p.Mode))
		}
	}
	for i, m := range s.Mounts {
		if m.Type == "" {
			problems = append(problems, fmt.Sprintf("service.mounts[%d].type is required", i))
		}
		if m.Target == "" {
			problems = append(problems, fmt.Sprintf("service.mounts[%d].target is required", i))
		}
	}
	if s.Healthcheck != nil && len(s.Healthcheck.Test) == 0 {
		problems = append(problems, "service.healthcheck.test is required when healthcheck is set")
	}
	if s.Healthcheck != nil {
		if _, err := parseDurationField(s.Healthcheck.Interval); err != nil {
			problems = append(problems, "service.healthcheck.interval: "+err.Error())
		}
		if _, err := parseDurationField(s.Healthcheck.Timeout); err != nil {
			problems = append(problems, "service.healthcheck.timeout: "+err.Error())
		}
		if _, err := parseDurationField(s.Healthcheck.StartPeriod); err != nil {
			problems = append(problems, "service.healthcheck.startPeriod: "+err.Error())
		}
	}
	for i, n := range s.Networks {
		if n.Network == "" {
			problems = append(problems, fmt.Sprintf("service.networks[%d].network is required", i))
		}
	}
	for i, h := range s.Hosts {
		if !hostEntryRe.MatchString(h) && !engineHostEntryRe.MatchString(h) {
			problems = append(problems, fmt.Sprintf("service.hosts[%d] %q must be \"hostname:IP\" (docker --add-host format) or \"IP hostname\" (engine /etc/hosts line form)", i, h))
		}
	}
	if s.DNS != nil {
		if len(s.DNS.Nameservers) == 0 && len(s.DNS.Search) == 0 && len(s.DNS.Options) == 0 {
			problems = append(problems, "service.dns is set but empty; omit it or provide nameservers/search/options")
		}
		for i, ns := range s.DNS.Nameservers {
			if net.ParseIP(strings.TrimSpace(ns)) == nil {
				problems = append(problems, fmt.Sprintf("service.dns.nameservers[%d] %q is not an IP address", i, ns))
			}
		}
	}
	if s.StopGracePeriod != "" {
		if _, err := parseDurationField(s.StopGracePeriod); err != nil {
			problems = append(problems, "service.stopGracePeriod: "+err.Error())
		}
	}
	for i, b := range s.Secrets {
		if b.Name == "" {
			problems = append(problems, fmt.Sprintf("service.secrets[%d].name is required", i))
		}
		problems = append(problems, validateBindingTarget("service.secrets", i, b)...)
	}
	for i, b := range s.Configs {
		if b.Name == "" {
			problems = append(problems, fmt.Sprintf("service.configs[%d].name is required", i))
		}
		problems = append(problems, validateBindingTarget("service.configs", i, b)...)
	}
	if s.Update != nil {
		problems = append(problems, validateUpdate("service.update", *s.Update)...)
	}
	if s.Rollback != nil {
		problems = append(problems, validateUpdate("service.rollback", *s.Rollback)...)
	}
	if s.Restart != nil {
		switch s.Restart.Condition {
		case "", "any", "on-failure", "none":
		default:
			problems = append(problems, fmt.Sprintf("service.restart.condition %q invalid", s.Restart.Condition))
		}
		for _, f := range []struct{ name, val string }{
			{"delay", s.Restart.Delay}, {"window", s.Restart.Window},
		} {
			if _, err := parseDurationField(f.val); err != nil {
				problems = append(problems, fmt.Sprintf("service.restart.%s: %s", f.name, err.Error()))
			}
		}
	}
	if s.Resources != nil {
		if s.Resources.Limits != nil {
			problems = append(problems, validateQty("service.resources.limits", *s.Resources.Limits)...)
		}
		if s.Resources.Reservations != nil {
			problems = append(problems, validateQty("service.resources.reservations", *s.Resources.Reservations)...)
		}
	}

	// ---- Monitoring ----
	m := c.Monitoring
	for i, pc := range m.PortChecks {
		if pc.Port == "" {
			problems = append(problems, fmt.Sprintf("monitoring.portChecks[%d].port is required", i))
		}
		if _, err := parseDurationField(pc.Interval); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.portChecks[%d].interval: %s", i, err.Error()))
		}
		if _, err := parseDurationField(pc.Timeout); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.portChecks[%d].timeout: %s", i, err.Error()))
		}
	}
	for i, hc := range m.HTTPChecks {
		if hc.URL == "" {
			problems = append(problems, fmt.Sprintf("monitoring.httpChecks[%d].url is required", i))
		} else if _, err := url.Parse(hc.URL); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.httpChecks[%d].url: %s", i, err.Error()))
		}
		if hc.ExpectedBody != "" {
			if _, err := regexp.Compile(hc.ExpectedBody); err != nil {
				problems = append(problems, fmt.Sprintf("monitoring.httpChecks[%d].expectedBody: %s", i, err.Error()))
			}
		}
		if _, err := parseDurationField(hc.Interval); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.httpChecks[%d].interval: %s", i, err.Error()))
		}
		if _, err := parseDurationField(hc.Timeout); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.httpChecks[%d].timeout: %s", i, err.Error()))
		}
	}
	for i, lc := range m.LogChecks {
		if lc.Pattern == "" {
			problems = append(problems, fmt.Sprintf("monitoring.logChecks[%d].pattern is required", i))
		} else if _, err := regexp.Compile(lc.Pattern); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.logChecks[%d].pattern: %s", i, err.Error()))
		}
		for j, ig := range lc.Ignore {
			if _, err := regexp.Compile(ig); err != nil {
				problems = append(problems, fmt.Sprintf("monitoring.logChecks[%d].ignore[%d]: %s", i, j, err.Error()))
			}
		}
		switch lc.Action {
		case "", "alert", "restart":
		default:
			problems = append(problems, fmt.Sprintf("monitoring.logChecks[%d].action %q invalid", i, lc.Action))
		}
	}
	for i, rt := range m.ResourceThresholds {
		switch rt.Metric {
		case "cpu", "memory":
		default:
			problems = append(problems, fmt.Sprintf("monitoring.resourceThresholds[%d].metric %q must be cpu|memory", i, rt.Metric))
		}
		if rt.Threshold < 0 || rt.Threshold > 100 {
			problems = append(problems, fmt.Sprintf("monitoring.resourceThresholds[%d].threshold %d must be 0-100", i, rt.Threshold))
		}
		switch rt.Action {
		case "", "alert", "restart":
		default:
			problems = append(problems, fmt.Sprintf("monitoring.resourceThresholds[%d].action %q invalid", i, rt.Action))
		}
	}
	for i, pdc := range m.PostDeployChecks {
		if pdc.URL == "" {
			problems = append(problems, fmt.Sprintf("monitoring.postDeployChecks[%d].url is required", i))
		} else if _, err := url.Parse(pdc.URL); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.postDeployChecks[%d].url: %s", i, err.Error()))
		}
		if _, err := parseDurationField(pdc.Timeout); err != nil {
			problems = append(problems, fmt.Sprintf("monitoring.postDeployChecks[%d].timeout: %s", i, err.Error()))
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return errors.New("config validation failed:\n  - " + strings.Join(problems, "\n  - "))
}

func validateUpdate(prefix string, u UpdateConfig) []string {
	var p []string
	switch u.FailureAction {
	case "", "pause", "continue", "rollback":
	default:
		p = append(p, fmt.Sprintf("%s.failureAction %q invalid", prefix, u.FailureAction))
	}
	switch u.Order {
	case "", "start-first", "stop-first":
	default:
		p = append(p, fmt.Sprintf("%s.order %q invalid (want start-first or stop-first)", prefix, u.Order))
	}
	for _, f := range []struct{ name, val string }{
		{"delay", u.Delay}, {"monitor", u.Monitor},
	} {
		if _, err := parseDurationField(f.val); err != nil {
			p = append(p, fmt.Sprintf("%s.%s: %s", prefix, f.name, err.Error()))
		}
	}
	return p
}

func validateQty(prefix string, q ResourceQuantities) []string {
	var p []string
	if q.CPU != "" {
		if _, err := ParseCPU(q.CPU); err != nil {
			p = append(p, fmt.Sprintf("%s.cpu: %s", prefix, err.Error()))
		}
	}
	if q.Memory != "" {
		if _, err := ParseMemory(q.Memory); err != nil {
			p = append(p, fmt.Sprintf("%s.memory: %s", prefix, err.Error()))
		}
	}
	return p
}

// validateBindingTarget checks a secret/config binding's target file name
// (the Engine API wants a bare file NAME relative to /run/secrets).
func validateBindingTarget(prefix string, i int, b SecretBinding) []string {
	if b.Target == "" {
		return nil
	}
	if strings.ContainsAny(b.Target, "/\\") || b.Target == "." || b.Target == ".." {
		return []string{fmt.Sprintf("%s[%d].target %q must be a file name (no path separators)", prefix, i, b.Target)}
	}
	return nil
}

// parseDurationField parses a duration string, treating "" as zero (no error).
func parseDurationField(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}

var svcNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// hostEntryRe matches the docker --add-host format "hostname:IP" (IPv4/IPv6).
var hostEntryRe = regexp.MustCompile(`^[^\s:]+:(?:\d{1,3}(?:\.\d{1,3}){3}|[0-9a-fA-F:]+)$`)

// engineHostEntryRe matches the engine's stored /etc/hosts line form
// "IP hostname": `docker service update --host-add hostname:IP` persists the
// entry converted to this shape, so specs adopted from a live cluster (and
// configs reverse-translated from them) carry it verbatim.
var engineHostEntryRe = regexp.MustCompile(`^(?:\d{1,3}(?:\.\d{1,3}){3}|[0-9a-fA-F:]+)\s+[^\s]+$`)
