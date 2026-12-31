// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/authzresource"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permobject"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// maxHierarchyDepth is a backstop, not a policy. The hierarchy is deliberately
// unbounded in depth (#800 decision 6) and per-climb cycle detection already
// terminates every walk; this only stops a pathological chain from turning one
// authorization decision into unbounded database work.
const maxHierarchyDepth = 64

// climber tracks one resource's walk up the hierarchy. ops maps an operation
// the CALLER asked about to the operation to look for at the node currently
// under examination — the two drift apart as the walk translates through each
// level's mapping ("modify" on a table becomes "resource_manage" on its
// catalog), and the caller's spelling is what the answer must be keyed by.
type climber struct {
	origin   ResourceRef
	node     ResourceRef
	ops      map[string]string
	fallback map[string]Evaluation
	visited  map[ResourceRef]bool
}

// climb resolves, for a batch of resources, which of the still-missing
// operations the accessor holds through an ancestor.
//
// decide answers the structured local result for each op on this one node.
// Passing it in lets the single-decision and list-page paths share one walk:
// they must never disagree about inheritance, and the only way to guarantee
// that is for them to run the same code.
//
// The returned map contains only inherited allow or deny decisions. Resources
// with no parent conclusion are absent, so the caller can apply the child's
// deferred wildcard allow or the effective default deny.
func (en *Enforcer) climb(
	decide func(ResourceRef, []string) (map[string]Evaluation, error),
	want map[ResourceRef][]string,
) (map[ResourceRef]map[string]Evaluation, error) {
	if en.db == nil || len(want) == 0 {
		return nil, nil
	}
	active := make([]*climber, 0, len(want))
	for r, ops := range want {
		if len(ops) == 0 {
			continue
		}
		pending := make(map[string]string, len(ops))
		for _, op := range ops {
			pending[op] = op // at the resource itself, no translation has happened yet
		}
		active = append(active, &climber{
			origin: r, node: r, ops: pending, fallback: map[string]Evaluation{},
			visited: map[ResourceRef]bool{r: true},
		})
	}

	found := map[ResourceRef]map[string]Evaluation{}
	resolveFallback := func(c *climber, asked string) {
		fallback, ok := c.fallback[asked]
		if !ok {
			return
		}
		if found[c.origin] == nil {
			found[c.origin] = map[string]Evaluation{}
		}
		fallback.Scope = ScopeEffective
		fallback.Basis = BasisInherited
		found[c.origin][asked] = fallback
	}
	for level := 0; len(active) > 0 && level < maxHierarchyDepth; level++ {
		// The operation mapping is consulted BEFORE the ownership rows, and the
		// order matters for cost: a type that inherits nothing (every type but
		// one, today) is dismissed by a single indexed lookup on the operations
		// table, so a denied check on an unrelated resource never touches the
		// ownership table at all.
		opMaps := map[string]map[string]string{}
		for _, c := range active {
			if _, done := opMaps[c.node.Type]; done {
				continue
			}
			m, err := en.parentOpMap(c.node.Type)
			if err != nil {
				return nil, err
			}
			opMaps[c.node.Type] = m
		}
		inheriting := make([]*climber, 0, len(active))
		for _, c := range active {
			mapping := opMaps[c.node.Type]
			for asked, here := range c.ops {
				if mapping[here] == "" {
					resolveFallback(c, asked)
					delete(c.ops, asked)
				}
			}
			if len(c.ops) > 0 {
				inheriting = append(inheriting, c)
			}
		}
		active = inheriting
		if len(active) == 0 {
			break
		}
		parents, err := en.parentsOf(active)
		if err != nil {
			return nil, err
		}

		// Two resources under the same catalog asking about the same operations
		// are one decision, not two. On a list page that is the common case.
		verdicts := map[string]map[string]Evaluation{}
		next := make([]*climber, 0, len(active))
		for _, c := range active {
			parent, ok := parents[c.node]
			if !ok {
				for asked := range c.ops {
					resolveFallback(c, asked)
				}
				continue // top of the chain: nothing above to inherit from
			}
			if c.visited[parent] {
				// Only reachable if a type may nest in itself and the pushed rows
				// form a loop. Stop this climb and say so — silently returning
				// "not allowed" would make a data problem look like a policy one.
				slog.Warn("resource hierarchy has a cycle; stopping the climb",
					"origin_type", c.origin.Type, "origin_id", c.origin.ID,
					"repeated_type", parent.Type, "repeated_id", parent.ID)
				for asked := range c.ops {
					resolveFallback(c, asked)
				}
				continue
			}
			translated := map[string]string{}
			mapping := opMaps[c.node.Type]
			for asked, here := range c.ops {
				// No mapping entry means the operation stops here. Default is NOT
				// to inherit by the same name: a missing entry then costs a
				// permission, while same-name inheritance would grant one — and
				// "modify" means different things on a table and on its catalog.
				if up, ok := mapping[here]; ok && up != "" {
					translated[asked] = up
				}
			}
			if len(translated) == 0 {
				continue
			}

			ask := distinctSorted(translated)
			key := parent.Type + "\x00" + parent.ID + "\x00" + strings.Join(ask, "\x00")
			decisions, cached := verdicts[key]
			if !cached {
				decisions, err = decide(parent, ask)
				if err != nil {
					return nil, err
				}
				verdicts[key] = decisions
			}
			for asked, up := range translated {
				decision := decisions[up]
				switch {
				case decision.Decision == DecisionDeny:
					if found[c.origin] == nil {
						found[c.origin] = map[string]Evaluation{}
					}
					decision.Scope = ScopeEffective
					decision.Basis = BasisInherited
					found[c.origin][asked] = decision
					delete(translated, asked)
				case decision.Decision == DecisionAllow && decision.Basis != BasisWildcard:
					if found[c.origin] == nil {
						found[c.origin] = map[string]Evaluation{}
					}
					decision.Scope = ScopeEffective
					decision.Basis = BasisInherited
					found[c.origin][asked] = decision
					delete(translated, asked)
				case decision.Decision == DecisionAllow && decision.Basis == BasisWildcard:
					// The parent's wildcard allow is itself behind the parent's
					// parent. Remember it only as a fallback while climbing on.
					c.fallback[asked] = decision
				}
			}
			if len(translated) == 0 {
				continue // everything this resource still wanted was answered here
			}
			c.node, c.ops = parent, translated
			c.visited[parent] = true
			next = append(next, c)
		}
		active = next
	}
	if len(active) > 0 {
		slog.Warn("resource hierarchy climb hit the depth backstop; deeper ancestors were not consulted",
			"depth", maxHierarchyDepth, "unfinished", len(active))
	}
	return found, nil
}

