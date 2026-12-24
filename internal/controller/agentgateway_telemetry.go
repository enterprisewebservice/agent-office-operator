/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

// The gateway's record of its agents leaves the pod through OpenTelemetry
// (spec.telemetry, v1.7.88). OpenClaw ships the exporter in its image,
// switched off, from 2026.7.1 on; the operator only switches it on and says
// where to. The settings are written by runtimeDefaultsScript, which lets
// the runtime's own config check judge them first.

// runtimeTelemetry is the part of runtimeDefaults that the script writes to
// diagnostics.otel. Every field is explicit, so "off" is written as off.
type runtimeTelemetry struct {
	Enabled        bool   `json:"enabled"`
	Endpoint       string `json:"endpoint"`
	ServiceName    string `json:"serviceName"`
	Traces         bool   `json:"traces"`
	Metrics        bool   `json:"metrics"`
	Logs           bool   `json:"logs"`
	CaptureContent bool   `json:"captureContent"`
}

// desiredTelemetry resolves spec.telemetry with its defaults. Nil when the
// owner has not asked for anything.
func desiredTelemetry(gw *agentofficev1alpha1.AgentGateway) *runtimeTelemetry {
	t := gw.Spec.Telemetry
	if t == nil {
		return nil
	}
	isTrue := func(b *bool) bool { return b == nil || *b }
	name := t.ServiceName
	if name == "" {
		name = gw.Name
	}
	return &runtimeTelemetry{
		Enabled:        isTrue(t.Enabled),
		Endpoint:       strings.TrimRight(t.Endpoint, "/"),
		ServiceName:    name,
		Traces:         isTrue(t.Traces),
		Metrics:        t.Metrics,
		Logs:           t.Logs,
		CaptureContent: t.CaptureContent,
	}
}

// setTelemetryCondition records what the gateway now runs with. The
// condition disappears with spec.telemetry.
func setTelemetryCondition(gw *agentofficev1alpha1.AgentGateway, t *runtimeTelemetry, refused bool) {
	const kind = agentofficev1alpha1.AgentGatewayConditionTelemetryConfigured
	if t == nil {
		meta.RemoveStatusCondition(&gw.Status.Conditions, kind)
		return
	}
	cond := metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: gw.Generation}
	switch {
	case refused:
		cond.Status, cond.Reason = metav1.ConditionFalse, "RefusedByRuntime"
		cond.Message = "the gateway's own config check refused the change, so nothing was written"
	case !t.Enabled:
		cond.Reason, cond.Message = "SwitchedOff", "the gateway sends no telemetry"
	default:
		var signals []string
		for _, s := range []struct {
			on   bool
			name string
		}{{t.Traces, "traces"}, {t.Metrics, "metrics"}, {t.Logs, "logs"}} {
			if s.on {
				signals = append(signals, s.name)
			}
		}
		content := "without prompts and answers"
		if t.CaptureContent {
			content = "with prompts and answers"
		}
		cond.Reason = "Exporting"
		cond.Message = "sends " + strings.Join(signals, ", ") + " to " + t.Endpoint + ", " + content
	}
	meta.SetStatusCondition(&gw.Status.Conditions, cond)
}
