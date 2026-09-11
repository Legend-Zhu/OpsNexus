// Command k8saudit is the P1-7 migration-fidelity audit tool: it parses a
// kubectl-exported Deployment YAML (multi-document supported) and prints a
// per-field three-state verdict — 已映射 / 需变通 / 不支持-警告 — against the
// OpsGuard config contract, per docs/K8s迁移保真审计清单.md.
//
// Usage:
//
//	go run ./cmd/k8saudit deployment.yaml [-json]
//
// Best-effort and read-only: no cluster access, no state changes. A "mapped"
// verdict does not replace human review of the 变通/不支持 rows.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// verdict 三态判定。
type verdict string

const (
	vMapped      verdict = "已映射"
	vWorkaround  verdict = "需变通"
	vUnsupported verdict = "不支持-警告"
)

type fieldVerdict struct {
	K8s     string  `json:"k8s"`
	Verdict verdict `json:"verdict"`
	Target  string  `json:"target,omitempty"`
	Note    string  `json:"note,omitempty"`
}

type auditResult struct {
	File        string         `json:"file"`
	Name        string         `json:"name,omitempty"`
	Namespace   string         `json:"namespace,omitempty"`
	Image       string         `json:"image,omitempty"`
	Replicas    *int32         `json:"replicas,omitempty"`
	Fields      []fieldVerdict `json:"fields"`
	Mapped      int            `json:"mapped"`
	Workarounds int            `json:"workarounds"`
	Unsupported int            `json:"unsupported"`
	HumanReview bool           `json:"human_review_required"`
}

func main() {
	jsonOut := flag.Bool("json", false, "output JSON instead of a table")
	flag.Parse()
	if flag.NArg() < 1 {
		fatal("usage: k8saudit <deployment.yaml> [-json]")
	}
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		fatal("read %s: %v", flag.Arg(0), err)
	}

	var results []*auditResult
	for _, doc := range strings.Split(string(data), "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var d deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			fatal("parse yaml: %v", err)
		}
		if d.Kind == "" { // 文档片段（缺 apiVersion/kind 的展开形式）跳过
			continue
		}
		if d.Kind != "Deployment" && d.Kind != "StatefulSet" {
			continue
		}
		results = append(results, audit(&d, flag.Arg(0)))
	}
	if len(results) == 0 {
		fatal("no Deployment/StatefulSet documents found in %s", flag.Arg(0))
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if len(results) == 1 {
			_ = enc.Encode(results[0])
			return
		}
		_ = enc.Encode(results)
		return
	}
	for _, r := range results {
		printTable(r)
	}
}

func printTable(r *auditResult) {
	replicas := "n/a"
	if r.Replicas != nil {
		replicas = fmt.Sprintf("%d", *r.Replicas)
	}
	fmt.Printf("═══ %s (%s/%s) image=%s replicas=%s ═══\n", r.File, r.Namespace, r.Name, r.Image, replicas)
	for _, f := range r.Fields {
		marker := "✓"
		switch f.Verdict {
		case vWorkaround:
			marker = "≈"
		case vUnsupported:
			marker = "✗"
		}
		line := fmt.Sprintf("%s %-4s %s", marker, f.Verdict, f.K8s)
		if f.Target != "" {
			line += " → " + f.Target
		}
		if f.Note != "" {
			line += "  [" + f.Note + "]"
		}
		fmt.Println(line)
	}
	fmt.Printf("─── 已映射 %d · 需变通 %d · 不支持-警告 %d", r.Mapped, r.Workarounds, r.Unsupported)
	if r.HumanReview {
		fmt.Printf("  ⚠ 迁移评审必审「需变通/不支持」各项\n")
	} else {
		fmt.Printf("  （全量映射，可直接按目标字段写配置）\n")
	}
}