// localDecisionsWithIndex is the single batched local layer. It intentionally
// has no scope switch: callers cannot accidentally turn a local answer into a
// final authorization result by changing an argument.
func (en *Enforcer) localDecisionsWithIndex(ctx context.Context, accessorID string, idx *grantIndex,
	want map[ResourceRef][]string) (map[ResourceRef]map[string]Evaluation, error) {
	local := make(map[ResourceRef]map[string]Evaluation, len(want))
	for resource, ops := range want {
		decisions, err := en.localDecisions(ctx, accessorID, idx, resource, ops)
		if err != nil {
			return nil, err
		}
		local[resource] = decisions
	}
	return local, nil
}

// baseEffectiveDecisionsWithIndex resolves local rules, trusted parents and
// default deny. It is an internal calculation layer, not the business answer:
// operationDecisionsWithIndex is the only final batch entry point.
func (en *Enforcer) baseEffectiveDecisionsWithIndex(ctx context.Context, accessorID string, idx *grantIndex,
	want map[ResourceRef][]string) (map[ResourceRef]map[string]Evaluation, error) {
	local, err := en.localDecisionsWithIndex(ctx, accessorID, idx, want)
	if err != nil {
		return nil, err
	}

	missing := map[ResourceRef][]string{}
	for resource, ops := range want {
		for _, op := range ops {
			d := local[resource][op]
			if d.Decision == DecisionNone || (d.Decision == DecisionAllow && d.Basis == BasisWildcard) {
				missing[resource] = append(missing[resource], op)
			}
		}
	}
	inherited, err := en.climb(func(node ResourceRef, ops []string) (map[string]Evaluation, error) {
		return en.localDecisions(ctx, accessorID, idx, node, ops)
	}, missing)
	if err != nil {
		return nil, err
	}

	out := make(map[ResourceRef]map[string]Evaluation, len(want))
	for resource, ops := range want {
		out[resource] = make(map[string]Evaluation, len(ops))
		for _, op := range ops {
			parentDecision, inheritedOK := inherited[resource][op]
			out[resource][op] = resolveEffective(local[resource][op], parentDecision, inheritedOK)
		}
	}
	return out, nil
}

// derivedDecisionsWithIndex calculates child-to-parent operations declared by
// DerivedToOperationID. A source qualifies only when the requested accessor
// has an independent direct allow on that exact child instance. In particular,
// hierarchy fallback, wildcard rules and super-admin access cannot manufacture
// a parent operation.
type derivedRule struct {
	childType string
	childOp   string
	parentOp  string
}

