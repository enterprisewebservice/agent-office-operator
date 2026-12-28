/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

// AgentWorkstationReconciler owns the per-agent runtime — ConfigMap,
// gateway-token Secret, PVC, Deployment, Service, Route — and reflects
// observed Deployment + Route state into the AW's status.
//
// Slice 4: full lifecycle. agent-office-server only creates the
// AgentWorkstation CR (and the user-supplied API-key Secret); the
// operator reconciles everything else and ownerReferences cascade
// deletion when the CR is removed.
type AgentWorkstationReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// RestConfig is needed for exec into gateway pods (runtime.shared
	// path uses `openclaw config set` against a running gateway).
	// Set from main.go via mgr.GetConfig().
	RestConfig *rest.Config
}

// +kubebuilder:rbac:groups=config.openshift.io,resources=ingresses,verbs=get
// +kubebuilder:rbac:groups=agentoffice.ai,resources=agentworkstations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agentoffice.ai,resources=agentworkstations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agentoffice.ai,resources=agentworkstations/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps;secrets;services;persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mcp.kuadrant.io,resources=mcpserverregistrations,verbs=get;list;watch

// awSharedGatewayFinalizer guards shared-runtime AgentWorkstations.
// A shared agent is registered into the gateway's openclaw.json via
// exec (agents.list[], browser allowProfiles[], bindings) plus a seeded
// workspace dir — NONE of which are owned resources, so ownerReference
// cascade does not clean them up on delete. The finalizer de-registers
// the agent before the CR is removed (the bug the integration suite
// caught). Dedicated-runtime AWs don't carry it — their Pod/PVC/Service
// children cascade via ownerReferences.
const awSharedGatewayFinalizer = "agentoffice.ai/shared-gateway-deregister"

// errGatewayUnavailable signals the gateway (or a ready pod) is already
// gone, so there's nothing left to de-register — the finalizer can be
// dropped without blocking deletion forever.
var errGatewayUnavailable = errors.New("shared gateway unavailable — nothing to de-register")

// errGatewayNotReady signals that the gateway lives and should be running,
// but none of its pods can be exec'd into right now: its container is
// being restarted, or its pod is being replaced. That passes, so a
// deletion waits for it (deregisterGrace) instead of walking away from
// the agent's entries in the gateway's settings.
//
// It becomes a routine state with the supervisor marker (see
// gatewayRestartEnv): OpenClaw 2026.7.x restarts for any change under
// nodeHost, and every registration and removal of an agent makes one
// (its browser profile joins or leaves
// nodeHost.browserProxy.allowProfiles). In place that takes under a
// second and the container stays ready. With the marker the container
// ends and is away for 6 seconds or more, so of two agents removed in
// one commit the second meets a gateway without a ready pod. Without
// this wait its finalizer would simply be removed and the agent would
// stay in the gateway's roster.
var errGatewayNotReady = errors.New("shared gateway has no ready pod right now")

// deregisterGrace is how long a deleted workstation waits for a gateway
// that lives but is not ready, before its finalizer is removed without
// cleanup. The kubelet delays the restart of a container by five
// minutes at most, and a replaced pod is back within one or two. After
// ten the gateway is down for another reason, and a deletion must not
// hang on it for good.
const deregisterGrace = 10 * time.Minute

// deregisterShouldWait reports whether a workstation whose deletion was
// asked for at deletedAt should still wait for its gateway at now.
func deregisterShouldWait(deletedAt, now time.Time) bool {
	return !deletedAt.IsZero() && now.Sub(deletedAt) < deregisterGrace
}

// everRegistered reports whether this workstation was ever written into
// its gateway: only then is there something to de-register and
// something worth waiting for. The phase alone cannot say, because it
// goes back to Pending whenever the gateway pod is not ready.
func everRegistered(aw *agentofficev1alpha1.AgentWorkstation) bool {
	s := aw.Status
	return s.Phase == agentofficev1alpha1.AgentWorkstationPhaseRunning ||
		s.Phase == agentofficev1alpha1.AgentWorkstationPhaseCreating ||
		s.GatewayEndpoint != "" || len(s.GatewayRegistrations) > 0 ||
		len(s.Schedules) > 0 || len(s.MCPServers) > 0
}

