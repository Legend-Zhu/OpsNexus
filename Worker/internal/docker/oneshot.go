// One-shot container lifecycle (post-deploy egress smoke checks, P1-8):
// create a short-lived container, run it to completion, collect its output,
// and remove it. Used by nodeagent /api/v1/local/check/container — never by
// the orchestrator directly (task workloads always go through swarm services).
package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// OneShotSpec describes a one-shot container run.
type OneShotSpec struct {
	Image string
	Cmd   []string
	Env   []string
	// DNS settings reproduce the service contract's dns block (ContainerSpec.
	// DNSConfig) so the probe sees the same resolver view as the real tasks.
	DNS        []string
	DNSSearch  []string
	DNSOptions []string
	// ExtraHosts carries "name:IP" entries (ContainerSpec.Hosts equivalent).
	ExtraHosts []string
	// Labels tag the container (opsguard.* markers for identification).
	Labels map[string]string
	// Timeout bounds the run; the container is killed when it expires.
	Timeout time.Duration
}

// OneShotResult carries the run outcome.
type OneShotResult struct {
	ContainerID string `json:"containerId"`
	ExitCode    int    `json:"exitCode"`
	Output      string `json:"output"` // merged stdout/stderr (tail-capped)
	Timeout     bool   `json:"timeout,omitempty"`
}

type containerCreateResp struct {
	ID       string   `json:"Id"`
	Warnings []string `json:"Warnings"`
}

type containerWaitResp struct {
	StatusCode int `json:"StatusCode"`
	Error      *struct {
		Message string `json:"Message"`
	} `json:"Error"`
}

// RunOneShot creates, starts, waits for, and removes a container. The output
// stream is demultiplexed via DecodeLogLines. Cleanup is best-effort and runs
// even when the wait failed or timed out.
func (c *httpClient) RunOneShot(ctx context.Context, spec OneShotSpec) (OneShotResult, error) {
	if spec.Timeout <= 0 {
		spec.Timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	name := fmt.Sprintf("opsguard-smoke-%d", time.Now().UnixNano())
	createBody := map[string]any{
		"Image":  spec.Image,
		"Cmd":    spec.Cmd,
		"Env":    spec.Env,
		"Labels": spec.Labels,
		// Tty false → /logs returns the multiplexed framing DecodeLogLines
		// understands. No ports are published; no volumes are mounted.
	}
	hostCfg := map[string]any{
		"NetworkMode": "default",
		"AutoRemove":  false,
	}
	if len(spec.DNS) > 0 {
		hostCfg["Dns"] = spec.DNS
	}
	if len(spec.DNSSearch) > 0 {
		hostCfg["DnsSearch"] = spec.DNSSearch
	}
	if len(spec.DNSOptions) > 0 {
		hostCfg["DnsOptions"] = spec.DNSOptions
	}
	if len(spec.ExtraHosts) > 0 {
		hostCfg["ExtraHosts"] = spec.ExtraHosts
	}
	createBody["HostConfig"] = hostCfg

	var created containerCreateResp
	if err := c.postJSON(runCtx, "/containers/create", url.Values{"name": {name}}, createBody, &created, nil); err != nil {
		return OneShotResult{}, fmt.Errorf("create one-shot container: %w", err)
	}
	res := OneShotResult{ContainerID: created.ID}
	defer func() {
		delCtx, delCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer delCancel()
		_, _, _ = c.do(delCtx, http.MethodDelete, "/containers/"+created.ID, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	}()

	if err := c.postJSON(runCtx, "/containers/"+created.ID+"/start", nil, struct{}{}, nil, nil); err != nil {
		return res, fmt.Errorf("start one-shot container: %w", err)
	}

	var waitResp containerWaitResp
	if err := c.postJSON(runCtx, "/containers/"+created.ID+"/wait", url.Values{"condition": {"not-running"}}, struct{}{}, &waitResp, nil); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			res.Timeout = true
			return res, fmt.Errorf("one-shot container timed out after %s", spec.Timeout)
		}
		return res, fmt.Errorf("wait one-shot container: %w", err)
	}
	res.ExitCode = waitResp.StatusCode
	if waitResp.Error != nil && waitResp.Error.Message != "" {
		res.Output = waitResp.Error.Message
		return res, nil
	}

	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {"200"}}
	rc, err := c.getStream(runCtx, "/containers/"+created.ID+"/logs", q)
	if err != nil {
		return res, nil // output is best-effort; the exit code is authoritative
	}
	defer rc.Close()
	var lines []string
	if derr := DecodeLogLines(rc, func(line string) { lines = append(lines, line) }); derr == nil {
		out := ""
		for _, l := range lines {
			if out != "" {
				out += "\n"
			}
			out += l
		}
		res.Output = out
	}
	return res, nil
}