// audit maps a parsed Deployment to per-field verdicts. Present-but-unmapped
// K8s fields outside the table are surfaced as a generic unsupported row so
// nothing silently disappears (the lesson of the dnsConfig incident).
func audit(d *deployment, file string) *auditResult {
	r := &auditResult{File: file, Name: d.Metadata.Name, Namespace: d.Metadata.Namespace}
	if d.Spec.Replicas != nil {
		r.Replicas = d.Spec.Replicas
	}
	pod := d.Spec.Template.Spec
	var c container
	if len(pod.Containers) > 0 {
		c = pod.Containers[0]
		r.Image = c.Image
	}

	add := func(k8s string, v verdict, target, note string) {
		f := fieldVerdict{K8s: k8s, Verdict: v, Target: target, Note: note}
		r.Fields = append(r.Fields, f)
		switch v {
		case vMapped:
			r.Mapped++
		case vWorkaround:
			r.Workarounds++
			r.HumanReview = true
		case vUnsupported:
			r.Unsupported++
			r.HumanReview = true
		}
	}

	// pod-level
	if len(pod.HostAliases) > 0 {
		add("pod.hostAliases", vMapped, "service.hosts", "本次事故字段：务必逐条写入")
	}
	if pod.DNSConfig != nil {
		add("pod.dnsConfig", vMapped, "service.dns", "本次事故字段：务必逐条写入")
	}
	switch pod.DNSPolicy {
	case "", "ClusterFirst":
		// 缺省行为近似，不单列
	case "None":
		add("pod.dnsPolicy: None", vWorkaround, "service.dns", "需完整给出 nameservers/search/options")
	default:
		add("pod.dnsPolicy: "+pod.DNSPolicy, vWorkaround, "service.dns/缺省", "确认解析语义")
	}
	if pod.TerminationGracePeriodSeconds != nil {
		add("pod.terminationGracePeriodSeconds", vMapped, "service.stopGracePeriod", "默认 10s，Java 服务建议显式配置")
	}
	if pod.SecurityContext != nil {
		sc := pod.SecurityContext
		if sc.RunAsUser != nil || sc.RunAsGroup != nil {
			add("pod.securityContext.runAsUser/runAsGroup", vMapped, "service.user", "uid:gid")
		}
		if sc.FSGroup != nil {
			add("pod.securityContext.fsGroup", vUnsupported, "", "无等价；评审卷权限")
		}
	}
	if pod.ServiceAccountName != "" {
		add("pod.serviceAccountName", vUnsupported, "", "改为显式凭据（secret/env）")
	}

	// container-level
	if c.WorkingDir != "" {
		add("container.workingDir", vMapped, "service.workdir", "")
	}
	if len(c.Command) > 0 {
		add("container.command", vMapped, "service.command", "")
	}
	if len(c.Args) > 0 {
		add("container.args", vMapped, "service.args", "")
	}
	if len(c.Env) > 0 || len(c.EnvFrom) > 0 {
		add("container.env/envFrom", vMapped, "service.env", "envFrom 需先展开")
	}
	if c.Resources.Limits != nil || c.Resources.Requests != nil {
		add("container.resources", vMapped, "service.resources.limits/reservations", "requests≈reservations（调度语义差异）")
	}
	if len(c.LivenessProbe) > 0 || len(c.ReadinessProbe) > 0 || len(c.StartupProbe) > 0 {
		add("container.liveness/readiness/startupProbe", vWorkaround, "service.healthcheck", "Swarm 单探针：取更严格者，startPeriod 承接 startupProbe")
	}
	if len(c.Lifecycle) > 0 {
		add("container.lifecycle(postStart/preStop)", vUnsupported, "", "无等价；preStop 优雅等待用 stopGracePeriod 近似")
	}
	if c.SecurityContext != nil {
		if c.SecurityContext.ReadOnlyRootFilesystem {
			add("container.securityContext.readOnlyRootFilesystem", vMapped, "service.readOnly", "")
		}
		if len(c.SecurityContext.Capabilities) > 0 {
			add("container.securityContext.capabilities", vMapped, "service.capabilities", "")
		}
		if c.SecurityContext.Privileged {
			add("container.securityContext.privileged", vWorkaround, "service.securityOpt", "无单一开关，逐项评估")
		}
	}
	if len(c.VolumeMounts) > 0 {
		add("container.volumeMounts", vWorkaround, "service.mounts/configs/secrets", "configMap/secret → configs/secrets；hostPath/pvc → bind/volume")
	}
	if len(pod.Volumes) > 0 {
		add("pod.volumes", vWorkaround, "service.mounts/configs/secrets", "config/secret 需先 docker config/secret create")
	}

	// workload-level
	if r.Replicas != nil {
		add("spec.replicas", vMapped, "service.replicas", "")
	}
	switch d.Spec.Strategy.Type {
	case "", "RollingUpdate":
		add("spec.strategy.rollingUpdate", vWorkaround, "service.update/rollback", "parallelism/order 近似 maxSurge/maxUnavailable")
	case "Recreate":
		add("spec.strategy: Recreate", vMapped, "update.order: stop-first", "")
	}

	// K8s 字段盘点兜底：部署语义外/本表未覆盖的一律显式警告，杜绝静默丢弃。
	for _, k := range pod.Unmatched {
		add("pod."+k, vUnsupported, "", "不在映射表内，人工确认是否部署语义")
	}
	for _, k := range d.Spec.Unmatched {
		add("spec."+k, vUnsupported, "", "不在映射表内，人工确认是否部署语义")
	}
	return r
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "k8saudit: "+format+"\n", a...)
	os.Exit(1)
}

