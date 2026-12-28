/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

func gatewayWithTelemetry(t *agentofficev1alpha1.TelemetrySpec) *agentofficev1alpha1.AgentGateway {
	return &agentofficev1alpha1.AgentGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "newsroom-gateway"},
		Spec:       agentofficev1alpha1.AgentGatewaySpec{Telemetry: t},
	}
}

func at(cfg map[string]interface{}, path ...string) interface{} {
	var cur interface{} = cfg
	for _, p := range path {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

func fixture(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var cfg map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return cfg
}

const collector = "http://otel-collector.observability.svc:4318"

func TestTelemetry_Defaults(t *testing.T) {
	if got := desiredTelemetry(gatewayWithTelemetry(nil)); got != nil {
		t.Fatalf("no spec.telemetry must mean hands off, got %+v", got)
	}
	got := desiredTelemetry(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Endpoint: collector + "/"}))
	want := &runtimeTelemetry{Enabled: true, Endpoint: collector, ServiceName: "newsroom-gateway", Traces: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults: got %+v, want %+v", got, want)
	}
}

func TestTelemetry_SwitchedOnOnceAndNothingElseMoves(t *testing.T) {
	cfg := fixture(t, `{"gateway":{"port":18789},"plugins":{"entries":{"duckduckgo":{"enabled":false}}},
		"diagnostics":{"flags":["x"],"otel":{"sampleRate":0.5,"headers":{"x-collector":"${COLLECTOR}"}}}}`)
	d := runtimeDefaults{Telemetry: desiredTelemetry(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Endpoint: collector}))}
	out, got, _ := runRuntimeDefaults(t, cfg, d)
	if out != "RECONCILED_RUNTIME changed=diagnostics.otel" {
		t.Fatalf("unexpected marker %q", out)
	}
	for _, c := range []struct {
		want interface{}
		path []string
	}{
		{true, []string{"diagnostics", "enabled"}},
		{true, []string{"diagnostics", "otel", "enabled"}},
		{collector, []string{"diagnostics", "otel", "endpoint"}},
		{"http/protobuf", []string{"diagnostics", "otel", "protocol"}},
		{"newsroom-gateway", []string{"diagnostics", "otel", "serviceName"}},
		{true, []string{"diagnostics", "otel", "traces"}},
		{false, []string{"diagnostics", "otel", "metrics"}},
		{false, []string{"diagnostics", "otel", "logs"}},
		{nil, []string{"diagnostics", "otel", "captureContent"}},
		{0.5, []string{"diagnostics", "otel", "sampleRate"}},
		{"${COLLECTOR}", []string{"diagnostics", "otel", "headers", "x-collector"}},
		{true, []string{"plugins", "entries", "diagnostics-otel", "enabled"}},
		{false, []string{"plugins", "entries", "duckduckgo", "enabled"}},
		{float64(18789), []string{"gateway", "port"}},
	} {
		if v := at(got, c.path...); !reflect.DeepEqual(v, c.want) {
			t.Errorf("%s = %v, want %v", strings.Join(c.path, "."), v, c.want)
		}
	}
	if at(got, "plugins", "allow") != nil {
		t.Error("an allow list must not appear where there was none: it would lock out every other plugin")
	}
	if out, _, _ := runRuntimeDefaults(t, got, d); out != "NO_CHANGE" {
		t.Fatalf("second pass must write nothing, got %q", out)
	}
}

func TestTelemetry_JoinsAnExistingAllowList(t *testing.T) {
	d := runtimeDefaults{Telemetry: desiredTelemetry(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Endpoint: collector}))}
	_, got, _ := runRuntimeDefaults(t, fixture(t, `{"plugins":{"allow":["browser"]}}`), d)
	if v := at(got, "plugins", "allow"); !reflect.DeepEqual(v, []interface{}{"browser", "diagnostics-otel"}) {
		t.Fatalf("allow list = %v", v)
	}
}

func TestTelemetry_SwitchedOff(t *testing.T) {
	off := false
	d := runtimeDefaults{Telemetry: desiredTelemetry(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Enabled: &off, Endpoint: collector}))}
	out, got, _ := runRuntimeDefaults(t, fixture(t, `{"diagnostics":{"enabled":true,"otel":{"enabled":true,"endpoint":"http://a:4318"}}}`), d)
	if out != "RECONCILED_RUNTIME changed=diagnostics.otel" || at(got, "diagnostics", "otel", "enabled") != false {
		t.Fatalf("off: %q %v", out, got)
	}
	if out, got, _ := runRuntimeDefaults(t, fixture(t, `{"gateway":{}}`), d); out != "NO_CHANGE" || at(got, "diagnostics") != nil {
		t.Fatalf("a gateway that never sent anything must stay untouched: %q %v", out, got)
	}
}

