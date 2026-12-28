/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"errors"
	"reflect"
	"testing"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

func workstationWithServers(names ...string) *agentofficev1alpha1.AgentWorkstation {
	aw := &agentofficev1alpha1.AgentWorkstation{}
	if names == nil {
		return aw
	}
	aw.Spec.Tools = &agentofficev1alpha1.ToolsSpec{}
	for _, n := range names {
		aw.Spec.Tools.MCPServers = append(aw.Spec.Tools.MCPServers, agentofficev1alpha1.MCPServerSpec{Name: n})
	}
	return aw
}

func TestDeclaredMCPServerNames(t *testing.T) {
	if got := declaredMCPServerNames(workstationWithServers()); got != nil {
		t.Errorf("no tools at all: got %v, want nothing", got)
	}
	if got, want := declaredMCPServerNames(workstationWithServers("newsroom", "governed", "newsroom", "")), []string{"newsroom", "governed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v (spec order, each once, no empty name)", got, want)
	}
}

// The case this was written for: the nl2sql newsroom declared "governed"
// in August, took it out again, and the entry stayed in the gateway's
// settings for four months.
func TestPlanMCPUnset(t *testing.T) {
	for name, tc := range map[string]struct {
		previous, declared []string
		elsewhere          map[string]bool
		want               []string
	}{
		"taken out of spec": {[]string{"governed", "newsroom"}, []string{"newsroom"}, nil, []string{"governed"}},
		"still declared":    {[]string{"governed", "newsroom"}, []string{"newsroom", "governed"}, nil, nil},
		"another desk on the gateway still needs it":                     {[]string{"governed", "newsroom"}, []string{"newsroom"}, map[string]bool{"governed": true}, nil},
		"nothing on record: an entry made by hand is nobody's to remove": {nil, []string{"newsroom"}, nil, nil},
		"everything taken out":                                           {[]string{"newsroom", "governed"}, nil, nil, []string{"governed", "newsroom"}},
		"the workstation is deleted, one entry is shared":                {[]string{"governed", "guides"}, nil, map[string]bool{"governed": true}, []string{"guides"}},
		"a name on record twice is removed once":                         {[]string{"governed", "governed", ""}, nil, nil, []string{"governed"}},
	} {
		if got := planMCPUnset(tc.previous, tc.declared, tc.elsewhere); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestMCPServerNamesAfterUnset(t *testing.T) {
	if got, want := mcpServerNamesAfterUnset([]string{"newsroom", "governed"}, nil), []string{"governed", "newsroom"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// What could not be removed stays on record, so the next pass tries again.
	if got, want := mcpServerNamesAfterUnset([]string{"newsroom"}, []string{"governed", "newsroom"}), []string{"governed", "newsroom"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := mcpServerNamesAfterUnset(nil, nil); got != nil {
		t.Errorf("nothing declared, nothing failed: got %v, want nothing", got)
	}
}

func TestMCPUnsetAlreadyGone(t *testing.T) {
	gone := `No MCP server named "governed" in /home/node/.openclaw/openclaw.json. Run openclaw mcp list to see configured servers.`
	if !mcpUnsetAlreadyGone(gone, errors.New("command terminated with exit code 1")) {
		t.Error("an entry that is not there any more is removed, not a failure")
	}
	if mcpUnsetAlreadyGone("", errors.New("unable to upgrade connection: container not found")) {
		t.Error("a pod that cannot be reached is a failure and must be tried again")
	}
	if mcpUnsetAlreadyGone(gone, nil) {
		t.Error("no error, nothing to explain")
	}
}
