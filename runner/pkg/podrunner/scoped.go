package podrunner

import (
	"context"
	"fmt"

	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
	"github.com/nudgebee/nudgebee-agent/pkg/enrichers"
)

// ScopedActionName runs a script pod as a scoped identity
// (runner.scopedIdentities with allowScripts). It is a separate action, not a
// param of pod_script_run_enricher, so an agent that predates it answers
// "action not registered" instead of running the script as its own script
// account.
const ScopedActionName = "pod_script_run_scoped"

// ScopedIdentityParam names the scoped identity the script pod runs as.
const ScopedIdentityParam = "k8s_service_account"

// scopedRefusedParams are pod_script_run_enricher params a scoped script may
// not set: its pod always runs in the release namespace, with no Secret
// mounted, as the named identity.
var scopedRefusedParams = []string{"namespace", "secret", "cluster_access"}

// Scoped is what HandleScoped needs from the agent's identities.
type Scoped struct {
	// ServiceAccount returns the ServiceAccount of a declared scoped identity,
	// or an error for a name the agent does not have.
	ServiceAccount func(name string) (string, error)
	// AllowScripts are the identities a script pod may run as.
	AllowScripts map[string]struct{}
	// Mint mints a token for the identity and discards it. It checks that the
	// ServiceAccount exists and the runner may use it, before any pod exists.
	// It is not the authorization: Kubernetes does not check a pod's
	// serviceAccountName against the runner's token grant, so the declared
	// name plus AllowScripts are what decide.
	Mint func(ctx context.Context, name string) error
}

// HandleScoped executes one ScopedActionName request: the script runs in a
// pod in DefaultNamespace whose ServiceAccount is the named identity's, with
// its token mounted, the step's image, command and inline env_variables, and
// nothing from a Secret.
func (r *Runner) HandleScoped(ctx context.Context, params map[string]any) (any, error) {
	if r.Client == nil {
		return enrichers.ErrorResponse("podrunner: kubernetes client not configured", 500), nil
	}
	if r.Scoped == nil || r.Scoped.ServiceAccount == nil || r.Scoped.Mint == nil {
		return enrichers.ErrorResponse(ScopedActionName+": scoped identities are not set up on this agent (runner.scopedIdentities needs runner.splitIdentities)", 403), nil
	}
	raw, present := params[ScopedIdentityParam]
	name, ok := raw.(string)
	if !present || !ok || name == "" {
		return enrichers.ErrorResponse(fmt.Sprintf("%s: %s is required and must be a string", ScopedActionName, ScopedIdentityParam), 400), nil
	}
	for _, p := range scopedRefusedParams {
		if v, set := params[p]; set && v != nil && v != "" {
			return enrichers.ErrorResponse(fmt.Sprintf("%s: %s is not accepted: a scoped script pod runs in the agent's namespace as the identity, with no Secret mounted", ScopedActionName, p), 400), nil
		}
	}
	image, _ := params["image"].(string)
	command, _ := params["command"].(string)
	if image == "" {
		return enrichers.ErrorResponse(ScopedActionName+": image is required", 400), nil
	}
	if command == "" {
		return enrichers.ErrorResponse(ScopedActionName+": command is required", 400), nil
	}
	timeout, err := waitTimeout(params)
	if err != nil {
		return enrichers.ErrorResponse(fmt.Sprintf("%s: %v", ScopedActionName, err), 400), nil
	}
	sa, err := r.Scoped.ServiceAccount(name)
	if err != nil {
		return enrichers.ErrorResponse(fmt.Sprintf("%s: %v", ScopedActionName, err), 403), nil
	}
	if _, ok := r.Scoped.AllowScripts[name]; !ok {
		return enrichers.ErrorResponse(fmt.Sprintf("%s: scoped identity %q does not allow scripts (runner.scopedIdentities[].allowScripts)", ScopedActionName, name), 403), nil
	}
	if err := r.Scoped.Mint(ctx, name); err != nil {
		return enrichers.ErrorResponse(fmt.Sprintf("%s: %v", ScopedActionName, err), 403), nil
	}
	podName, _ := params["pod_name"].(string)
	return r.run(ctx, params, image, command, podName, r.DefaultNamespace, "", sa, true, timeout), nil
}

// ScopedHandler wires ScopedActionName. Register it as a relay-only action:
// never a light action, never from the task queue.
func ScopedHandler(r *Runner) dispatch.Handler {
	return r.HandleScoped
}