func TestTelemetry_NotAskedForIsNotTouched(t *testing.T) {
	cfg := fixture(t, `{"diagnostics":{"enabled":true,"otel":{"enabled":true,"endpoint":"http://by-hand:4318"}}}`)
	if out, _, _ := runRuntimeDefaults(t, cfg, runtimeDefaults{}); out != "NO_CHANGE" {
		t.Fatalf("a value set by hand must stay while spec.telemetry is unset, got %q", out)
	}
}

func TestTelemetry_ContentOnlyWhenAsked(t *testing.T) {
	ask := func(on bool) runtimeDefaults {
		return runtimeDefaults{Telemetry: desiredTelemetry(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Endpoint: collector, CaptureContent: on}))}
	}
	_, got, _ := runRuntimeDefaults(t, fixture(t, `{}`), ask(true))
	if at(got, "diagnostics", "otel", "captureContent") != true {
		t.Fatal("content was asked for and is not switched on")
	}
	if _, got, _ = runRuntimeDefaults(t, got, ask(false)); at(got, "diagnostics", "otel", "captureContent") != nil {
		t.Fatal("content must be gone after it was switched off again")
	}
}

func TestTelemetry_Condition(t *testing.T) {
	const kind = agentofficev1alpha1.AgentGatewayConditionTelemetryConfigured
	off := false
	for _, c := range []struct {
		name    string
		spec    *agentofficev1alpha1.TelemetrySpec
		refused bool
		status  metav1.ConditionStatus
		reason  string
		says    string
	}{
		{"on", &agentofficev1alpha1.TelemetrySpec{Endpoint: collector, Metrics: true}, false, metav1.ConditionTrue, "Exporting", "traces, metrics to " + collector + ", without prompts"},
		{"with content", &agentofficev1alpha1.TelemetrySpec{Endpoint: collector, CaptureContent: true}, false, metav1.ConditionTrue, "Exporting", "with prompts"},
		{"off", &agentofficev1alpha1.TelemetrySpec{Enabled: &off, Endpoint: collector}, false, metav1.ConditionTrue, "SwitchedOff", "no telemetry"},
		{"refused", &agentofficev1alpha1.TelemetrySpec{Endpoint: collector}, true, metav1.ConditionFalse, "RefusedByRuntime", "nothing was written"},
	} {
		gw := gatewayWithTelemetry(c.spec)
		setTelemetryCondition(gw, desiredTelemetry(gw), c.refused)
		got := meta.FindStatusCondition(gw.Status.Conditions, kind)
		if got == nil || got.Status != c.status || got.Reason != c.reason || !strings.Contains(got.Message, c.says) {
			t.Errorf("%s: %+v", c.name, got)
		}
		gw.Spec.Telemetry = nil
		setTelemetryCondition(gw, desiredTelemetry(gw), false)
		if meta.FindStatusCondition(gw.Status.Conditions, kind) != nil {
			t.Errorf("%s: the condition must go with spec.telemetry", c.name)
		}
	}
}

// A gateway that sends telemetry must restart as a new process: the
// exporter starts once per process (see gatewayRestartEnv).
func TestGatewayRestartEnv_ARealRestartOnlyWhereTelemetryIsOn(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		spec *agentofficev1alpha1.TelemetrySpec
		want bool
	}{
		"no telemetry asked for":     {nil, false},
		"telemetry switched off":     {&agentofficev1alpha1.TelemetrySpec{Enabled: &off, Endpoint: "http://otel:4318"}, false},
		"telemetry on (the default)": {&agentofficev1alpha1.TelemetrySpec{Endpoint: "http://otel:4318"}, true},
	} {
		env := gatewayRestartEnv(gatewayWithTelemetry(tc.spec))
		if got := len(env) == 1 && env[0].Name == gatewayRestartSupervisorEnvVar && env[0].Value == "kubelet-newsroom-gateway"; got != tc.want {
			t.Errorf("%s: env = %+v, want the supervisor marker: %v", name, env, tc.want)
		}
	}
	// It must not push the image's own variables out of the list.
	all := append(gatewayEnv(nil), gatewayRestartEnv(gatewayWithTelemetry(&agentofficev1alpha1.TelemetrySpec{Endpoint: "http://otel:4318"}))...)
	if !reflect.DeepEqual(all[:len(gatewayRuntimeEnv())], gatewayRuntimeEnv()) || all[len(all)-1].Name != gatewayRestartSupervisorEnvVar {
		t.Errorf("runtime env must stay first and the marker last, got %+v", all)
	}
}
