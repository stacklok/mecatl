package modelexec_test

import (
	"testing"

	"github.com/stacklok/mecatl/kernel/modelexec"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
)

// policyInvoker is an Invoker that is also a ModelPolicy. The embedded nil
// Invoker is never called.
type policyInvoker struct{ modelexec.Invoker }

func (policyInvoker) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	return b, nil
}

func (policyInvoker) ReplayParameters(session.ModelBindingView, []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	return modelrequestformat.ParametersV1{}, nil
}

// plainInvoker exposes no policy and no Unwrap.
type plainInvoker struct{ modelexec.Invoker }

// unwrapInvoker is a decorator exposing Unwrap; inner may be nil or itself.
type unwrapInvoker struct {
	modelexec.Invoker
	inner modelexec.Invoker
}

func (u *unwrapInvoker) Unwrap() modelexec.Invoker { return u.inner }

// chain wraps inner in hops transparent decorators.
func chain(inner modelexec.Invoker, hops int) modelexec.Invoker {
	for range hops {
		inner = &unwrapInvoker{inner: inner}
	}
	return inner
}

func TestPolicyOf(t *testing.T) {
	policy := &policyInvoker{}
	cyclic := &unwrapInvoker{}
	cyclic.inner = cyclic

	for _, tc := range []struct {
		name string
		inv  modelexec.Invoker
		want modelexec.ModelPolicy
	}{
		{"nil", nil, nil},
		{"direct", policy, policy},
		{"no_policy", plainInvoker{}, nil},
		{"one_hop", chain(policy, 1), policy},
		{"multi_hop", chain(policy, 5), policy},
		{"max_hops_found", chain(policy, 16), policy},
		{"over_max_hops_nil", chain(policy, 17), nil},
		{"chain_without_policy", chain(plainInvoker{}, 3), nil},
		{"nil_inner", chain(nil, 2), nil},
		{"cyclic", cyclic, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelexec.PolicyOf(tc.inv); got != tc.want {
				t.Fatalf("PolicyOf() = %v, want %v", got, tc.want)
			}
		})
	}
}

// routingInvoker is a ModelPolicy that also exposes Unwrap; PolicyOf must stop
// at it rather than reach the inner policy.
type routingInvoker struct {
	policyInvoker
	inner modelexec.Invoker
}

func (r *routingInvoker) Unwrap() modelexec.Invoker { return r.inner }

func TestPolicyOfStopsAtOutermostPolicy(t *testing.T) {
	outer := &routingInvoker{inner: &policyInvoker{}}
	if got := modelexec.PolicyOf(chain(outer, 2)); got != modelexec.ModelPolicy(outer) {
		t.Fatalf("PolicyOf() = %v, want outermost policy", got)
	}
}
