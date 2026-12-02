// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package localbundle is the LocalBundle authorization backend. It evaluates
// Cedar policy from policies.cedar, roles.json and authorization.yaml, which
// the deployer mounts, usually from a ConfigMap. An authorization.yaml that
// grants roles by claim and by service account:
//
//	apiVersion: auth.nvke.nvidia.com/v1alpha1
//	kind: AuthorizationConfiguration
//	issuers:
//	  keycloak:
//	    claims:
//	      - {name: groups, value: readers, grants: [reader]}
//	  cluster-sa:
//	    serviceAccounts:
//	      - {namespace: nvke-ops, name: fleet, grants: [admin]}
//
// An API with tenants also gives issuers a tenant source and operator status,
// and names the operators' tenant. Options.RoleOnly refuses these keys:
//
//	operatorTenant: nca-0000000000000000
//	issuers:
//	  keycloak:
//	    tenant: {claim: organization}
//	  cluster-sa:
//	    tenant: {fixed: nca-0000000000000000}
//	    operators: true
//
// The actions are the API's actions, from Options.Actions. A caller holds the
// roles of every claim and service account mapping it matches. A caller from
// an issuer with no tenant source has no tenant, and reaches only global
// resources. A caller from an issuer authorization.yaml doesn't list has no
// tenant and no roles. A caller in the operator tenant is an operator if its
// issuer sets operators, and is refused as an impostor otherwise.
package localbundle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/auth/authz"
)

// The Cedar names a policy uses. Every entity type is in the NVKE namespace:
// a Resource of Type "Cluster" has the entity type NVKE::Cluster.
const (
	namespace     = "NVKE"
	principalType = namespace + "::Principal"
	actionType    = namespace + "::Action"
	roleType      = namespace + "::Role"

	// contextIssuer is the one attribute of the Cedar context: the name of
	// the caller's issuer in the authN config.
	contextIssuer = "issuer"
)

// Options configures a LocalBundle.
type Options struct {
	// Dir holds the bundle files: policies.cedar, roles.json and
	// authorization.yaml. A mounted ConfigMap changes them all at once. A
	// plain directory must be changed the same way, or a reload can load
	// files from two versions.
	Dir string

	// Issuers are the issuer names in the authN config. The load fails if
	// authorization.yaml names any other issuer, because no caller would
	// come from it.
	Issuers []string

	// Actions are the actions the API asks about. The bundle has one Cedar
	// action for each, with no action groups. The load fails if a policy
	// names any other action, and Authorize returns an error for one.
	Actions []string

	// ResourceTypes are the types of the resources the API asks about, such
	// as "Cluster" and "Collection". A policy may name only these, the
	// principal, actions and roles, so a misspelled type can't make a forbid
	// silently never apply.
	ResourceTypes []string

	// RoleOnly refuses the tenancy keys in authorization.yaml when set:
	// operatorTenant, and an issuer's tenant and operators. Set it for an API that decides by
	// role alone, where a tenant or operator status would change a decision.
	RoleOnly bool
}

// LocalBundle is a backend that evaluates the live bundle. Reload replaces the
// live bundle with a new load that passes every check. It is safe for
// concurrent use.
type LocalBundle struct {
	opts Options
	live atomic.Pointer[bundle]

	// reloading serializes reloads, so a slower load can't replace a newer
	// one.
	reloading sync.Mutex
}

var _ authz.Authorizer = (*LocalBundle)(nil)

// New loads and checks the bundle in opts.Dir. Unless a file can't be read
// or parsed, the error reports every problem found. New copies opts' slices,
// so a later change to them doesn't change the LocalBundle.
func New(opts Options) (*LocalBundle, error) {
	opts.Issuers = slices.Clone(opts.Issuers)
	opts.Actions = slices.Clone(opts.Actions)
	opts.ResourceTypes = slices.Clone(opts.ResourceTypes)
	if len(opts.Actions) == 0 || len(opts.ResourceTypes) == 0 {
		return nil, errors.New("the API's actions and resource types must both be set")
	}
	for _, t := range opts.ResourceTypes {
		if t == "" || slices.Contains([]string{principalType, actionType, roleType}, namespace+"::"+t) {
			return nil, fmt.Errorf("resource type %q is empty or names the principal, an action or a role", t)
		}
	}
	b, err := load(opts)
	if err != nil {
		return nil, err
	}
	lb := &LocalBundle{opts: opts}
	lb.live.Store(b)
	return lb, nil
}

// Reload loads the bundle again. If the new load passes every check, it
// replaces the live bundle; otherwise the live bundle stays. It reports
// whether the bundle's files changed. An API calls it on an interval and on
// demand.
func (lb *LocalBundle) Reload() (bool, error) {
	if lb == nil {
		return false, errors.New("no bundle is loaded")
	}
	lb.reloading.Lock()
	defer lb.reloading.Unlock()

	b, err := load(lb.opts)
	if err != nil {
		return false, err
	}
	return lb.live.Swap(b).hash != b.hash, nil
}

// Name returns "localBundle".
func (*LocalBundle) Name() string { return "localBundle" }