// Reconcile registers the agent as a persona on its
// runtime.shared.gatewayRef AgentGateway (reconcileSharedFull). On
// delete, a finalizer de-registers it from that gateway — the same for
// every agent, since a gateway can outlive any one agent it hosts (see
// awSharedGatewayFinalizer). The gateway itself is a declarative
// resource the operator never creates or owns.
func (r *AgentWorkstationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var aw agentofficev1alpha1.AgentWorkstation
	if err := r.Get(ctx, req.NamespacedName, &aw); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// --- Deletion: run the de-register finalizer for shared agents. ---
	if !aw.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&aw, awSharedGatewayFinalizer) {
			if err := r.deregisterSharedAgent(ctx, &aw); err != nil {
				switch {
				case errors.Is(err, errGatewayNotReady) && everRegistered(&aw) && deregisterShouldWait(aw.DeletionTimestamp.Time, time.Now()):
					log.Info("gateway not ready on delete; waiting for it before de-registering", "aw", aw.Name)
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				case errors.Is(err, errGatewayNotReady):
					log.Info("gateway not ready on delete and nothing to wait for (never registered, or the grace period is over); removing the finalizer without de-registering",
						"aw", aw.Name, "grace", deregisterGrace.String())
				case errors.Is(err, errGatewayUnavailable):
					log.Info("gateway gone on delete; nothing to de-register", "aw", aw.Name)
				default:
					log.Error(err, "de-register from shared gateway failed; will retry", "aw", aw.Name)
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
			}
			// Tear down the agent's Mattermost presence (no-op if disabled).
			if err := r.cleanupMattermost(ctx, &aw); err != nil {
				log.Error(err, "mattermost cleanup failed (continuing)", "aw", aw.Name)
			}
			controllerutil.RemoveFinalizer(&aw, awSharedGatewayFinalizer)
			if err := r.Update(ctx, &aw); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// --- Ensure the de-register finalizer on EVERY AW. ---
	// All agents register a persona on a gateway, so all need to
	// de-register on delete (the gateway may outlive the agent — a
	// shared gateway, or a dedicated one others have joined).
	if !controllerutil.ContainsFinalizer(&aw, awSharedGatewayFinalizer) {
		controllerutil.AddFinalizer(&aw, awSharedGatewayFinalizer)
		if err := r.Update(ctx, &aw); err != nil {
			return ctrl.Result{}, err
		}
		// The Update re-enqueues; fall through and reconcile this pass too.
	}

	// Runtime — UNIFIED, ONE PATH. Every agent is a logical openclaw
	// persona registered on the AgentGateway named by its
	// runtime.shared.gatewayRef. The operator never mints or owns a
	// gateway: a "dedicated" agent simply has gatewayRef pointing at an
	// AgentGateway that its OWN gitops repo also declares (see the
	// scaffolder template), so there is no shared-vs-dedicated branch
	// here at all. reconcileSharedFull surfaces a clear status if the
	// referenced gateway isn't present yet and requeues.

	// Auto-provision the agent's Mattermost presence (user @<name> + #<name>
	// channel) so it's chat-reachable the moment it exists. Best-effort: a
	// Mattermost hiccup must never block the core agent reconcile.
	if err := r.reconcileMattermost(ctx, &aw); err != nil {
		log.Error(err, "mattermost provisioning failed (non-fatal)", "aw", aw.Name)
	}
	// spec.skillRefs (v1.7.68): one operator-managed SkillBinding per ref
	// that names a Skill in this namespace; the seed delivers the exact
	// set. Non-fatal — a binding hiccup must not block the agent.
	if err := r.reconcileSkillRefs(ctx, &aw); err != nil {
		log.Error(err, "skill refs reconcile failed (non-fatal)", "aw", aw.Name)
	}

	return r.reconcileShared(ctx, &aw)
}

// reconcileShared dispatches to the full implementation in
// agentworkstation_shared.go. Kept as a small wrapper to keep the
// dispatcher in this file readable.
func (r *AgentWorkstationReconciler) reconcileShared(ctx context.Context, aw *agentofficev1alpha1.AgentWorkstation) (ctrl.Result, error) {
	return r.reconcileSharedFull(ctx, aw)
}

// SetupWithManager wires the controller. Owns() handles the cascade —
// re-reconcile whenever an owned child changes. Watches() handles
// the cross-resource fan-out: when a SkillBinding or Skill that
// applies to this AW changes, we need to re-reconcile the AW so
// the workspace SKILL_*.md files stay in sync.
func (r *AgentWorkstationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Route is unstructured; register it as a generic owned source.
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "route.openshift.io", Version: "v1", Kind: "Route",
	})

	// SkillBinding fan-out: enqueue every AW the binding could
	// possibly apply to (direct subjects + selector matches). On
	// binding delete the same names get enqueued so the AW
	// reconciler removes the corresponding SKILL_*.md from the
	// workspace via the GC step.
	mapSkillBinding := func(ctx context.Context, obj client.Object) []reconcile.Request {
		sb, ok := obj.(*agentofficev1alpha1.SkillBinding)
		if !ok {
			return nil
		}
		seen := map[client.ObjectKey]struct{}{}
		for _, s := range sb.Spec.Subjects {
			if s.Kind != "AgentWorkstation" {
				continue
			}
			seen[client.ObjectKey{Namespace: sb.Namespace, Name: s.Name}] = struct{}{}
		}
		if sb.Spec.SubjectSelector != nil {
			ls := sb.Spec.SubjectSelector
			if len(ls.MatchLabels) > 0 || len(ls.MatchExpressions) > 0 {
				sel, err := metav1.LabelSelectorAsSelector(ls)
				if err == nil {
					var aws agentofficev1alpha1.AgentWorkstationList
					if err := r.List(ctx, &aws,
						client.InNamespace(sb.Namespace),
						client.MatchingLabelsSelector{Selector: sel},
					); err == nil {
						for _, aw := range aws.Items {
							seen[client.ObjectKey{Namespace: aw.Namespace, Name: aw.Name}] = struct{}{}
						}
					}
				}
			}
		}
		out := make([]reconcile.Request, 0, len(seen))
		for k := range seen {
			out = append(out, reconcile.Request{NamespacedName: k})
		}
		return out
	}

	// Skill fan-out: when a Skill changes, re-reconcile every AW
	// that's currently bound to it. Cheaper than re-resolving
	// every binding's subject set: just iterate the AWs whose
	// status references this skill. Walk SkillBindings and union
	// their applied lists for the matching skillRef.
	mapSkill := func(ctx context.Context, obj client.Object) []reconcile.Request {
		sk, ok := obj.(*agentofficev1alpha1.Skill)
		if !ok {
			return nil
		}
		// Catalog model: every AW in the Skill's namespace consumes the
		// whole local catalog (listAllCatalogSkills), so a Skill change
		// re-seeds every workspace in that namespace. The old mapping
		// routed only through SkillBindings — a catalog-model Skill CR
		// (no binding) fired this watch into the void, and an installed
		// mindifact never reached any agent until something else poked
		// the AW (found live 2026-08-25 on a seat workspace).
		var aws agentofficev1alpha1.AgentWorkstationList
		if err := r.List(ctx, &aws, client.InNamespace(sk.Namespace)); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(aws.Items))
		for i := range aws.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{
				Namespace: sk.Namespace, Name: aws.Items[i].Name,
			}})
		}
		return out
	}

	// KnowledgeBase fan-out: when a KB attached to a gateway
	// changes, every shared-runtime AW in that gateway needs a
	// fresh WIKI.md render. Find AWs by their
	// runtime.shared.gatewayRef matching this KB's gatewayRef.
	mapKB := func(ctx context.Context, obj client.Object) []reconcile.Request {
		kb, ok := obj.(*agentofficev1alpha1.KnowledgeBase)
		if !ok || kb.Spec.GatewayRef.Name == "" {
			return nil
		}
		var aws agentofficev1alpha1.AgentWorkstationList
		if err := r.List(ctx, &aws, client.InNamespace(kb.Namespace)); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0)
		for _, aw := range aws.Items {
			if effectiveGatewayRef(&aw) == kb.Spec.GatewayRef.Name {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{
					Namespace: aw.Namespace, Name: aw.Name,
				}})
			}
		}
		return out
	}

	// MCP credential Secret fan-out (v1.7.46): when a Secret named by
	// any spec.tools.mcpServers[].envFromSecret rotates (ESO refresh of
	// a Gitea OAuth2 access token, a GitHub App installation token),
	// re-reconcile the declaring AWs so reconcileMCPServers re-renders
	// the LITERAL header value into openclaw.json and the runtime
	// hot-reloads it. This is the config-delivery twin of the AG
	// reconciler's mapHooksSecretToGateways watch — that one recomputes
	// the pod template (env fallback), this one rewrites the config.
	// MCPServerRegistration fan-out (v1.7.69): a registration appearing,
	// changing or vanishing in a namespace re-reconciles every AW there, so
	// reconcileGatewayRegistrations can reload the gateway runtimes.
	mapRegistration := func(ctx context.Context, obj client.Object) []reconcile.Request {
		var aws agentofficev1alpha1.AgentWorkstationList
		if err := r.List(ctx, &aws, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(aws.Items))
		for i := range aws.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{
				Namespace: aws.Items[i].Namespace, Name: aws.Items[i].Name,
			}})
		}
		return out
	}
	mapCredentialSecret := func(ctx context.Context, obj client.Object) []reconcile.Request {
		sec, ok := obj.(*corev1.Secret)
		if !ok {
			return nil
		}
		var aws agentofficev1alpha1.AgentWorkstationList
		if err := r.List(ctx, &aws, client.InNamespace(sec.Namespace)); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0)
		for i := range aws.Items {
			aw := &aws.Items[i]
			if aw.Spec.Tools == nil {
				continue
			}
			for _, srv := range aw.Spec.Tools.MCPServers {
				if srv.EnvFromSecret == sec.Name {
					out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{
						Namespace: aw.Namespace, Name: aw.Name,
					}})
					break
				}
			}
		}
		return out
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&agentofficev1alpha1.AgentWorkstation{}, builder.WithPredicates(ignoreStatusOnlyUpdates())).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(route).
		Watches(&agentofficev1alpha1.SkillBinding{}, handler.EnqueueRequestsFromMapFunc(mapSkillBinding)).
		Watches(&agentofficev1alpha1.Skill{}, handler.EnqueueRequestsFromMapFunc(mapSkill)).
		Watches(&agentofficev1alpha1.KnowledgeBase{}, handler.EnqueueRequestsFromMapFunc(mapKB)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(mapCredentialSecret))
	// The Kuadrant MCP gateway CRD may be absent on a cluster without the
	// gateway; watch it only when the API is served.
	if _, err := mgr.GetRESTMapper().RESTMapping(schema.GroupKind{Group: mcpRegistrationGVK.Group, Kind: mcpRegistrationGVK.Kind}, mcpRegistrationGVK.Version); err == nil {
		reg := &unstructured.Unstructured{}
		reg.SetGroupVersionKind(mcpRegistrationGVK)
		b = b.Watches(reg, handler.EnqueueRequestsFromMapFunc(mapRegistration))
	}
	return b.Named("agentworkstation").Complete(r)
}
