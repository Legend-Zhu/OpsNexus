// One-shot container smoke checks (P1-8 post-deploy egress verification) and
// host resolver introspection (P0-2 precheck).
//
// POST /api/v1/local/check/container runs a short-lived container on THIS node
// with the caller-specified DNS/hosts settings — reproducing the service's
// container-level egress view (resolver + /etc/hosts) that host-level probes
// (check/http) cannot see. Read-only w.r.t. the host: no volumes, no ports,
// bounded by timeout, removed after the run.
//
// GET /api/v1/local/dns-resolver returns the host's /etc/resolv.conf
// nameservers. The deploy precheck uses it to warn about the embedded-DNS
// fallback trap: an empty host resolv.conf makes Docker's embedded DNS fall
// back to 8.8.8.8/8.8.4.4 (unreachable on air-gapped intranets) — the 2026-09
// portal migration failure mode.
package nodeagent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"
)

type containerCheckReq struct {
	// Image 默认取请求方的服务镜像（调用方负责确保节点上已存在）。
	Image string `json:"image,omitempty"`
	// Command 覆盖默认探测命令 ["curl","-kfsS","-m","<t>","<url>"]。
	Command    []string `json:"command,omitempty"`
	Env        []string `json:"env,omitempty"`
	DNS        []string `json:"dns,omitempty"`
	DNSSearch  []string `json:"dnsSearch,omitempty"`
	DNSOptions []string `json:"dnsOptions,omitempty"`
	ExtraHosts []string `json:"extraHosts,omitempty"`
	Timeout    string   `json:"timeout,omitempty"`
}

type containerCheckResp struct {
	Node      string `json:"node"`
	OK        bool   `json:"ok"`
	ExitCode  int    `json:"exitCode"`
	Output    string `json:"output,omitempty"`
	LatencyMS int64  `json:"latencyMs"`
	Timeout   bool   `json:"timeout,omitempty"`
	Error     string `json:"error,omitempty"`
}

// checkContainer handles POST /api/v1/local/check/container.
func (a *API) checkContainer(w http.ResponseWriter, r *http.Request) {
	var req containerCheckReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Image == "" {
		writeErr(w, http.StatusBadRequest, errEmpty("image"))
		return
	}
	timeout := 15 * time.Second
	if req.Timeout != "" {
		d, err := time.ParseDuration(req.Timeout)
		if err != nil || d <= 0 || d > 60*time.Second {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("timeout must be within (0, 60s]"))
			return
		}
		timeout = d
	}
	if len(req.Command) == 0 {
		writeErr(w, http.StatusBadRequest, errEmpty("command"))
		return
	}

	node, _ := hostname()
	resp := containerCheckResp{Node: node}
	start := time.Now()
	res, err := a.cli.RunOneShot(r.Context(), docker.OneShotSpec{
		Image:      req.Image,
		Cmd:        req.Command,
		Env:        req.Env,
		DNS:        req.DNS,
		DNSSearch:  req.DNSSearch,
		DNSOptions: req.DNSOptions,
		ExtraHosts: req.ExtraHosts,
		Labels:     map[string]string{"opsguard.role": "post-deploy-check"},
		Timeout:    timeout,
	})
	resp.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		resp.Error = err.Error()
		resp.Timeout = res.Timeout
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.ExitCode = res.ExitCode
	resp.Output = res.Output
	resp.OK = res.ExitCode == 0
	writeJSON(w, http.StatusOK, resp)
}

// ---- host resolver ----

type dnsResolverResp struct {
	Node        string   `json:"node"`
	Nameservers []string `json:"nameservers"`
	Source      string   `json:"source"` // e.g. /etc/resolv.conf
}

// dnsResolver handles GET /api/v1/local/dns-resolver.
func (a *API) dnsResolver(w http.ResponseWriter, r *http.Request) {
	node, _ := hostname()
	resp := dnsResolverResp{Node: node, Source: "/etc/resolv.conf"}
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		// Windows dev daemons have no resolv.conf; report empty, not an error.
		writeJSON(w, http.StatusOK, resp)
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, "nameserver") {
			continue
		}
		if ns := strings.TrimSpace(strings.TrimPrefix(line, "nameserver")); ns != "" {
			resp.Nameservers = append(resp.Nameservers, ns)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}