// ---- kubectl YAML 的宽松解析结构（只取部署语义字段；Unmatched 收集其余键） ----

type deployment struct {
	APIVersion string     `yaml:"apiVersion"`
	Kind       string     `yaml:"kind"`
	Metadata   k8sMeta    `yaml:"metadata"`
	Spec       deploySpec `yaml:"spec"`
}

type k8sMeta struct {
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

type deploySpec struct {
	Replicas *int32 `yaml:"replicas"`
	Strategy struct {
		Type string `yaml:"type"`
	} `yaml:"strategy"`
	Template  podTemplate `yaml:"template"`
	Unmatched []string    `yaml:"-"`
}

func (s *deploySpec) UnmarshalYAML(node *yaml.Node) error {
	type plain deploySpec
	if err := node.Decode((*plain)(s)); err != nil {
		return err
	}
	s.Unmatched = unmatchedKeys(node, "replicas", "strategy", "template", "selector")
	return nil
}

type podTemplate struct {
	Spec podSpec `yaml:"spec"`
}

type podSpec struct {
	Containers                    []container     `yaml:"containers"`
	HostAliases                   []any           `yaml:"hostAliases"`
	DNSConfig                     *dnsConfigProbe `yaml:"dnsConfig"`
	DNSPolicy                     string          `yaml:"dnsPolicy"`
	TerminationGracePeriodSeconds *int64          `yaml:"terminationGracePeriodSeconds"`
	ServiceAccountName            string          `yaml:"serviceAccountName"`
	SecurityContext               *podSecurity    `yaml:"securityContext"`
	Volumes                       []any           `yaml:"volumes"`
	Unmatched                     []string        `yaml:"-"`
}

func (s *podSpec) UnmarshalYAML(node *yaml.Node) error {
	type plain podSpec
	if err := node.Decode((*plain)(s)); err != nil {
		return err
	}
	s.Unmatched = unmatchedKeys(node, "containers", "hostAliases", "dnsConfig", "dnsPolicy",
		"terminationGracePeriodSeconds", "serviceAccountName", "securityContext", "volumes",
		"restartPolicy", "hostname", "subdomain", "affinity", "topologySpreadConstraints",
		"imagePullSecrets", "priorityClassName", "tolerations", "nodeSelector")
	return nil
}

type dnsConfigProbe struct {
	Nameservers []string `yaml:"nameservers"`
	Search      []string `yaml:"search"`
	Options     []any    `yaml:"options"`
}

type podSecurity struct {
	RunAsUser  *int64 `yaml:"runAsUser"`
	RunAsGroup *int64 `yaml:"runAsGroup"`
	FSGroup    *int64 `yaml:"fsGroup"`
}

type container struct {
	Name            string         `yaml:"name"`
	Image           string         `yaml:"image"`
	Command         []string       `yaml:"command"`
	Args            []string       `yaml:"args"`
	WorkingDir      string         `yaml:"workingDir"`
	Env             []any          `yaml:"env"`
	EnvFrom         []any          `yaml:"envFrom"`
	Resources       resProbe       `yaml:"resources"`
	LivenessProbe   map[string]any `yaml:"livenessProbe"`
	ReadinessProbe  map[string]any `yaml:"readinessProbe"`
	StartupProbe    map[string]any `yaml:"startupProbe"`
	Lifecycle       map[string]any `yaml:"lifecycle"`
	SecurityContext *ctrSecurity   `yaml:"securityContext"`
	VolumeMounts    []any          `yaml:"volumeMounts"`
}

type resProbe struct {
	Limits   map[string]string `yaml:"limits"`
	Requests map[string]string `yaml:"requests"`
}

type ctrSecurity struct {
	Privileged             bool  `yaml:"privileged"`
	ReadOnlyRootFilesystem bool  `yaml:"readOnlyRootFilesystem"`
	Capabilities           []any `yaml:"capabilities"`
}

// unmatchedKeys lists the keys of a mapping node that are not in known (for
// the "everything else must be audited" fallback).
func unmatchedKeys(node *yaml.Node, known ...string) []string {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	set := map[string]bool{}
	for _, k := range known {
		set[k] = true
	}
	var out []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if !set[key] {
			out = append(out, key)
		}
	}
	return out
}
