/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"testing"
	"time"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

// A deleted workstation waits for a gateway that is only restarting, and
// not for ever (see errGatewayNotReady).
func TestDeregisterShouldWait(t *testing.T) {
	asked := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		now  time.Time
		want bool
	}{
		"at once": {asked, true},
		"35 seconds in, a third restart in a row":      {asked.Add(35 * time.Second), true},
		"five minutes in, the kubelet's longest delay": {asked.Add(5 * time.Minute), true},
		"just before the grace period ends":            {asked.Add(deregisterGrace - time.Second), true},
		"when it ends":                                 {asked.Add(deregisterGrace), false},
		"an hour later":                                {asked.Add(time.Hour), false},
	} {
		if got := deregisterShouldWait(asked, tc.now); got != tc.want {
			t.Errorf("%s: wait = %v, want %v", name, got, tc.want)
		}
	}
	if deregisterShouldWait(time.Time{}, asked) {
		t.Error("a workstation that is not being deleted has nothing to wait for")
	}
}

func TestEverRegistered(t *testing.T) {
	for name, tc := range map[string]struct {
		status agentofficev1alpha1.AgentWorkstationStatus
		want   bool
	}{
		"new, nothing done":                          {agentofficev1alpha1.AgentWorkstationStatus{}, false},
		"its gateway never had a ready pod":          {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhasePending}, false},
		"running":                                    {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhaseRunning}, true},
		"being written into the gateway":             {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhaseCreating}, true},
		"back to Pending while its gateway restarts": {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhasePending, GatewayEndpoint: "https://gw.example"}, true},
		"Pending, but it has shifts in the gateway":  {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhasePending, Schedules: []string{"wire"}}, true},
		"Pending, but it wrote tool servers":         {agentofficev1alpha1.AgentWorkstationStatus{Phase: agentofficev1alpha1.AgentWorkstationPhasePending, MCPServers: []string{"governed"}}, true},
	} {
		aw := &agentofficev1alpha1.AgentWorkstation{Status: tc.status}
		if got := everRegistered(aw); got != tc.want {
			t.Errorf("%s: everRegistered = %v, want %v", name, got, tc.want)
		}
	}
}
