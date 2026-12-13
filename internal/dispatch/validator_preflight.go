package dispatch

import (
	"fmt"
	"strings"
)

// PreflightIssue says why a validator cannot be launched, in terms an operator
// can act on. It names hosts, harness and model (already in every order) and
// never SSH addresses, config paths or credentials. Each Remedy is something
// the operator does; preflight never widens authority, overrides the model
// check or falls back to another validator on its own.
type PreflightIssue struct {
	Code   string
	Detail string
	Remedy string
}

func (i *PreflightIssue) Error() string {
	return fmt.Sprintf("validator unusable (%s): %s. Next: %s", i.Code, i.Detail, i.Remedy)
}

const (
	PreflightNoHost       = "no-validation-host"
	PreflightHostScope    = "host-outside-workspace"
	PreflightSameHost     = "same-host"
	PreflightModel        = "model-collision"
	PreflightOrchAuth     = "orchestrator-authority"
	PreflightOrchScope    = "orchestrator-scope"
	PreflightUnknownHost  = "unknown-host"
	PreflightWindowsHost  = "unsupported-host"
	preflightValidateHelp = "hev dispatch validate --help"
)

// preflightHosts is the part of the check that needs only config: it runs
// before any RPC so an unusable validator host fails closed with nothing launched.
func preflightHosts(c Config, source, target string) *PreflightIssue {
	if target == "" {
		return &PreflightIssue{PreflightNoHost, "no [validation].host is configured", "set [validation].host, or name one with `hev dispatch validate SOURCE/NAME --validator-host TARGET`"}
	}
	if err := c.SelectedWorkspace.RequireHost(target); err != nil {
		return &PreflightIssue{PreflightHostScope, fmt.Sprintf("validator host %q is outside the selected workspace", target), "pick a validator host that is a member of the workspace, or have the operator add it to the workspace"}
	}
	if source != "" {
		if err := c.SelectedWorkspace.RequireHost(source); err != nil {
			return &PreflightIssue{PreflightHostScope, fmt.Sprintf("source host %q is outside the selected workspace", source), "run validate from the workspace that owns the run"}
		}
	}
	h, ok := c.Hosts[target]
	if !ok {
		return &PreflightIssue{PreflightUnknownHost, fmt.Sprintf("validator host %q is not a configured dispatch host", target), "name a host listed by `hev dispatch hosts`"}
	}
	if h.OS == "windows" {
		return &PreflightIssue{PreflightWindowsHost, fmt.Sprintf("validator host %q is Windows, which validation does not support", target), "choose a Linux or macOS validator host"}
	}
	if source != "" {
		parent, ok := c.Hosts[source]
		if ok {
			same := source == target || (parent.Local && h.Local) || (parent.SSH != "" && parent.SSH == h.SSH)
			if same && !c.Validation.AllowSameHost {
				return &PreflightIssue{PreflightSameHost, fmt.Sprintf("validator host %q is the implementer's host", target), "choose a different validator host; same-host validation is an explicit operator opt-in ([validation].allow_same_host)"}
			}
		}
	}
	return nil
}

// preflightRun checks what depends on the implementation order: the model
// independence rule and, inside an orchestrator, its own authority and scope.
// It only reads. A refusal is final until the operator changes something.
func preflightRun(c Config, impl Order, target string, allow bool) *PreflightIssue {
	if err := CheckValidator(impl, c.Validation, allow); err != nil {
		if strings.Contains(err.Error(), "equals implementer") {
			return &PreflightIssue{PreflightModel, fmt.Sprintf("validator %s/%s is the same model as the implementer %s/%s", c.Validation.Harness, c.Validation.Model, impl.Harness, impl.Model),
				"configure [validation] with a different model (or harness) for an independent check; use --allow-same-model only as an explicit operator override, never by default"}
		}
		return &PreflightIssue{"invalid-validator", err.Error(), "fix [validation] in the dispatch config"}
	}
	id := currentOrchestratorIdentity()
	if id == "" {
		return nil
	}
	s, err := LoadOrchestrator(id)
	if err != nil {
		return nil // admission at the target reports an unreadable spec
	}
	authorized := false
	for _, a := range s.Authority {
		authorized = authorized || a == "validate"
	}
	if !authorized {
		return &PreflightIssue{PreflightOrchAuth, fmt.Sprintf("orchestrator %s lacks the validate authority", s.Name), "the operator must re-run the orchestrator with validate authority; it cannot grant itself"}
	}
	o := impl
	o.Host = target
	o.Swarm = swarmIdentity(s.Name)
	if !s.Includes(o) {
		return &PreflightIssue{PreflightOrchScope, fmt.Sprintf("orchestrator %s manages %q on its own scope only; the validator would run on %q, outside it", s.Name, impl.Name, target),
			fmt.Sprintf("operator admission is needed: add %s/%s to the orchestrator's manages scope, or validate by hand from a session that already has %s in scope. Without a validator the run stays usable and unvalidated (%s)", target, impl.Name, target, preflightValidateHelp)}
	}
	return nil
}

// preflightAdmission turns the source host's refusal to even show the run to an
// orchestrator (its repo or run is outside the manages scope, or the verb is
// not granted) into the same actionable form. Other errors pass through.
func preflightAdmission(err error, run string) error {
	if err == nil || currentOrchestratorIdentity() == "" {
		return err
	}
	switch msg := err.Error(); {
	case strings.Contains(msg, "outside manages scope"):
		return &PreflightIssue{PreflightOrchScope, fmt.Sprintf("the orchestrator is not admitted for run %q (its repo or run is outside the manages scope)", run), "operator admission is needed: add the run's repo or name to the orchestrator's manages scope; the orchestrator cannot widen itself"}
	case strings.Contains(msg, "lacks authority"):
		return &PreflightIssue{PreflightOrchAuth, "the orchestrator lacks an authority this step needs", "the operator must re-run the orchestrator with that authority"}
	}
	return err
}