// derivedSourceIDs narrows a child-to-parent derivation to resource instances
// that have a possible independent direct Core allow. Derived decisions must
// eventually call localDecisions to retain deny and provenance semantics, but
// querying every child of every requested parent before that decision turns a
// catalog list into work proportional to all resources in those catalogs.
//
// Object wildcards intentionally do not appear in idx.exact, and bundles are
// excluded because their local basis is Bundle rather than Direct. ActAll is an
// exact-instance grant for every operation and therefore remains a candidate.
func derivedSourceIDs(idx *grantIndex, rules []derivedRule) map[string]map[string][]string {
	required := map[string]map[string]struct{}{}
	for _, rule := range rules {
		if required[rule.childType] == nil {
			required[rule.childType] = map[string]struct{}{}
		}
		required[rule.childType][rule.childOp] = struct{}{}
	}

	ids := map[string]map[string]map[string]struct{}{}
	for object, grants := range idx.exact {
		resourceType, resourceID, ok := strings.Cut(object, ":")
		if !ok || resourceType == "" || resourceID == "" {
			continue
		}
		operations := required[resourceType]
		if len(operations) == 0 {
			continue
		}
		for operation := range operations {
			for _, grant := range grants {
				if grant.source == PolicySourceCommunityBundle || grant.effect == EffectDeny ||
					(grant.act != ActAll && grant.act != operation) {
					continue
				}
				if ids[resourceType] == nil {
					ids[resourceType] = map[string]map[string]struct{}{}
				}
				if ids[resourceType][operation] == nil {
					ids[resourceType][operation] = map[string]struct{}{}
				}
				ids[resourceType][operation][resourceID] = struct{}{}
				break
			}
		}
	}

	out := map[string]map[string][]string{}
	for resourceType, byOperation := range ids {
		out[resourceType] = map[string][]string{}
		for operation, resourceIDs := range byOperation {
			out[resourceType][operation] = make([]string, 0, len(resourceIDs))
			for resourceID := range resourceIDs {
				out[resourceType][operation] = append(out[resourceType][operation], resourceID)
			}
			sort.Strings(out[resourceType][operation])
		}
	}
	return out
}

// derivedCandidateIDs combines the finite direct Core grant set with exact
// candidates supplied by the optional Enterprise object-rule provider. Both
// are only candidate sets: localDecisionsWithIndex remains the authority for
// the final allow/deny result and its provenance.
func derivedCandidateIDs(ctx context.Context, accessorID string, idx *grantIndex,
	rules []derivedRule) (map[string]map[string][]string, error) {
	ids := map[string]map[string]map[string]struct{}{}
	for resourceType, byOperation := range derivedSourceIDs(idx, rules) {
		ids[resourceType] = map[string]map[string]struct{}{}
		for operation, resourceIDs := range byOperation {
			ids[resourceType][operation] = map[string]struct{}{}
			for _, resourceID := range resourceIDs {
				ids[resourceType][operation][resourceID] = struct{}{}
			}
		}
	}

	required := map[string]map[string]struct{}{}
	for _, rule := range rules {
		if required[rule.childType] == nil {
			required[rule.childType] = map[string]struct{}{}
		}
		required[rule.childType][rule.childOp] = struct{}{}
	}
	for resourceType, operations := range required {
		for operation := range operations {
			resourceIDs, err := permobject.DirectResourceIDs(ctx, permobject.DirectResourceIDsRequest{
				AccessorID: accessorID, AccessorIDs: append([]string(nil), idx.subjects...),
				ResourceType: resourceType, Op: operation,
			})
			if err != nil {
				return nil, err
			}
			if len(resourceIDs) == 0 {
				continue
			}
			if ids[resourceType] == nil {
				ids[resourceType] = map[string]map[string]struct{}{}
			}
			if ids[resourceType][operation] == nil {
				ids[resourceType][operation] = map[string]struct{}{}
			}
			for _, resourceID := range resourceIDs {
				if resourceID != "" {
					ids[resourceType][operation][resourceID] = struct{}{}
				}
			}
		}
	}

	out := map[string]map[string][]string{}
	for resourceType, byOperation := range ids {
		out[resourceType] = map[string][]string{}
		for operation, resourceIDs := range byOperation {
			for resourceID := range resourceIDs {
				out[resourceType][operation] = append(out[resourceType][operation], resourceID)
			}
			sort.Strings(out[resourceType][operation])
		}
	}
	return out, nil
}

// derivedRulesByParent reads the same registry snapshot as other metadata consumers.
func (en *Enforcer) derivedRulesByParent(ctx context.Context) (map[string][]derivedRule, error) {
	return en.Registry().derivedRules(ctx)
}

// PrimeDerivedRules is retained for existing bootstrap callers. It now primes
// the complete static registry, including derivations, before serving requests.
func (en *Enforcer) PrimeDerivedRules(ctx context.Context) error {
	return en.InitializeRegistry(ctx)
}

