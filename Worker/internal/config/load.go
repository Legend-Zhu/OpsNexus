package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Load reads, parses, defaults, and validates a config file (YAML or JSON,
// chosen by extension). Use LoadBytes with an explicit format for in-memory
// data.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return LoadBytes(path, data)
}

// LoadBytes parses raw config bytes. The name is only used to pick the format
// by extension (".json" → JSON, anything else → YAML).
//
// Parsing is STRICT: unknown fields are a hard error, not silently ignored.
// A typo'd or not-yet-supported field would otherwise look "configured" while
// the full-spec replace quietly drops it (defect 2 of the 2026-09 contract
// overhaul — the K8s→Swarm migration lost pod dnsConfig exactly this way).
func LoadBytes(name string, data []byte) (*Config, error) {
	var c Config
	explicit := false
	switch {
	case hasExt(name, ".json"):
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("parse json: %s", strictParseHint(err))
		}
		var probe monitoringProbe
		explicit = json.Unmarshal(data, &probe) == nil && probe.Monitoring != nil && probe.Monitoring.Enabled != nil
	default:
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("parse yaml: %s", strictParseHint(err))
		}
		var probe monitoringProbe
		explicit = yaml.Unmarshal(data, &probe) == nil && probe.Monitoring != nil && probe.Monitoring.Enabled != nil
	}
	c.monitoringExplicit = explicit
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := c.postLoad(); err != nil {
		return nil, err
	}
	return &c, nil
}

// monitoringProbe is LoadBytes' second, lenient pass: it only reads whether
// the document carries an explicit `monitoring.enabled` key (see
// Config.MonitoringMentioned). It cannot replace the strict pass — a struct
// this narrow would silently ignore every other field.
type monitoringProbe struct {
	Monitoring *struct {
		Enabled *bool `yaml:"enabled" json:"enabled"`
	} `yaml:"monitoring" json:"monitoring"`
}

// unknownFieldRe extracts "field X not found in type config.Y" details from
// yaml.v3 KnownFields TypeErrors.
var unknownFieldRe = regexp.MustCompile(`field (\w+) not found in type config\.(\w+)`)

// strictParseHint enriches a strict-parse error: for unknown fields it lists
// every offender plus the supported fields for the offending type — the error
// should point at the fix, not just fail (defect 2 closure).
func strictParseHint(err error) string {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err.Error()
	}
	seen := map[string]struct{}{}
	fields := []string{}
	for _, e := range te.Errors {
		for _, m := range unknownFieldRe.FindAllStringSubmatch(e, -1) {
			key := m[2] + "." + m[1]
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			fields = append(fields, key)
		}
	}
	if len(fields) == 0 {
		return te.Error()
	}
	sort.Strings(fields)
	var b strings.Builder
	fmt.Fprintf(&b, "unknown field(s): %s", strings.Join(fields, ", "))
	for _, t := range touchedTypes(fields) {
		if sup := SupportedFields[t]; len(sup) > 0 {
			fmt.Fprintf(&b, "\n  supported %s fields: %s", t, strings.Join(sup, ", "))
		}
	}
	b.WriteString("\n  (unknown fields are rejected: an unsupported field would be silently dropped at deploy time)")
	return b.String()
}

// touchedTypes returns the distinct config types named in "type.field" keys,
// ordered service first (the common case).
func touchedTypes(fields []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		parts := strings.SplitN(f, ".", 2)
		if len(parts) == 2 && !seen[parts[0]] {
			seen[parts[0]] = true
			out = append(out, parts[0])
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i] == "Service") != (out[j] == "Service") {
			return out[i] == "Service"
		}
		return out[i] < out[j]
	})
	return out
}

// SupportedFields is the contract surface, used by strict-parse errors to tell
// the operator what IS supported. Keep in sync with the struct tags above and
// docs/Worker-设计方案.md §4.2.
var SupportedFields = map[string][]string{
	"Service": {
		"name", "image", "hostname", "mode", "replicas", "imagePullPolicy", "registryAuth",
		"networks", "ports", "env", "command", "args", "workdir", "user",
		"hosts", "dns", "stopGracePeriod", "stopSignal",
		"mounts", "readOnly", "capabilities", "secrets", "configs", "labels",
		"resources", "healthcheck", "placement", "update", "rollback", "restart",
		"logDriver", "securityOpt", "pidMode",
	},
	"Monitoring": {
		"enabled", "portChecks", "httpChecks", "logChecks", "resourceThresholds", "postDeployChecks",
	},
	"PortConfig":        {"published", "target", "protocol", "mode"},
	"MountConfig":       {"type", "source", "target", "readonly"},
	"NetworkAttachment": {"network", "aliases"},
	"Healthcheck":       {"test", "interval", "timeout", "retries", "startPeriod"},
	"Resources":         {"limits", "reservations"},
	"Placement":         {"constraints", "preferences", "platforms"},
	"Platform":          {"architecture", "os"},
	"UpdateConfig":      {"parallelism", "delay", "failureAction", "monitor", "maxFailureRatio", "order"},
	"RestartPolicy":     {"condition", "delay", "maxAttempts", "window"},
	"LogDriver":         {"name", "options"},
	"DNSConfig":         {"nameservers", "search", "options"},
	"Capabilities":      {"add", "drop"},
	"PostDeployCheck": {
		"url", "method", "headers", "body", "expectedStatus", "timeout", "image", "command",
	},
	"PortCheck":         {"port", "protocol", "interval", "timeout", "retries"},
	"HTTPCheck":         {"url", "method", "headers", "expectedStatus", "expectedBody", "interval", "timeout"},
	"LogCheck":          {"pattern", "level", "ignore", "action"},
	"ResourceThreshold": {"metric", "threshold", "action"},
}

// postLoad performs cross-field normalization that isn't a default or a
// validation error. Currently: ensures global mode has no replicas pointer so
// the translator never emits one.
func (c *Config) postLoad() error {
	if c.Service.Mode == "global" {
		c.Service.Replicas = nil
	}
	return nil
}

func hasExt(name, ext string) bool {
	return len(name) >= len(ext) && name[len(name)-len(ext):] == ext
}

// ErrInvalid is returned when config fails validation. Use errors.Is to check.
var ErrInvalid = errors.New("invalid config")
