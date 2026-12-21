package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FetchAgentProfile fetches the namespace's AgentProfile. A configured-but-
// absent profile is a misconfiguration and returns a NAMED error (#504): the
// callers refuse loudly instead of degrading to no-profile silently.
func FetchAgentProfile(ctx context.Context, cl client.Client, namespace, name string) (*v1alpha1.AgentProfile, error) {
	var p v1alpha1.AgentProfile
	if err := cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &p); err != nil {
		return nil, fmt.Errorf("get agentprofile %s/%s: %w", namespace, name, err)
	}
	return &p, nil
}

// ResolveModelWithProfile is the model precedence chain (ADR-0011
// amendment, "Materialization" ordering; the fleet precedence of
// 2026-10-25): profile windows first; when no window matches, the
// template's own resolution (its windows, then its base model); when
// that is empty too, the deployment's generic default
// (HARMOSTES_AGENT_MODEL, forwarded into the attempt Job by the
// dispatcher's env allowlist). A nil profile is the inert default — the
// spec decides alone, byte-identical to the pre-profile behavior.
//
// The worker must apply the result to wf.Spec.Agent.Model BEFORE the
// graph compiles and the session meta is built: the pin-once contract
// (#494) is that pi args, node config, session metadata and the agent
// label all carry the SAME model. An empty result is legitimate only
// when every tier is empty (pi's built-in default applies; nothing
// invented here) — a windowed profile that does not match the clock
// must land on the generic default, never on empty (#1142: the prod
// profile's single 22:00–08:00 Asia/Shanghai window left every agent
// run outside it with an empty model, and the provider answered an
// empty completion).
func ResolveModelWithProfile(p *v1alpha1.AgentProfile, wf *v1alpha1.Workflow, now time.Time, getenv func(string) string) string {
	if p != nil {
		if m := p.Spec.ResolveModel(now); m != "" {
			return m
		}
	}
	if m := wf.Spec.Agent.ResolveModel(now); m != "" {
		return m
	}
	if getenv != nil {
		return getenv("HARMOSTES_AGENT_MODEL")
	}
	return ""
}
