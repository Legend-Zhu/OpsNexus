package orchestrator

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/audit"
)

// Image distribution: pre-pull an image onto the nodes BEFORE a tag cutover
// so the later service update (--image) starts tasks from the local image
// store without every node crossing the registry tunnel at roll time. For the
// opsguard_worker service itself — the relay endpoint — this is a correctness
// prerequisite, not an optimization: a pull-at-cutover would depend on a task
// that is being replaced.
//
// Default targeting is the nodes that currently run the named service's tasks
// (a rolling update recreates tasks in place, so those are the nodes the
// cutover lands on); all_nodes widens to every ready swarm node (the choice
// for global services like opsguard_worker).

// distributeNodeTimeout bounds one node's pull. First distribution of a large
// image over the tunnel legitimately runs for minutes; 30m covers the worst
// realistic layer while still guaranteeing the operation terminates.
const distributeNodeTimeout = 30 * time.Minute

// DistributeImage pre-pulls image on the target nodes and returns a pending
// Operation (fan-out runs in the background; poll GetOperation). Targeting:
// the nodes running service's tasks, or every ready node when allNodes is
// true. The local node pulls through the local engine; remote nodes through
// their worker's local API (POST /api/v1/local/images/pull), each bounded by
// distributeNodeTimeout.
func (o *Orchestrator) DistributeImage(ctx context.Context, image, service string, allNodes bool) (*Operation, error) {
	if err := o.ensureSwarmManager(ctx); err != nil {
		return nil, err
	}
	if image == "" {
		return nil, fmt.Errorf("image is required")
	}
	if !allNodes && service == "" {
		return nil, fmt.Errorf("service is required when all_nodes is false")
	}

	nodes, err := o.cli.ListNodes(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	hostnames := map[string]string{} // nodeID -> display name
	addrs := map[string]string{}     // nodeID -> pullable addr (ready nodes only)
	for _, n := range nodes {
		name := n.Description.Hostname
		if name == "" {
			name = n.ID
		}
		hostnames[n.ID] = name
		if n.Status.State == "ready" && n.Status.Addr != "" {
			addrs[n.ID] = n.Status.Addr
		}
	}
	selfID, err := o.SelfNodeID(ctx)
	if err != nil {
		return nil, fmt.Errorf("self node: %w", err)
	}

	targetIDs, err := o.distributeTargets(ctx, service, allNodes, addrs)
	if err != nil {
		return nil, err
	}

	op := newOperation(OpDistribute, service)
	if op.Service == "" {
		op.Service = image // all_nodes without a service: label by image
	}
	op.AppendStep(fmt.Sprintf("distribute %s to %d node(s)", image, len(targetIDs)))
	o.store.Put(op)
	go o.runDistribution(op, image, targetIDs, addrs, hostnames, selfID)

	auditSvc := service
	if auditSvc == "" {
		auditSvc = image
	}
	o.auditAction(ctx, audit.ActionImageDistribute, auditSvc, true,
		fmt.Sprintf("image=%s nodes=%d", image, len(targetIDs)))
	return op, nil
}

// distributeTargets resolves the node IDs to pre-pull on: every ready node
// (allNodes) or the distinct nodes currently running service's tasks. Tasks
// whose node is not ready are kept in the target list so their failure shows
// up in the operation instead of being silently skipped.
func (o *Orchestrator) distributeTargets(ctx context.Context, service string, allNodes bool, addrs map[string]string) ([]string, error) {
	if allNodes {
		ids := make([]string, 0, len(addrs))
		for id := range addrs {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("no ready swarm nodes to distribute to")
		}
		sort.Strings(ids)
		return ids, nil
	}
	ids, err := o.runningNodesOf(ctx, service)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("service %q has no running tasks to derive target nodes from (scale it first, or pass all_nodes)", service)
	}
	sort.Strings(ids)
	return ids, nil
}

// runningNodesOf returns the distinct nodes where service currently has tasks
// with DesiredState=running — the nodes a rolling update will land on. A
// service with no such tasks returns empty, nil (callers decide whether that
// is an error).
func (o *Orchestrator) runningNodesOf(ctx context.Context, service string) ([]string, error) {
	svc, err := o.cli.GetService(ctx, service)
	if err != nil {
		return nil, fmt.Errorf("service %q: %w", service, err)
	}
	tasks, err := o.cli.ServiceTasks(ctx, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("service tasks: %w", err)
	}
	seen := map[string]bool{}
	var ids []string
	for _, t := range tasks {
		if t.DesiredState != "running" || t.NodeID == "" || seen[t.NodeID] {
			continue
		}
		seen[t.NodeID] = true
		ids = append(ids, t.NodeID)
	}
	return ids, nil
}

// runDistribution fans the pulls out via runPullFanout and turns the tally
// into a terminal operation status.
func (o *Orchestrator) runDistribution(op *Operation, image string, targetIDs []string, addrs, hostnames map[string]string, selfID string) {
	failed := o.runPullFanout(op, image, targetIDs, addrs, hostnames, selfID)
	switch {
	case failed == 0:
		op.SetStatus(OpStatusDone, "")
	case failed < len(targetIDs):
		op.SetStatus(OpStatusPartial, fmt.Sprintf("%d/%d nodes failed to pull", failed, len(targetIDs)))
	default:
		op.SetStatus(OpStatusFailed, fmt.Sprintf("all %d nodes failed to pull", failed))
	}
}

// runPullFanout fans one image's pulls out concurrently (one goroutine per
// node; the relay's blob cache collapses the tunnel traffic to one copy
// either way), appending a step per node. Returns the number of failed nodes.
// Shared by DistributeImage and Update's pre-pull-before-cutover phase.
func (o *Orchestrator) runPullFanout(op *Operation, image string, targetIDs []string, addrs, hostnames map[string]string, selfID string) int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	okCount, failCount := 0, 0

	for _, id := range targetIDs {
		wg.Add(1)
		go func(nodeID string) {
			defer wg.Done()
			name := hostnames[nodeID]
			if name == "" {
				name = nodeID
			}
			nctx, cancel := context.WithTimeout(context.Background(), distributeNodeTimeout)
			defer cancel()

			var err error
			switch {
			case nodeID == selfID:
				err = o.cli.ImagePull(nctx, image, "")
			default:
				if addr, ok := addrs[nodeID]; ok {
					_, err = o.NodeClientByAddr(addr).PullImage(nctx, image)
				} else {
					err = fmt.Errorf("node not ready, no address")
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failCount++
				op.AppendStep(fmt.Sprintf("%s: FAILED: %v", name, err))
			} else {
				okCount++
				op.AppendStep(fmt.Sprintf("%s: ok", name))
			}
		}(id)
	}
	wg.Wait()
	return failCount
}
