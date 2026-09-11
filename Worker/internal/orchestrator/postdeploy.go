// Post-deploy egress smoke checks (P1-8) and the DNS precheck from P0-2.
//
// The 2026-09 portal migration incident: third-path-auth-server kept its
// healthcheck green (curl on localhost:8080) for 11 hours while every outbound
// call failed — pod dnsConfig/hostAliases were dropped at migration and the
// container fell back to unreachable 8.8.8.8. Port-level health cannot see
// egress; these checks can.
//
//   - postDeployChecks (config.Monitoring): after a deploy/update converges,
//     run each check inside a one-shot container on a node running the service,
//     with the service's DNS/hosts settings so the probe reproduces the real
//     container egress view. Failures emit post_deploy_failed events —
//     warn-only, never a task kill.
//   - resolv precheck: when a service carries NO dns block (it inherits the
//     host resolv.conf chain), warn in the operation steps when a node's
//     resolv.conf has no nameserver (embedded DNS falls back to 8.8.8.8/
//     8.8.4.4 on such hosts).
package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
)

// runPostDeployChecks executes the monitoring.postDeployChecks block after a
// deploy/update converges. Runs inline in the readiness goroutine (after
// pollReadiness returns) so operation steps record the outcome; failures only
// emit events — the service is never rolled back or restarted by a smoke check.
//
// Probe semantics: exit-code based for custom commands; the default probe
// (curl) writes the HTTP status to stdout so expectedStatus is enforced here
// (default: any 2xx).
func (o *Orchestrator) runPostDeployChecks(op *Operation, cfg *config.Config) {
	checks := cfg.Monitoring.PostDeployChecks
	if len(checks) == 0 || o.mon == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	name := cfg.Service.Name

	nodes, err := o.runningNodesOf(ctx, name)
	if err != nil || len(nodes) == 0 {
		op.AppendStep("post-deploy checks skipped: no running task node found")
		return
	}
	addr, ok := o.nodeAddrOf(ctx, nodes[0])
	if !ok {
		op.AppendStep("post-deploy checks skipped: no address for node " + nodes[0])
		return
	}
	cli := o.NodeClientByAddr(addr)

	var dns, search, opts []string
	if cfg.Service.DNS != nil {
		dns, search, opts = cfg.Service.DNS.Nameservers, cfg.Service.DNS.Search, cfg.Service.DNS.Options
	}

	for i, chk := range checks {
		timeout := 15 * time.Second
		if chk.Timeout != "" {
			if d, perr := time.ParseDuration(chk.Timeout); perr == nil && d > 0 {
				timeout = d
			}
		}
		cmd, statusProbe := probeCommand(chk, timeout)
		image := chk.Image
		if image == "" {
			image = cfg.Service.Image // already pulled onto this node by the deploy
		}

		res, err := cli.CheckContainer(ctx, containerCheckReq{
			Image:      image,
			Command:    cmd,
			DNS:        dns,
			DNSSearch:  search,
			DNSOptions: opts,
			ExtraHosts: cfg.Service.Hosts,
			Timeout:    (timeout + 15*time.Second).String(),
		})
		label := fmt.Sprintf("post-deploy check %d (%s)", i+1, chk.URL)
		switch {
		case err != nil:
			op.AppendStep(label + " error: " + err.Error())
			o.mon.EmitEvent(name, "post_deploy_failed", "warn", label+" 运行失败: "+err.Error(), res.Output)
		case res.ExitCode != 0:
			detail := fmt.Sprintf("exit=%d output=%s", res.ExitCode, truncateForLog(res.Output, 200))
			op.AppendStep(label + " failed: " + detail)
			o.mon.EmitEvent(name, "post_deploy_failed", "warn",
				fmt.Sprintf("部署后外呼冒烟失败：%s（exit=%d）", chk.URL, res.ExitCode), detail)
		case statusProbe && !statusOK(strings.TrimSpace(res.Output), chk.ExpectedStatus):
			detail := fmt.Sprintf("status=%s not in expected %v", strings.TrimSpace(res.Output), chk.ExpectedStatus)
			op.AppendStep(label + " failed: " + detail)
			o.mon.EmitEvent(name, "post_deploy_failed", "warn",
				fmt.Sprintf("部署后外呼冒烟失败：%s 状态码 %s 不符合期望", chk.URL, strings.TrimSpace(res.Output)), detail)
		default:
			op.AppendStep(label + " ok")
		}
	}
}