func (en *Enforcer) derivedDecisionsWithIndex(ctx context.Context, accessorID string, idx *grantIndex,
	want map[ResourceRef][]string, validateProvenance bool) (map[ResourceRef]map[string]Evaluation, error) {
	if en.db == nil || idx.superAdmin || len(want) == 0 {
		return nil, nil
	}
	wanted := make(map[string]map[string]bool)
	for resource, operations := range want {
		for _, operation := range operations {
			if wanted[resource.Type] == nil {
				wanted[resource.Type] = map[string]bool{}
			}
			wanted[resource.Type][operation] = true
		}
	}

	allRules, err := en.derivedRulesByParent(ctx)
	if err != nil {
		return nil, err
	}
	rulesByParent := map[string][]derivedRule{}
	for parentType, rules := range allRules {
		for _, rule := range rules {
			if !wanted[parentType][rule.parentOp] {
				continue
			}
			rulesByParent[parentType] = append(rulesByParent[parentType], rule)
		}
	}
	if len(rulesByParent) == 0 {
		return nil, nil
	}
	// Direct Core grants and optional Enterprise exact-object rules provide the
	// finite candidate set. Do this before reading resource_parents so a request
	// for many catalogs does not first materialize every child below them.
	candidateIDsByTypeAndOperation := map[string]map[string][]string{}
	for _, rules := range rulesByParent {
		for _, rule := range rules {
			if rule.childType == "object_type" {
				if err := en.loadAutomaticBase(ctx, accessorID, idx, nil); err != nil {
					return nil, err
				}
				break
			}
		}
		candidates, err := derivedCandidateIDs(ctx, accessorID, idx, rules)
		if err != nil {
			return nil, err
		}
		for resourceType, byOperation := range candidates {
			if candidateIDsByTypeAndOperation[resourceType] == nil {
				candidateIDsByTypeAndOperation[resourceType] = map[string][]string{}
			}
			for operation, resourceIDs := range byOperation {
				candidateIDsByTypeAndOperation[resourceType][operation] = append(
					candidateIDsByTypeAndOperation[resourceType][operation], resourceIDs...)
			}
		}
	}

	sourceWant := map[ResourceRef][]string{}
	type binding struct {
		source   ResourceRef
		target   ResourceRef
		sourceOp string
		targetOp string
	}
	bindings := make([]binding, 0)
	for parentType, rules := range rulesByParent {
		parentIDs := make([]string, 0)
		for resource := range want {
			if resource.Type == parentType {
				parentIDs = append(parentIDs, resource.ID)
			}
		}
		if len(parentIDs) == 0 {
			continue
		}
		for _, rule := range rules {
			candidateIDs := candidateIDsByTypeAndOperation[rule.childType][rule.childOp]
			if len(candidateIDs) == 0 {
				continue
			}
			for start := 0; start < len(candidateIDs); start += childIDChunk {
				end := min(start+childIDChunk, len(candidateIDs))
				var parents []model.ResourceParent
				if err := en.db.WithContext(ctx).
					Where("parent_type_id = ? AND parent_id IN ? AND resource_type_id = ? AND resource_id IN ?",
						parentType, parentIDs, rule.childType, candidateIDs[start:end]).
					Find(&parents).Error; err != nil {
					return nil, err
				}
				for _, parent := range parents {
					source := ResourceRef{Type: parent.ResourceTypeID, ID: parent.ResourceID}
					target := ResourceRef{Type: parent.ParentTypeID, ID: parent.ParentID}
					sourceWant[source] = append(sourceWant[source], rule.childOp)
					bindings = append(bindings, binding{
						source: source, target: target, sourceOp: rule.childOp, targetOp: rule.parentOp,
					})
				}
			}
		}
	}
	if len(sourceWant) == 0 {
		return nil, nil
	}
	for source, operations := range sourceWant {
		unique := make(map[string]string, len(operations))
		for _, operation := range operations {
			unique[operation] = operation
		}
		sourceWant[source] = distinctSorted(unique)
	}
	local, err := en.localDecisionsWithIndex(ctx, accessorID, idx, sourceWant)
	if err != nil {
		return nil, err
	}
	if validateProvenance {
		if err := en.applyManagedProxyProvenanceToBatch(ctx, accessorID, local); err != nil {
			return nil, err
		}
	}
	out := map[ResourceRef]map[string]Evaluation{}
	for _, binding := range bindings {
		decision := local[binding.source][binding.sourceOp]
		if !decision.Allowed() || decision.Basis != BasisDirect {
			continue
		}
		if out[binding.target] == nil {
			out[binding.target] = map[string]Evaluation{}
		}
		out[binding.target][binding.targetOp] = Evaluation{
			Scope: ScopeEffective, Decision: DecisionAllow, Basis: BasisDerived,
		}
	}
	return out, nil
}

// operationDecisionsWithIndex is the sole final batch decision layer used by
// checks, AllowedOps and resource filtering. Operation requirements constrain
// authorization writes; they do not change the decision for a saved grant.
func (en *Enforcer) operationDecisionsWithIndex(ctx context.Context, accessorID string, idx *grantIndex,
	want map[ResourceRef][]string, validateProvenance bool) (map[ResourceRef]map[string]Evaluation, error) {
	// A paid resource type below its edition (#2512) is answered here, before any
	// policy is read, so super administrators and every entry point above get the
	// same default deny an ungranted resource gets.
	want, unentitled := splitUnentitled(want)
	var objectRefs []string
	for resource := range want {
		if resource.Type == "object_type" {
			objectRefs = append(objectRefs, resource.ID)
		}
	}
	if len(objectRefs) > 0 {
		if err := en.loadAutomaticBase(ctx, accessorID, idx, objectRefs); err != nil {
			return nil, err
		}
	}
	base, err := en.baseEffectiveDecisionsWithIndex(ctx, accessorID, idx, want)
	if err != nil {
		return nil, err
	}
	if validateProvenance {
		if err := en.applyManagedProxyProvenanceToBatch(ctx, accessorID, base); err != nil {
			return nil, err
		}
	}
	derived, err := en.derivedDecisionsWithIndex(ctx, accessorID, idx, want, validateProvenance)
	if err != nil {
		return nil, err
	}
	for resource, operations := range derived {
		for operation, decision := range operations {
			if base[resource][operation].Basis == BasisDefault {
				base[resource][operation] = decision
			}
		}
	}

	out := make(map[ResourceRef]map[string]Evaluation, len(want)+len(unentitled))
	for resource, operations := range want {
		out[resource] = make(map[string]Evaluation, len(operations))
		for _, operation := range operations {
			out[resource][operation] = base[resource][operation]
		}
	}
	for resource, operations := range unentitled {
		out[resource] = make(map[string]Evaluation, len(operations))
		for _, operation := range operations {
			out[resource][operation] = defaultDeny()
		}
	}
	return out, nil
}