// Ready reports whether a bundle is loaded.
func (lb *LocalBundle) Ready(context.Context) error {
	_, err := lb.bundle()
	return err
}

// bundle returns the live bundle, or an error when none is loaded.
func (lb *LocalBundle) bundle() (*bundle, error) {
	if lb == nil {
		return nil, errors.New("no bundle is loaded")
	}
	b := lb.live.Load()
	if b == nil {
		return nil, errors.New("no bundle is loaded")
	}
	return b, nil
}

// Authorize finds the caller's tenant and operator status as
// authorization.yaml says, refuses an impostor, runs the isolation check,
// grants roles from authorization.yaml, then evaluates the policies.
func (lb *LocalBundle) Authorize(_ context.Context, q authz.Query) (authz.Decision, error) {
	b, err := lb.bundle()
	if err != nil {
		return authz.Decision{}, err
	}
	if err := q.Validate(); err != nil {
		return authz.Decision{}, err
	}
	caller, refusal := b.config.callerOf(q.Principal)
	if refusal == "" {
		refusal = authz.CheckIsolation(caller, q.Resource)
	}
	// A refusal here has no Reasons, because no policy decided it.
	if refusal != "" {
		return authz.Decision{Outcome: refusal, Caller: caller}, nil
	}
	d, err := b.decide(q, b.config.rolesFor(q.Principal))
	d.Caller = caller
	return d, err
}

// ResolveCaller derives trusted tenancy without authorizing access.
// Every operation must still pass Client.Check before accessing its resource.
func (lb *LocalBundle) ResolveCaller(principal authn.Principal) (authz.Caller, error) {
	b, err := lb.bundle()
	if err != nil {
		return authz.Caller{}, err
	}
	caller, refusal := b.config.callerOf(principal)
	if refusal != "" {
		return authz.Caller{}, authz.ErrDenied
	}
	if caller.Tenant != "" && authz.CheckTenantID(caller.Tenant) != nil {
		return authz.Caller{}, authz.ErrNoTenant
	}
	return caller, nil
}

// decide evaluates q against the policies, with the principal holding roles.
func (b *bundle) decide(q authz.Query, roles []types.EntityUID) (authz.Decision, error) {
	if !slices.Contains(b.resourceTypes, q.Resource.Type) {
		return authz.Decision{}, fmt.Errorf("resource type %q isn't one of the API's resource types", q.Resource.Type)
	}
	if !slices.Contains(b.actions, q.Action) {
		return authz.Decision{}, fmt.Errorf("action %q isn't one of the API's actions", q.Action)
	}
	action := types.NewEntityUID(actionType, types.String(q.Action))

	principal := types.NewEntityUID(principalType, types.String(q.Principal.Subject))
	resource := types.NewEntityUID(types.EntityType(namespace+"::"+q.Resource.Type), types.String(q.Resource.ID))
	request := cedar.Request{
		Principal: principal,
		Action:    action,
		Resource:  resource,
		Context:   types.NewRecord(types.RecordMap{contextIssuer: types.String(q.Principal.IssuerName)}),
	}
	view := requestEntities{
		stored:    b.entities,
		principal: types.Entity{UID: principal, Parents: types.NewEntityUIDSet(roles...), Attributes: types.NewRecord(nil)},
		resource:  types.Entity{UID: resource, Parents: types.NewEntityUIDSet(), Attributes: types.NewRecord(nil)},
	}
	decision, diagnostic := cedar.Authorize(b.policies, view, request)

	// Cedar skips a policy whose condition errors. An allow beside an error
	// may be one a skipped forbid would have stopped. A deny stays a deny.
	if decision == cedar.Allow && len(diagnostic.Errors) > 0 {
		msgs := make([]string, 0, len(diagnostic.Errors))
		for _, e := range diagnostic.Errors {
			msgs = append(msgs, fmt.Sprintf("policy %s failed to evaluate: %s", b.policyName(e.PolicyID), e.Message))
		}
		slices.Sort(msgs)
		return authz.Decision{}, errors.New(strings.Join(msgs, "\n"))
	}
	d := authz.Decision{Outcome: authz.OutcomeDeny}
	if decision == cedar.Allow {
		d.Outcome = authz.OutcomeAllow
	}
	for _, reason := range diagnostic.Reasons {
		d.Reasons = append(d.Reasons, b.policyName(reason.PolicyID))
	}
	slices.Sort(d.Reasons)
	return d, nil
}

// requestEntities is the stored entities plus the request's principal and
// resource, without copying the stored map, which every request shares.
// Neither can replace a stored entity: stored entities are actions and roles,
// and the resource type can be neither.
type requestEntities struct {
	stored    types.EntityMap
	principal types.Entity
	resource  types.Entity
}

// Get returns the request's principal or resource, and looks up any other
// entity in the bundle.
func (e requestEntities) Get(uid types.EntityUID) (types.Entity, bool) {
	switch uid {
	case e.principal.UID:
		return e.principal, true
	case e.resource.UID:
		return e.resource, true
	default:
		return e.stored.Get(uid)
	}
}
