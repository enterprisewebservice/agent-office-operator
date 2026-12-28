/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

// A tool server that is taken out of spec.tools.mcpServers must leave the
// gateway's settings too.
//
// Until this file the operator only ever wrote entries (`openclaw mcp
// set`) and never removed one. What that left behind, found on 27 Dec
// 2026: the nl2sql newsroom's workstations declared a server "governed"
// for ten hours in August (with envFromSecret
// github-mcp-installation-token). When the declaration went, the gateway
// reconciler dropped that Secret from the Deployment's envFrom, as it
// should, but the entry stayed in openclaw.json with its header
// "Bearer ${GITHUB_PERSONAL_ACCESS_TOKEN}". For four months OpenClaw
// reported a missing environment variable at every start and tried the
// server without a credential at every run of every agent
// ("failed to start server \"governed\" ... Unauthorized").
//
// The rule is the one the schedules follow (agentworkstation_schedules.go):
// status.mcpServers remembers what this workstation had written; a name
// that is there and no longer declared is unset. An entry nobody on record
// wrote (made by hand, or from before this field existed) is left alone.

// declaredMCPServerNames returns the server names a workstation declares,
// in spec order, each once.
func declaredMCPServerNames(aw *agentofficev1alpha1.AgentWorkstation) []string {
	if aw.Spec.Tools == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range aw.Spec.Tools.MCPServers {
		if s.Name == "" || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		out = append(out, s.Name)
	}
	return out
}

// planMCPUnset names the entries to take out of the gateway's settings:
// written before by this workstation (previous), no longer declared by it,
// and declared by no other workstation on the same gateway. Agents on one
// gateway share an entry by name (the four desks of a newsroom all declare
// "governed"), so one of them dropping it must not take it from the rest.
func planMCPUnset(previous, declared []string, declaredElsewhere map[string]bool) []string {
	keep := make(map[string]bool, len(declared))
	for _, n := range declared {
		keep[n] = true
	}
	seen := map[string]bool{}
	var gone []string
	for _, n := range previous {
		if n == "" || keep[n] || declaredElsewhere[n] || seen[n] {
			continue
		}
		seen[n] = true
		gone = append(gone, n)
	}
	sort.Strings(gone)
	return gone
}

// mcpServerNamesAfterUnset is what status.mcpServers holds after a pass:
// what is declared now, plus what could not be removed and must be tried
// again. Sorted, each name once.
func mcpServerNamesAfterUnset(declared, failed []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range append(append([]string{}, declared...), failed...) {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// mcpUnsetAlreadyGone reports whether `openclaw mcp unset` failed only
// because there was nothing to remove ("No MCP server named ...").
func mcpUnsetAlreadyGone(output string, err error) bool {
	return err != nil && strings.Contains(output+" "+err.Error(), "No MCP server named")
}

// mcpServersDeclaredElsewhere returns the names declared by the other
// workstations that run on the same gateway as aw.
func (r *AgentWorkstationReconciler) mcpServersDeclaredElsewhere(ctx context.Context, aw *agentofficev1alpha1.AgentWorkstation, gateway string) (map[string]bool, error) {
	var list agentofficev1alpha1.AgentWorkstationList
	if err := r.List(ctx, &list, client.InNamespace(aw.Namespace)); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for i := range list.Items {
		o := &list.Items[i]
		if o.Name == aw.Name || o.DeletionTimestamp != nil || o.Spec.Runtime == nil || o.Spec.Runtime.Shared == nil || o.Spec.Runtime.Shared.GatewayRef != gateway {
			continue
		}
		for _, n := range declaredMCPServerNames(o) {
			out[n] = true
		}
	}
	return out, nil
}

// reconcileMCPUnset takes out of the gateway's settings what this
// workstation wrote before and no longer declares, and records in status
// what it declares now. declared is nil when the workstation is being
// deleted: then everything it wrote goes, as far as nobody else needs it.
// With nothing declared and nothing on record it does not touch the pod.
func (r *AgentWorkstationReconciler) reconcileMCPUnset(ctx context.Context, aw *agentofficev1alpha1.AgentWorkstation, gateway string, gwPod *corev1.Pod, declared []string) error {
	log := logf.FromContext(ctx)
	if len(aw.Status.MCPServers) == 0 {
		aw.Status.MCPServers = mcpServerNamesAfterUnset(declared, nil)
		return nil
	}
	elsewhere, err := r.mcpServersDeclaredElsewhere(ctx, aw, gateway)
	if err != nil {
		return fmt.Errorf("list workstations on gateway %q: %w", gateway, err)
	}
	var failed []string
	for _, name := range planMCPUnset(aw.Status.MCPServers, declared, elsewhere) {
		out, err := r.execInPod(ctx, gwPod, []string{"openclaw", "mcp", "unset", name})
		switch {
		case err == nil:
			log.Info("mcp server removed from the gateway's settings: no workstation declares it any more",
				"name", name, "agent", aw.Name, "gateway", gateway)
		case mcpUnsetAlreadyGone(out, err):
			log.Info("mcp server was already gone from the gateway's settings; taken off this workstation's record",
				"name", name, "agent", aw.Name, "gateway", gateway)
		default:
			failed = append(failed, name)
			log.Info("could not remove mcp server from the gateway's settings; will retry",
				"name", name, "agent", aw.Name, "err", truncate(err.Error(), 160))
		}
	}
	aw.Status.MCPServers = mcpServerNamesAfterUnset(declared, failed)
	if len(failed) > 0 {
		return fmt.Errorf("openclaw mcp unset failed for %s", strings.Join(failed, ", "))
	}
	return nil
}