// splitUnentitled moves the resources of paid types the licence in force does
// not reach out of want. Answering them as default deny makes an under-licensed
// type indistinguishable from one nobody was granted.
func splitUnentitled(want map[ResourceRef][]string) (entitled, unentitled map[ResourceRef][]string) {
	for resource := range want {
		if !authzresource.Entitled(resource.Type) {
			entitled = make(map[ResourceRef][]string, len(want))
			unentitled = map[ResourceRef][]string{}
			break
		}
	}
	if unentitled == nil {
		return want, nil
	}
	for resource, operations := range want {
		if authzresource.Entitled(resource.Type) {
			entitled[resource] = operations
		} else {
			unentitled[resource] = operations
		}
	}
	return entitled, unentitled
}

// applyManagedProxyProvenanceToBatch makes source validity part of every base
// decision, including prerequisites. Applying it only to the target after the
// requires check would let an obsolete view grant satisfy a modify prerequisite.
func (en *Enforcer) applyManagedProxyProvenanceToBatch(ctx context.Context, accessorID string,
	decisions map[ResourceRef]map[string]Evaluation) error {
	if en.db == nil {
		return nil
	}
	// Deny is already final for provenance purposes. Avoid touching the proxy
	// tables on the common rejection path, matching the former single-decision
	// implementation and keeping failed checks cheap.
	hasAllow := false
	for _, operations := range decisions {
		for _, decision := range operations {
			if decision.Allowed() {
				hasAllow = true
				break
			}
		}
		if hasAllow {
			break
		}
	}
	if !hasAllow {
		return nil
	}
	managed, err := en.isManagedProxyContext(ctx, accessorID)
	if err != nil || !managed {
		return err
	}
	current, err := en.currentProxyPermissions(ctx, accessorID, allowedProxyPermissions(decisions))
	if err != nil {
		return err
	}
	for resource, operations := range decisions {
		for operation, decision := range operations {
			if !decision.Allowed() || current[proxyPermission{
				ResourceType: resource.Type, ResourceID: resource.ID, Operation: operation,
			}] {
				continue
			}
			decision.Decision = DecisionDeny
			decision.Basis = BasisDirect
			operations[operation] = decision
		}
	}
	return nil
}

// parentsOf loads the single-hop parent of every node the climbers currently
// sit on, batched by type so a list page costs one query per type per level
// rather than one per resource.
func (en *Enforcer) parentsOf(active []*climber) (map[ResourceRef]ResourceRef, error) {
	byType := map[string][]string{}
	seen := map[ResourceRef]bool{}
	for _, c := range active {
		if seen[c.node] {
			continue
		}
		seen[c.node] = true
		byType[c.node.Type] = append(byType[c.node.Type], c.node.ID)
	}
	out := make(map[ResourceRef]ResourceRef, len(seen))
	for rtype, ids := range byType {
		var rows []model.ResourceParent
		if err := en.db.Where("resource_type_id = ? AND resource_id IN ?", rtype, ids).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[ResourceRef{Type: row.ResourceTypeID, ID: row.ResourceID}] =
				ResourceRef{Type: row.ParentTypeID, ID: row.ParentID}
		}
	}
	return out, nil
}

// parentOpMap returns the type's operation translation: operation on this type
// -> operation to look for on its parent. Operations that do not inherit are
// absent from the map.
func (en *Enforcer) parentOpMap(resourceType string) (map[string]string, error) {
	return en.Registry().parentOperations(context.Background(), resourceType)
}

// childIDChunk bounds one IN clause over resource ids — both "children of these
// parents" and the preview's "which of these already have a parent". An
// accessor holding many catalogs, or a full-snapshot preview, would otherwise
// produce a single statement with thousands of bind parameters.
const childIDChunk = 500