// probeCommand builds the container command for one check. statusProbe reports
// whether stdout carries the HTTP status code (default curl probe) so the
// caller can enforce expectedStatus; custom commands are exit-code based.
func probeCommand(chk config.PostDeployCheck, timeout time.Duration) ([]string, bool) {
	if len(chk.Command) > 0 {
		cmd := make([]string, len(chk.Command))
		for i, a := range chk.Command {
			cmd[i] = strings.ReplaceAll(a, "{url}", chk.URL)
		}
		return cmd, false
	}
	cmd := []string{"curl", "-ksS", "-o", "/dev/null", "-w", "%{http_code}", "-m", fmt.Sprintf("%d", int(timeout.Seconds()))}
	if chk.Method != "" && chk.Method != "GET" {
		cmd = append(cmd, "-X", chk.Method)
	}
	for k, v := range chk.Headers {
		cmd = append(cmd, "-H", k+": "+v)
	}
	if chk.Body != "" {
		cmd = append(cmd, "--data", chk.Body)
	}
	return append(cmd, chk.URL), true
}

// statusOK: empty expected = any 2xx, else exact match. Non-numeric output
// never matches.
func statusOK(out string, expected []int) bool {
	code := 0
	if _, err := fmt.Sscanf(out, "%d", &code); err != nil {
		return false
	}
	if len(expected) == 0 {
		return code >= 200 && code < 300
	}
	for _, s := range expected {
		if code == s {
			return true
		}
	}
	return false
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// precheckNodeTimeout bounds one node's DNSResolver lookup during the resolv
// precheck: an unreachable node must not stall the deploy/update flow (the
// NodeClient default HTTP timeout is 15s — too slow for a warning-only pass).
const precheckNodeTimeout = 3 * time.Second

// resolvPrecheckOp warns (operation steps only) when the service relies on the
// host resolv.conf chain (no dns block) but a node's resolv.conf has no
// nameserver — the embedded-DNS→8.8.8.8 trap. Best-effort: node workers
// without the endpoint or unreachable nodes are skipped silently. Warnings
// land in the given operation (nil op: skip — nothing would persist them).
func (o *Orchestrator) resolvPrecheckOp(ctx context.Context, op *Operation, cfg *config.Config) {
	if op == nil || cfg.Service.DNS != nil {
		return // explicit dns block: the container doesn't depend on the host chain
	}
	addrs, err := o.nodeAddrs(ctx)
	if err != nil {
		return
	}
	for nodeID, addr := range addrs {
		nctx, cancel := context.WithTimeout(ctx, precheckNodeTimeout)
		ns, err := o.NodeClientByAddr(addr).DNSResolver(nctx)
		cancel()
		if err != nil || ns == nil {
			continue
		}
		if len(ns.Nameservers) == 0 {
			op.AppendStep(fmt.Sprintf("warning: node %s has no nameserver in /etc/resolv.conf; containers without an explicit dns block fall back to 8.8.8.8/8.8.4.4 (unreachable on intranets) — configure service.dns", o.nodeName(ctx, nodeID)))
		}
	}
}

// nodeName resolves a node hostname for messages (id fallback).
func (o *Orchestrator) nodeName(ctx context.Context, nodeID string) string {
	nodes, err := o.cli.ListNodes(ctx, nil)
	if err == nil {
		for _, n := range nodes {
			if n.ID == nodeID && n.Description.Hostname != "" {
				return n.Description.Hostname
			}
		}
	}
	return nodeID
}

// nodeAddrOf resolves one node ID to a node-worker address.
func (o *Orchestrator) nodeAddrOf(ctx context.Context, nodeID string) (string, bool) {
	addrs, err := o.nodeAddrs(ctx)
	if err != nil {
		return "", false
	}
	addr, ok := addrs[nodeID]
	return addr, ok
}