// inheritedResources lists the instances of resourceType the accessor reaches
// only through an ancestor — the enumeration counterpart of the climb that
// Check performs. Where Check walks UP from one resource, this walks DOWN from
// the ancestors the accessor can act on, because the question is inverted:
// "which tables may I touch" rather than "may I touch this table".
//
// visitedTypes keeps the recursion finite. The type graph is validated acyclic
// when the catalog is seeded, so this is a second belt rather than the only one.
func (en *Enforcer) inheritedResources(accessorID, resourceType, op string, visitedTypes map[string]bool) ([]string, error) {
	if en.db == nil || visitedTypes[resourceType] {
		return nil, nil
	}
	visitedTypes[resourceType] = true

	mapping, err := en.parentOpMap(resourceType)
	if err != nil {
		return nil, err
	}
	parentOp, inherits := mapping[op]
	if !inherits {
		return nil, nil
	}
	parentType, err := en.parentTypeOf(resourceType)
	if err != nil || parentType == "" {
		return nil, err
	}

	// A type-wide grant on the parent ("every catalog") reaches every instance
	// that has a parent at all. It has to be handled separately because
	// AccessibleResources deliberately reports concrete instances only, so the
	// recursive call below would return nothing for it.
	//
	// The result set is as large as the number of owned instances, and this
	// endpoint has never paginated. That is tolerable today because callers
	// probe the type-wide case FIRST (vega's resolveOps and the operator
	// integration both check obj="<type>:*" and skip enumeration when it holds),
	// so this branch is only reached by an accessor holding the wildcard on the
	// PARENT type but not on the type itself. A custom role can create that state,
	// and the size question has to be answered there rather than by quietly
	// truncating it: a short list would read as "these are the tables you may
	// see".
	idx, err := en.grantIndex(accessorID)
	if err != nil {
		return nil, err
	}
	if idx.decide(ResourceRef{Type: parentType, ID: "*"}, []string{parentOp})[parentOp] == EffectAllow {
		return en.childrenOf(resourceType, parentType, nil)
	}

	parents, err := en.accessibleResources(accessorID, parentType, parentOp, visitedTypes)
	if err != nil {
		return nil, err
	}
	// accessibleResources reads GetImplicitPermissionsForUser, which covers the
	// matcher's g() half but NOT its "granted to everyone" half. Check's climb
	// goes through Enforce and sees both, so leaving it out here would make a
	// publicly granted catalog allow a table on the detail page and hide it from
	// the list — the exact divergence this slice exists to close.
	//
	// The union is applied to the ANCESTOR lookup only. accessibleResources is
	// blind to public grants for directly granted instances too, but that is
	// how this endpoint has always answered; widening it would change what
	// today's callers get for resource types that have nothing to do with the
	// hierarchy (the execution factory grants built-in toolboxes to everyone).
	public, err := en.publicInstances(parentType, parentOp)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(parents))
	for _, id := range parents {
		seen[id] = true
	}
	for _, id := range public {
		if !seen[id] {
			seen[id] = true
			parents = append(parents, id)
		}
	}
	if len(parents) == 0 {
		return nil, nil
	}
	return en.childrenOf(resourceType, parentType, parents)
}

// publicInstances lists the concrete instances of a type on which the "granted
// to everyone" accessor holds op. These are real policy rows with a fixed
// subject rather than role-derived ones, so casbin's implicit-permission read
// does not report them (filter.go's grantIndex reads them the same way).
func (en *Enforcer) publicInstances(resourceType, op string) ([]string, error) {
	rows, err := en.e.GetFilteredPolicy(0, PublicAccessorID)
	if err != nil {
		return nil, err
	}
	rows = activePolicyRows(rows)
	prefix := resourceType + ":"
	seen := map[string]bool{}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if len(row) < 3 {
			continue
		}
		o, act := row[1], row[2]
		if act != op && act != ActAll && !isCommunityBundleRow(row) {
			continue
		}
		if len(o) <= len(prefix) || o[:len(prefix)] != prefix {
			continue
		}
		id := o[len(prefix):]
		if id == "*" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// childrenOf lists the ids of resourceType sitting under the given parents. A
// nil parent list means "under any parent of that type".
func (en *Enforcer) childrenOf(resourceType, parentType string, parentIDs []string) ([]string, error) {
	q := en.db.Model(&model.ResourceParent{}).
		Where("resource_type_id = ? AND parent_type_id = ?", resourceType, parentType)
	if parentIDs == nil {
		var ids []string
		if err := q.Pluck("resource_id", &ids).Error; err != nil {
			return nil, err
		}
		return ids, nil
	}
	out := make([]string, 0, len(parentIDs))
	for start := 0; start < len(parentIDs); start += childIDChunk {
		end := min(start+childIDChunk, len(parentIDs))
		var ids []string
		if err := en.db.Model(&model.ResourceParent{}).
			Where("resource_type_id = ? AND parent_type_id = ? AND parent_id IN ?",
				resourceType, parentType, parentIDs[start:end]).
			Pluck("resource_id", &ids).Error; err != nil {
			return nil, err
		}
		out = append(out, ids...)
	}
	return out, nil
}

// parentTypeOf returns the type this one hangs under, or "" when it is a root.
func (en *Enforcer) parentTypeOf(resourceType string) (string, error) {
	rt, err := en.Registry().ResourceType(context.Background(), resourceType)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rt.ParentTypeID, nil
}

// distinctSorted returns the map's distinct values in a stable order, so the
// per-node decision cache key is the same for two callers asking the same thing.
func distinctSorted(m map[string]string) []string {
	seen := make(map[string]bool, len(m))
	out := make([]string, 0, len(m))
	for _, v := range m {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Ownership flip directions. A preview reports both because a synchroniser
// keys its "safe to push" decision on the total: counting only widening would
// let a re-parenting that REMOVES someone's access report zero.
const (
	FlipGrant  = "grant"
	FlipRevoke = "revoke"
)

// OwnershipFlip is one decision that would change if a proposed set of
// ownership rows were recorded: subject, resource, operation, and which way it
// moves. The subject is reported verbatim — it may be a user or a role, and
// reporting the role rather than expanding it keeps the report the size of the
// grant that causes the change rather than the size of that role's membership.
type OwnershipFlip struct {
	AccessorID string
	ResourceID string
	Operation  string
	Direction  string
}

// PreviewOwnership answers "who would gain and lose what" BEFORE any ownership
// row is written. It exists because recording ownership is the moment
// inheritance starts applying, and there is no flag to stage that, so the
// confirmation has to happen before the write rather than after it.
//
// links maps each proposed resource id to its proposed parent id. limit caps
// the returned slice; the total is always exact, so a caller can say "3 shown
// of 412" rather than implying the list is complete.
//
// Whether a subject reaches the proposed parent is decided by the SAME
// evaluation the enforcer uses, not by reading policy rows on that parent: the
// hierarchy has no depth limit, so a grant two levels up reaches the parent and
// therefore the child. A preview that only read the immediate parent would
// under-report, and a safety preview that under-reports is worse than none.
func (en *Enforcer) PreviewOwnership(resourceType, parentType string, links map[string]string, limit int) ([]OwnershipFlip, int, error) {
	return en.PreviewOwnershipContext(context.Background(), resourceType, parentType, links, limit)
}

// PreviewOwnershipContext is the request-aware form used by the HTTP API.
func (en *Enforcer) PreviewOwnershipContext(ctx context.Context, resourceType, parentType string, links map[string]string, limit int) ([]OwnershipFlip, int, error) {
	if en.db == nil || len(links) == 0 {
		return nil, 0, nil
	}
	mapping, err := en.parentOpMap(resourceType)
	if err != nil {
		return nil, 0, err
	}
	if len(mapping) == 0 {
		return nil, 0, nil // nothing about this type inherits
	}
	childOps := make([]string, 0, len(mapping))
	for op := range mapping {
		childOps = append(childOps, op)
	}
	sort.Strings(childOps)
	parentOps := distinctSorted(mapping)

	children := make([]string, 0, len(links))
	parentSet := map[string]bool{}
	for child, parent := range links {
		children = append(children, child)
		parentSet[parent] = true
	}
	sort.Strings(children)
	parents := make([]string, 0, len(parentSet))
	for p := range parentSet {
		parents = append(parents, p)
	}
	sort.Strings(parents)

	childRefs := make([]ResourceRef, 0, len(children))
	for _, id := range children {
		childRefs = append(childRefs, ResourceRef{Type: resourceType, ID: id})
	}
	parentRefs := make([]ResourceRef, 0, len(parents))
	for _, id := range parents {
		parentRefs = append(parentRefs, ResourceRef{Type: parentType, ID: id})
	}

	// Which children are being MOVED. Their old parents must be included in the
	// candidate scan because moving can remove an inherited grant. First-time
	// registration can also remove a wildcard fallback when the proposed parent
	// explicitly denies, so wildcard subjects remain candidates independently.
	current, err := en.currentParents(resourceType, children)
	if err != nil {
		return nil, 0, err
	}
	moved := map[string]bool{}
	for child, proposed := range links {
		if now, ok := current[child]; ok && now != proposed {
			moved[child] = true
		}
	}

	// Candidates must include whoever reaches the OLD parent as well: those are
	// exactly the subjects a move takes access away from, and they may hold
	// nothing anywhere near the new one.
	lookIn := append([]ResourceRef{}, parentRefs...)
	seenOld := map[string]bool{}
	for child := range moved {
		old := current[child]
		if old == "" || seenOld[old] {
			continue
		}
		seenOld[old] = true
		lookIn = append(lookIn, ResourceRef{Type: parentType, ID: old})
	}
	subjects, err := en.previewCandidates(lookIn)
	if err != nil {
		return nil, 0, err
	}

	out := make([]OwnershipFlip, 0, limit)
	total := 0
	record := func(sub, child, op, dir string) {
		total++
		if len(out) < limit {
			out = append(out, OwnershipFlip{
				AccessorID: sub, ResourceID: child, Operation: op, Direction: dir,
			})
		}
	}

	for _, sub := range subjects {
		// What the subject may do on the proposed parents — through direct
		// grants, roles, wildcards, the grant-to-everyone subject, AND the
		// parents' own ancestors. This is the enforcer's answer, not a row scan.
		onParents, err := en.FilterResourceOpsScoped(ctx, sub,
			parentRefs, nil, parentOps, VisibilityMatchAll, ScopeEffective)
		if err != nil {
			return nil, 0, err
		}
		parentDecisions := make(map[string]map[string]Evaluation, len(onParents))
		for _, p := range onParents {
			set := make(map[string]Evaluation, len(p.Decisions))
			for _, decision := range p.Decisions {
				set[decision.Operation] = Evaluation{Scope: ScopeEffective, Decision: decision.Decision, Basis: decision.Basis}
			}
			parentDecisions[p.ID] = set
		}
		// What the subject may do on the children TODAY, including whatever the
		// current ownership rows already confer.
		onChildren, err := en.FilterResourceOpsScoped(ctx, sub,
			childRefs, nil, childOps, VisibilityMatchAll, ScopeEffective)
		if err != nil {
			return nil, 0, err
		}
		have := make(map[string]map[string]bool, len(onChildren))
		for _, c := range onChildren {
			set := make(map[string]bool, len(c.Operations))
			for _, op := range c.Operations {
				set[op] = true
			}
			have[c.ID] = set
		}

		localChildren, err := en.FilterResourceOpsScoped(ctx, sub,
			childRefs, nil, childOps, VisibilityMatchAll, ScopeLocal)
		if err != nil {
			return nil, 0, err
		}
		local := make(map[string]map[string]Evaluation, len(localChildren))
		for _, child := range localChildren {
			set := make(map[string]Evaluation, len(child.Decisions))
			for _, decision := range child.Decisions {
				set[decision.Operation] = Evaluation{Scope: ScopeLocal, Decision: decision.Decision, Basis: decision.Basis}
			}
			local[child.ID] = set
		}
		for _, child := range children {
			for _, op := range childOps {
				parentDecision := parentDecisions[links[child]][mapping[op]]
				// A default parent deny means that no parent rule decided. In that
				// case the child's wildcard allow remains the documented fallback;
				// only a non-default parent result participates as inherited.
				hasInherited := parentDecision.Basis != BasisDefault && parentDecision.Decision != DecisionNone
				after := resolveEffective(local[child][op], parentDecision, hasInherited).Allowed()
				before := have[child][op]
				switch {
				case after && !before:
					record(sub, child, op, FlipGrant)
				case !after && before:
					record(sub, child, op, FlipRevoke)
				}
			}
		}
	}
	return out, total, nil
}

// currentParents reads the ownership rows the proposed children have right now,
// so a re-parenting can be told apart from a first-time registration.
func (en *Enforcer) currentParents(resourceType string, children []string) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(children); start += childIDChunk {
		end := min(start+childIDChunk, len(children))
		var rows []model.ResourceParent
		if err := en.db.Where("resource_type_id = ? AND resource_id IN ?", resourceType, children[start:end]).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.ResourceID] = r.ParentID
		}
	}
	return out, nil
}

// previewCandidates narrows the subjects a preview has to evaluate. Every
// subject in the policy store would be correct but wasteful, so it keeps those
// whose object pattern can reach one of the proposed parents: an exact match, a
// wildcard pattern (which can match anything), or one of the parents' own
// ancestors (a grant up there reaches the parent through the same climb the
// enforcer performs). Being generous here is safe — the evaluation below is
// what decides; this only bounds the work.
func (en *Enforcer) previewCandidates(parentRefs []ResourceRef) ([]string, error) {
	reachable := map[string]bool{}
	for _, r := range parentRefs {
		reachable[obj(r.Type, r.ID)] = true
	}
	ancestors, err := en.ancestorObjects(parentRefs)
	if err != nil {
		return nil, err
	}
	for _, o := range ancestors {
		reachable[o] = true
	}

	rows, err := en.e.GetPolicy()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]string, 0, 16)
	for _, row := range rows {
		if len(row) < 3 || seen[row[0]] {
			continue
		}
		object := row[1]
		hit := hasWildcard(object)
		if !hit {
			hit = reachable[object]
		}
		if !hit {
			continue
		}
		seen[row[0]] = true
		out = append(out, row[0])
	}
	sort.Strings(out)
	return out, nil
}

// ancestorObjects walks up from each ref and returns every ancestor's object
// key. Bounded by the same depth backstop as the enforce-time climb.
func (en *Enforcer) ancestorObjects(refs []ResourceRef) ([]string, error) {
	level := make([]*climber, 0, len(refs))
	for _, r := range refs {
		level = append(level, &climber{origin: r, node: r, visited: map[ResourceRef]bool{r: true}})
	}
	out := make([]string, 0, len(refs))
	for depth := 0; len(level) > 0 && depth < maxHierarchyDepth; depth++ {
		parents, err := en.parentsOf(level)
		if err != nil {
			return nil, err
		}
		next := make([]*climber, 0, len(level))
		for _, c := range level {
			parent, ok := parents[c.node]
			if !ok || c.visited[parent] {
				continue
			}
			out = append(out, obj(parent.Type, parent.ID))
			c.node = parent
			c.visited[parent] = true
			next = append(next, c)
		}
		level = next
	}
	return out, nil
}
