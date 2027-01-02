// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
)

// Aligned with adp bkn-backend/interfaces/common.go RegexPattern_NonBuiltin_ID.
var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

// Property names: adp RegexPattern_Property_Name
var propertyNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,39}$`)

// NAME_INVALID_CHARACTER from adp bkn-backend/interfaces/common.go
const nameInvalidChars = `/:?\"<>|：？''""！《》,#[]{}%&*$^!=.'`

// tagInvalidChars is the full set the backend refuses in a tag. NAME_INVALID_CHARACTER also holds
// the four curly quotes, which nameInvalidChars spells as ASCII quotes; without them a tag passed
// offline validation and then failed on push. They are written as escapes to keep the source ASCII.
const tagInvalidChars = nameInvalidChars + "\u2018\u2019\u201c\u201d"

const (
	resourceNameMaxLength        = 128
	propertyDisplayNameMaxLength = 128
	fieldNameMaxLength           = 40
	tagsMaxNumber                = 5
	maxPropertyNum               = 1000
)

var validDataSourceTypes = map[string]bool{
	DATA_SOURCE_TYPE_RESOURCE: true,
}

var validRelationMappingTypes = map[string]bool{
	RELATION_MAPPING_TYPE_DIRECT:              true,
	RELATION_MAPPING_TYPE_INDIRECT:            true,
	RELATION_MAPPING_TYPE_FILTERED_CROSS_JOIN: true,
}

const valueFromProperty = "property"

// actionCondMaxSub matches backend: max sub-conditions for action trigger (cond.MaxSubCondition)
const actionCondMaxSub = 100

// ValidationError represents a single validation problem.
type ValidationError struct {
	Table   string
	Row     *int
	Column  string
	Code    string
	Message string
}

// ValidationResult aggregates validation outcome.
type ValidationResult struct {
	Errors []ValidationError
}

// OK returns true if there are no errors.
func (r *ValidationResult) OK() bool {
	return len(r.Errors) == 0
}

func appendError(result *ValidationResult, table, column, code, message string) {
	result.Errors = append(result.Errors, ValidationError{
		Table:   table,
		Row:     nil,
		Column:  column,
		Code:    code,
		Message: message,
	})
}

func normType(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

var validPrimaryKeyTypes = map[string]bool{
	"integer": true, "unsigned integer": true, "string": true, "text": true, "date": true,
	"datetime": true, "timestamp": true,
}

var validDisplayKeyTypes = map[string]bool{
	"integer": true, "unsigned integer": true, "float": true, "decimal": true,
	"string": true, "text": true, "date": true, "timestamp": true, "time": true,
	"datetime": true, "boolean": true,
}

var validDataPropertyTypes = map[string]bool{
	"integer": true, "unsigned integer": true, "string": true, "keyword": true, "float": true, "decimal": true,
	"text": true, "date": true, "timestamp": true, "time": true, "datetime": true,
	"boolean": true, "binary": true, "json": true, "vector": true, "point": true, "shape": true, "ip": true,
}

var validIncrementalKeyTypes = map[string]bool{
	"integer": true, "datetime": true, "timestamp": true,
}

// A logic property is one read-only Cypher statement. The tool source is retired.
var validLogicPropertyTypes = map[string]bool{
	"cypher": true,
}

var validLogicSourceTypes = map[string]bool{
	"cypher": true,
}

var validActionKinds = map[string]bool{
	"add": true, "modify": true, "delete": true,
}

var validActionSourceTypes = map[string]bool{
	"tool": true, ActionSourceToolEdits: true, "mcp": true, actionSourceAssignment: true, actionSourceCypher: true,
}

// actionCondOps — adp ActionCondOperationMap keys + common aliases (==, !=)
var actionCondOps = map[string]bool{
	"and": true, "or": true,
	"eq": true, "not_eq": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"in": true, "not_in": true,
	"empty": true, "not_empty": true, "true": true, "false": true,
	"range": true, "out_range": true, "before": true, "between": true,
	"exist": true, "not_exist": true,
	"like": true, "not_like": true, "prefix": true, "not_prefix": true,
	"null": true, "not_null": true,
	"regex": true, "contain": true, "not_contain": true, "current": true,
	"==": true, "!=": true, ">": true, ">=": true, "<": true, "<=": true,
}

// ValidateNetwork performs structural and business validation aligned with adp bkn-backend driveradapters/validate*.go
func ValidateNetwork(doc *BknNetwork) *ValidationResult {
	result := &ValidationResult{}

	// Root network.bkn
	if strings.TrimSpace(doc.Type) == "" {
		appendError(result, "network.bkn", "type", "missing_frontmatter_field", "frontmatter 'type' is required")
	}
	if strings.TrimSpace(doc.ID) == "" {
		appendError(result, "network.bkn", "id", "missing_frontmatter_field", "frontmatter 'id' is required")
	}
	if strings.TrimSpace(doc.Name) == "" {
		appendError(result, "network.bkn", "name", "missing_frontmatter_field", "frontmatter 'name' is required")
	}
	if doc.ID != "" {
		if err := validateIDString(doc.ID); err != "" {
			appendError(result, "network.bkn", "id", "invalid_id", err)
		}
	}
	if doc.Name != "" {
		if err := validateResourceName(doc.Name); err != "" {
			appendError(result, "network.bkn", "name", "invalid_name", err)
		}
	}
	if err := validateTags(doc.Tags); err != nil {
		appendError(result, "network.bkn", "tags", "invalid_tags", err.Error())
	}

	duplicateIDs := func(ids []string, kind string) {
		seen := make(map[string]int)
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			seen[id]++
		}
		for id, n := range seen {
			if n > 1 {
				appendError(result, "network.bkn", "id", "duplicate_id", fmt.Sprintf("duplicate %s id %q in network", kind, id))
			}
		}
	}
	duplicateNames := func(names []string, kind string) {
		seen := make(map[string]int)
		for _, id := range names {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			seen[id]++
		}
		for id, n := range seen {
			if n > 1 {
				appendError(result, "network.bkn", "name", "duplicate_name", fmt.Sprintf("duplicate %s name %q in network", kind, id))
			}
		}
	}

	var otIDs, otNames []string
	for _, ot := range doc.ObjectTypes {
		otIDs = append(otIDs, ot.ID)
		otNames = append(otNames, ot.Name)
	}
	duplicateIDs(otIDs, "object_type")
	duplicateNames(otNames, "object_type")

	var rtIDs []string
	for _, rt := range doc.RelationTypes {
		rtIDs = append(rtIDs, rt.ID)
	}
	duplicateIDs(rtIDs, "relation_type")

	var atIDs, atNames []string
	for _, at := range doc.ActionTypes {
		atIDs = append(atIDs, at.ID)
		atNames = append(atNames, at.Name)
	}
	duplicateIDs(atIDs, "action_type")
	duplicateNames(atNames, "action_type")

	var rtRiskIDs, rtRiskNames []string
	for _, r := range doc.RiskTypes {
		rtRiskIDs = append(rtRiskIDs, r.ID)
		rtRiskNames = append(rtRiskNames, r.Name)
	}
	duplicateIDs(rtRiskIDs, "risk_type")
	duplicateNames(rtRiskNames, "risk_type")

	var cgIDs, cgNames []string
	for _, cg := range doc.ConceptGroups {
		cgIDs = append(cgIDs, cg.ID)
		cgNames = append(cgNames, cg.Name)
	}
	duplicateIDs(cgIDs, "concept_group")
	duplicateNames(cgNames, "concept_group")

	var vtIDs, vtNames []string
	for _, vt := range doc.ValueTypes {
		vtIDs = append(vtIDs, vt.ID)
		vtNames = append(vtNames, vt.Name)
	}
	duplicateIDs(vtIDs, kindValueType)
	duplicateNames(vtNames, kindValueType)

	objectIDs := make(map[string]struct{})
	for _, ot := range doc.ObjectTypes {
		objectIDs[ot.ID] = struct{}{}
	}

	for _, ot := range doc.ObjectTypes {
		t := tableName("object_type", ot.ID)
		validateDefFrontmatter(result, t, ot.Type, ot.ID, ot.Name)
		if err := validateTags(ot.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
		if ot.IsEventClass() {
			// The platform makes what an event class is bound to and keeps; what it is about is
			// one of the network's object types.
			validateEventClassInNetwork(result, t, ot, objectIDs)
			continue
		}
		if !ot.HasDataPropertiesSection {
			appendError(result, t, "", "missing_section", "ObjectType must include a ### Data Properties section")
		}
		if !ot.HasKeysSection {
			appendError(result, t, "", "missing_section", "ObjectType must include a ### Keys section")
		}
		validateObjectTypeDeep(result, t, ot)
	}

	eventClasses := map[string]bool{}
	for _, ot := range doc.ObjectTypes {
		if ot.IsEventClass() {
			eventClasses[EventSubjectRelationID(ot.ID)] = true
		}
	}
	for _, rt := range doc.RelationTypes {
		t := tableName("relation_type", rt.ID)
		if eventClasses[rt.ID] {
			appendError(result, t, "", "platform_relation",
				fmt.Sprintf("relation type %s is kept by the platform for its event class; leave it out of the package", rt.ID))
		}
		validateDefFrontmatter(result, t, rt.Type, rt.ID, rt.Name)
		if err := validateTags(rt.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
		validateRelationTypeDeep(result, t, rt)
		src := strings.TrimSpace(rt.Endpoint.Source)
		tgt := strings.TrimSpace(rt.Endpoint.Target)
		if src == "" && tgt == "" {
			appendError(result, t, "", "empty_endpoint", "RelationType must have at least one endpoint row under ### Endpoint")
		}
		if src != "" {
			if _, ok := objectIDs[src]; !ok {
				appendError(result, t, "Source", "invalid_endpoint_ref", fmt.Sprintf("endpoint source %q is not a defined object type id", src))
			}
		}
		if tgt != "" {
			if _, ok := objectIDs[tgt]; !ok {
				appendError(result, t, "Target", "invalid_endpoint_ref", fmt.Sprintf("endpoint target %q is not a defined object type id", tgt))
			}
		}
	}

	objectTypes := make(map[string]*BknObjectType, len(doc.ObjectTypes))
	for _, ot := range doc.ObjectTypes {
		objectTypes[ot.ID] = ot
	}
	recorded := map[string]string{}
	validateEventHandlingActions(result, doc)
	for _, at := range doc.ActionTypes {
		t := tableName("action_type", at.ID)
		validateDefFrontmatter(result, t, at.Type, at.ID, at.Name)
		if err := validateTags(at.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
		validateActionTypeDeep(result, t, at)
		if at.IsRecognitionAction() {
			validateRecognitionAction(result, t, at, objectTypes, recorded)
		} else {
			if conditionTakesCheckTime(at.TriggerCondition) {
				appendError(result, t, "trigger_condition", "invalid_action_condition",
					"check_time and check_date are the time of a recognition action's check: only operation_config.type event takes them")
			}
			if at.OperationConfig != nil && at.OperationConfig.Targets != nil {
				if err := checkApplicabilityTargets(at); err != nil {
					appendError(result, t, "operation_config.targets", "invalid_applicability_targets", err.Error())
				}
			}
		}
		bo := strings.TrimSpace(at.BoundObject)
		if bo != "" {
			if _, ok := objectIDs[bo]; !ok {
				appendError(result, t, "Bound Object", "invalid_bound_object_ref", fmt.Sprintf("bound object %q is not a defined object type id", bo))
			}
		} else if conditionObject := at.ActsOn(); conditionObject != "" {
			if _, ok := objectIDs[conditionObject]; !ok {
				appendError(result, t, "trigger_condition", "invalid_condition_object_ref",
					fmt.Sprintf("trigger condition object type %q is not a defined object type id", conditionObject))
			}
		}
		for i, ic := range at.ImpactContracts {
			if ic == nil {
				continue
			}
			prefix := fmt.Sprintf("impact_contracts[%d]", i)
			eo := strings.TrimSpace(ic.ExpectedOperation)
			if eo != "" && !validActionKinds[strings.ToLower(eo)] {
				appendError(result, t, prefix+".expected_operation", "invalid_impact_contract",
					fmt.Sprintf("expected_operation must be one of add, modify, delete, got %q", ic.ExpectedOperation))
			}
			oid := strings.TrimSpace(ic.ObjectTypeID)
			if oid != "" {
				if _, ok := objectIDs[oid]; !ok {
					appendError(result, t, prefix+".object_type_id", "invalid_impact_contract_ref",
						fmt.Sprintf("impact contract object_type_id %q is not a defined object type id", oid))
				}
			}
		}
	}

	for _, r := range doc.RiskTypes {
		t := tableName("risk_type", r.ID)
		validateDefFrontmatter(result, t, r.Type, r.ID, r.Name)
		if err := validateTags(r.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
	}

	for _, cg := range doc.ConceptGroups {
		t := tableName("concept_group", cg.ID)
		validateDefFrontmatter(result, t, cg.Type, cg.ID, cg.Name)
		if err := validateTags(cg.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
		for _, oid := range cg.ObjectTypes {
			oid = strings.TrimSpace(oid)
			if oid == "" {
				continue
			}
			if _, ok := objectIDs[oid]; !ok {
				appendError(result, t, "Object Types", "invalid_concept_group_ref", fmt.Sprintf("concept group lists unknown object type id %q", oid))
			}
		}
	}

	// Value types exist only in 3.0; a 2.x network has none.
	for _, vt := range doc.ValueTypes {
		t := tableName(kindValueType, vt.ID)
		validateDefFrontmatter(result, t, vt.Type, vt.ID, vt.Name)
		if err := validateTags(vt.Tags); err != nil {
			appendError(result, t, "tags", "invalid_tags", err.Error())
		}
	}

	return result
}

func validateIDString(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if !idPattern.MatchString(id) {
		return fmt.Sprintf("id %q must match %s", id, idPattern.String())
	}
	return ""
}

func validateResourceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "name must not be empty"
	}
	if utf8.RuneCountInString(name) > resourceNameMaxLength {
		return fmt.Sprintf("name length exceeds %d characters", resourceNameMaxLength)
	}
	return ""
}

func validateFieldDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "name must not be empty"
	}
	if utf8.RuneCountInString(name) > fieldNameMaxLength {
		return fmt.Sprintf("name length exceeds %d characters", fieldNameMaxLength)
	}
	return ""
}

func validatePropertyDisplayName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "name must not be empty"
	}
	if utf8.RuneCountInString(name) > propertyDisplayNameMaxLength {
		return fmt.Sprintf("name length exceeds %d characters", propertyDisplayNameMaxLength)
	}
	return ""
}

func validateTags(tags []string) error {
	if len(tags) > tagsMaxNumber {
		return fmt.Errorf("at most %d tags allowed", tagsMaxNumber)
	}
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			return fmt.Errorf("tag must not be empty")
		}
		if utf8.RuneCountInString(tag) > fieldNameMaxLength {
			return fmt.Errorf("tag %q exceeds max length %d", tag, fieldNameMaxLength)
		}
		if strings.ContainsAny(tag, tagInvalidChars) {
			return fmt.Errorf("tag %q contains invalid characters", tag)
		}
	}
	return nil
}

// validateEventClassInNetwork checks an event class within its network: its configuration, and
// that its subject is one of the network's object types.
func validateEventClassInNetwork(result *ValidationResult, table string, ot *BknObjectType, objectIDs map[string]struct{}) {
	if err := ValidateEventClass(ot); err != nil {
		appendError(result, table, "event", "invalid_event_class", err.Error())
		return
	}
	if _, ok := objectIDs[ot.Event.Subject]; !ok {
		appendError(result, table, "event.subject", "invalid_event_subject_ref",
			fmt.Sprintf("event subject %q is not a defined object type id", ot.Event.Subject))
	}
}

// validateEventHandlingActions checks that each action type an event class names, in its
// handlings or its escalation, is an action type of the network that can be used so.
func validateEventHandlingActions(result *ValidationResult, doc *BknNetwork) {
	actions := make(map[string]*BknActionType, len(doc.ActionTypes))
	for _, at := range doc.ActionTypes {
		actions[at.ID] = at
	}
	objects := make(map[string]*BknObjectType, len(doc.ObjectTypes))
	for _, ot := range doc.ObjectTypes {
		objects[ot.ID] = ot
	}
	// A metric rule records fixed hit attributes, so what its class's inputs take from them is
	// checked here; what the other rules record is known only when they run.
	metricClasses := make(map[string]bool)
	for _, at := range doc.ActionTypes {
		if at.IsRecognitionAction() && at.OperationConfig.Targets != nil && at.OperationConfig.Targets.Metric != nil {
			metricClasses[strings.TrimSpace(at.OperationConfig.EventClass)] = true
		}
	}
	for _, ot := range doc.ObjectTypes {
		if !ot.IsEventClass() || ot.Event == nil || ValidateEventClass(ot) != nil {
			continue
		}
		table := tableName("object_type", ot.ID)
		for _, use := range ot.Event.ActionUses() {
			field := "event." + use.Field
			at, ok := actions[use.ActionTypeID]
			if !ok {
				appendError(result, table, field+".action_type_id", "invalid_handling_action_ref",
					fmt.Sprintf("%s: action type %q is not a defined action type id", use.Field, use.ActionTypeID))
				continue
			}
			if refusal := EventActionRefusal(ot.Event.Subject, use, at.ActsOn(), at.IsRecognitionAction(), askedInputs(at, use)); refusal != "" {
				appendError(result, table, field, "invalid_handling_action", refusal)
				continue
			}
			if subject, ok := objects[ot.Event.Subject]; ok {
				if refusal := EventActionPropertyRefusal(ot.Event.Subject, use, HandlingPropertyNames(subject)); refusal != "" {
					appendError(result, table, field+".parameters", "invalid_handling_action", refusal)
				}
			}
			if metricClasses[ot.ID] {
				if refusal := EventAttributeRefusal(use, MetricEventAttributes); refusal != "" {
					appendError(result, table, field+".parameters", "invalid_handling_action", refusal)
				}
			}
		}
	}
}

// askedInputs names the parameters of an action type that its caller gives. An optional input of
// an action the platform writes by itself (§8.7) counts only when the use gives it a value.
func askedInputs(at *BknActionType, use EventActionUse) []string {
	var names []string
	for _, parameter := range at.Parameters {
		if !strings.EqualFold(strings.TrimSpace(parameter.ValueFrom), "input") {
			continue
		}
		if _, given := use.Parameters[parameter.Name]; at.IsPlatformWrite() && !parameter.Required && !given {
			continue
		}
		names = append(names, parameter.Name)
	}
	return names
}

func validateObjectTypeDeep(result *ValidationResult, table string, ot *BknObjectType) {
	if ot.DataSource != nil && strings.TrimSpace(ot.DataSource.Type) != "" {
		if !validDataSourceTypes[normType(ot.DataSource.Type)] {
			appendError(result, table, "data_source", "invalid_data_source",
				fmt.Sprintf("data_source.type must be %q when set, got %q", DATA_SOURCE_TYPE_RESOURCE, ot.DataSource.Type))
		}
	}
	if len(ot.DataProperties) > maxPropertyNum {
		appendError(result, table, "data_properties", "invalid_object_type",
			fmt.Sprintf("data_properties count %d exceeds max %d", len(ot.DataProperties), maxPropertyNum))
	}
	if len(ot.LogicProperties) > maxPropertyNum {
		appendError(result, table, "logic_properties", "invalid_object_type",
			fmt.Sprintf("logic_properties count %d exceeds max %d", len(ot.LogicProperties), maxPropertyNum))
	}

	dataPropMap := validateDataPropertyRows(result, table, ot.DataProperties)

	if len(ot.PrimaryKeys) == 0 {
		appendError(result, table, "primary_keys", "null_primary_keys", "primary_keys must not be empty")
	} else {
		for _, pk := range ot.PrimaryKeys {
			prop, ok := dataPropMap[pk]
			if !ok {
				appendError(result, table, "primary_keys", "invalid_object_type",
					fmt.Sprintf("primary key %q is not a defined data property", pk))
				continue
			}
			nt := normType(prop.Type)
			if !validPrimaryKeyTypes[nt] {
				appendError(result, table, "primary_keys", "invalid_object_type",
					fmt.Sprintf("primary key %q type %q must be integer, unsigned integer, string, text, date, datetime, or timestamp", pk, prop.Type))
			}
		}
	}

	if strings.TrimSpace(ot.DisplayKey) == "" {
		appendError(result, table, "display_key", "null_display_key", "display_key must not be empty")
	} else {
		prop, ok := dataPropMap[ot.DisplayKey]
		if !ok {
			appendError(result, table, "display_key", "invalid_object_type",
				fmt.Sprintf("display_key %q is not a defined data property", ot.DisplayKey))
		} else {
			nt := normType(prop.Type)
			if !validDisplayKeyTypes[nt] {
				appendError(result, table, "display_key", "invalid_object_type",
					fmt.Sprintf("display_key %q type %q is not valid for display", ot.DisplayKey, prop.Type))
			}
		}
	}

	if strings.TrimSpace(ot.IncrementalKey) != "" {
		prop, ok := dataPropMap[ot.IncrementalKey]
		if !ok {
			appendError(result, table, "incremental_key", "invalid_object_type",
				fmt.Sprintf("incremental_key %q is not a defined data property", ot.IncrementalKey))
		} else {
			nt := normType(prop.Type)
			if !validIncrementalKeyTypes[nt] {
				appendError(result, table, "incremental_key", "invalid_object_type",
					fmt.Sprintf("incremental_key %q type %q must be integer, datetime, or timestamp", ot.IncrementalKey, prop.Type))
			}
		}
	}

	for _, lp := range ot.LogicProperties {
		if lp == nil {
			continue
		}
		if err := validatePropertyName(lp.Name); err != nil {
			appendError(result, table, "logic_properties", "invalid_property_name", err.Error())
		}
		if msg := validatePropertyDisplayName(lp.DisplayName); msg != "" {
			appendError(result, table, "logic_properties", "invalid_display_name", fmt.Sprintf("logic property %q: %s", lp.Name, msg))
		}
		if strings.TrimSpace(lp.Type) != "" {
			nt := normType(lp.Type)
			if nt == "tool" {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q: the tool source is retired; write the logic property as a cypher statement", lp.Name))
			} else if !validLogicPropertyTypes[nt] {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q type must be cypher", lp.Name))
			}
		}
		if lp.DataSource != nil {
			dst := normType(lp.DataSource.Type)
			if dst == "tool" {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q: the tool data_source is retired; write the logic property as a cypher statement", lp.Name))
			} else if !validLogicSourceTypes[dst] {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q data_source.type must be cypher", lp.Name))
			}
			if strings.TrimSpace(lp.Type) != "" && normType(lp.Type) != dst {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q type must match data_source.type", lp.Name))
			}
			if dst == "cypher" && strings.TrimSpace(lp.DataSource.Statement) == "" {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q with a cypher data_source requires a statement", lp.Name))
			}
			if dst != "tool" && (strings.TrimSpace(lp.DataSource.BoxID) != "" ||
				strings.TrimSpace(lp.DataSource.ToolID) != "" || strings.TrimSpace(lp.DataSource.ResultPath) != "") {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q: box_id, tool_id and result_path are not used by a cypher data_source", lp.Name))
			}
		}
		for _, p := range lp.Parameters {
			if strings.TrimSpace(p.Name) == "" {
				appendError(result, table, "logic_properties", "invalid_object_type",
					fmt.Sprintf("logic property %q has parameter with empty name", lp.Name))
			}
		}
	}
}

func validatePropertyName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("property name must not be empty")
	}
	if !propertyNamePattern.MatchString(name) {
		return fmt.Errorf("property name %q must match %s", name, propertyNamePattern.String())
	}
	return nil
}

// validateDataPropertyRows checks each data property of an object type or a relation: its name,
// display name, type, mask rule and mapped field. It returns the properties by name.
func validateDataPropertyRows(result *ValidationResult, table string, props []*DataProperty) map[string]*DataProperty {
	dataPropMap := make(map[string]*DataProperty)
	for _, dp := range props {
		if dp == nil {
			continue
		}
		if err := validatePropertyName(dp.Name); err != nil {
			appendError(result, table, "data_properties", "invalid_property_name", err.Error())
		}
		if msg := validatePropertyDisplayName(dp.DisplayName); msg != "" {
			appendError(result, table, "data_properties", "invalid_display_name", fmt.Sprintf("property %q: %s", dp.Name, msg))
		}
		if strings.TrimSpace(dp.Type) != "" {
			nt := normType(dp.Type)
			if !validDataPropertyTypes[nt] {
				appendError(result, table, "data_properties", "invalid_property_type",
					fmt.Sprintf("data property %q has invalid type %q", dp.Name, dp.Type))
			}
		}
		if err := maskrule.Validate(normType(dp.Type), dp.MaskRule); err != nil {
			appendError(result, table, "data_properties", "invalid_mask_rule",
				fmt.Sprintf("data property %q has invalid mask_rule: %s", dp.Name, err))
		}
		if dp.MappedField != "" && strings.TrimSpace(dp.MappedField) == "" {
			appendError(result, table, "data_properties", "invalid_object_type", fmt.Sprintf("mapped_field for %q must not be empty when set", dp.Name))
		}
		dataPropMap[dp.Name] = dp
	}
	return dataPropMap
}

func validateRelationTypeDeep(result *ValidationResult, table string, rt *BknRelationType) {
	// Relation properties exist only in 3.0 (SPECIFICATION.md §7.6); a 2.x relation has none.
	if len(rt.DataProperties) > maxPropertyNum {
		appendError(result, table, "data_properties", "invalid_relation_type",
			fmt.Sprintf("data_properties count %d exceeds max %d", len(rt.DataProperties), maxPropertyNum))
	}
	validateDataPropertyRows(result, table, rt.DataProperties)
	epType := strings.TrimSpace(rt.Endpoint.Type)
	if epType != "" && !validRelationMappingTypes[epType] {
		appendError(result, table, "endpoint.type", "invalid_relation_type",
			fmt.Sprintf("relation type must be %q, %q, or %q, got %q", RELATION_MAPPING_TYPE_DIRECT, RELATION_MAPPING_TYPE_INDIRECT, RELATION_MAPPING_TYPE_FILTERED_CROSS_JOIN, epType))
	}
	if strings.TrimSpace(rt.Endpoint.Source) == "" {
		appendError(result, table, "Source", "invalid_relation_type", "endpoint source_object_type_id must not be empty")
	}
	if strings.TrimSpace(rt.Endpoint.Target) == "" {
		appendError(result, table, "Target", "invalid_relation_type", "endpoint target_object_type_id must not be empty")
	}
	if epType == "" {
		return
	}
	if rt.MappingRules == nil {
		appendError(result, table, "mapping_rules", "invalid_relation_type", "mapping_rules must not be empty when endpoint type is set")
		return
	}

	switch epType {
	case RELATION_MAPPING_TYPE_DIRECT:
		rules, ok := rt.MappingRules.(DirectMappingRule)
		if !ok {
			appendError(result, table, "mapping_rules", "invalid_relation_type", "direct relation requires direct mapping rules array")
			return
		}
		if len(rules) == 0 {
			appendError(result, table, "mapping_rules", "invalid_relation_type", "direct mapping_rules must not be empty")
			return
		}
		seen := make(map[string]bool)
		for i, r := range rules {
			if strings.TrimSpace(r.SourceProperty) == "" {
				appendError(result, table, "mapping_rules", "invalid_relation_type", fmt.Sprintf("direct mapping_rules[%d] source property must not be empty", i))
			}
			if strings.TrimSpace(r.TargetProperty) == "" {
				appendError(result, table, "mapping_rules", "invalid_relation_type", fmt.Sprintf("direct mapping_rules[%d] target property must not be empty", i))
			}
			key := r.SourceProperty + ":" + r.TargetProperty
			if seen[key] {
				appendError(result, table, "mapping_rules", "invalid_relation_type", fmt.Sprintf("duplicate mapping rule %q", key))
			}
			seen[key] = true
		}
	case RELATION_MAPPING_TYPE_INDIRECT:
		ind, ok := rt.MappingRules.(*InDirectMappingRule)
		if !ok {
			appendError(result, table, "mapping_rules", "invalid_relation_type", "indirect relation requires InDirectMappingRule")
			return
		}
		if ind.BackingDataSource == nil {
			appendError(result, table, "mapping_rules", "invalid_relation_type", "backing_data_source must not be empty")
			return
		}
		if strings.TrimSpace(ind.BackingDataSource.Type) == "" {
			appendError(result, table, "backing_data_source", "invalid_relation_type", "backing_data_source.type must not be empty")
		} else if normType(ind.BackingDataSource.Type) != DATA_SOURCE_TYPE_RESOURCE {
			appendError(result, table, "backing_data_source", "invalid_relation_type", fmt.Sprintf("backing_data_source.type must be %q", DATA_SOURCE_TYPE_RESOURCE))
		}
		if strings.TrimSpace(ind.BackingDataSource.ID) == "" {
			appendError(result, table, "backing_data_source", "invalid_relation_type", "backing_data_source.id must not be empty")
		}
		if len(ind.SourceMappingRules) == 0 {
			appendError(result, table, "source_mapping_rules", "invalid_relation_type", "source_mapping_rules must not be empty")
		}
		seenS := make(map[string]bool)
		for i, r := range ind.SourceMappingRules {
			if strings.TrimSpace(r.SourceProperty) == "" || strings.TrimSpace(r.TargetProperty) == "" {
				appendError(result, table, "source_mapping_rules", "invalid_relation_type", fmt.Sprintf("source_mapping_rules[%d] properties must not be empty", i))
			}
			key := r.SourceProperty + ":" + r.TargetProperty
			if seenS[key] {
				appendError(result, table, "source_mapping_rules", "invalid_relation_type", fmt.Sprintf("duplicate mapping %q", key))
			}
			seenS[key] = true
		}
		if len(ind.TargetMappingRules) == 0 {
			appendError(result, table, "target_mapping_rules", "invalid_relation_type", "target_mapping_rules must not be empty")
		}
		seenT := make(map[string]bool)
		for i, r := range ind.TargetMappingRules {
			if strings.TrimSpace(r.SourceProperty) == "" || strings.TrimSpace(r.TargetProperty) == "" {
				appendError(result, table, "target_mapping_rules", "invalid_relation_type", fmt.Sprintf("target_mapping_rules[%d] properties must not be empty", i))
			}
			key := r.SourceProperty + ":" + r.TargetProperty
			if seenT[key] {
				appendError(result, table, "target_mapping_rules", "invalid_relation_type", fmt.Sprintf("duplicate mapping %q", key))
			}
			seenT[key] = true
		}
	case RELATION_MAPPING_TYPE_FILTERED_CROSS_JOIN:
		fcj, ok := rt.MappingRules.(*FilteredCrossJoinMapping)
		if !ok {
			appendError(result, table, "mapping_rules", "invalid_relation_type", "filtered_cross_join relation requires FilteredCrossJoinMapping")
			return
		}
		if fcj.SourceCondition == nil {
			appendError(result, table, "source_condition", "invalid_relation_type", "source_condition must not be empty")
		}
		if fcj.TargetCondition == nil {
			appendError(result, table, "target_condition", "invalid_relation_type", "target_condition must not be empty")
		}
	}
}

func validateActionTypeDeep(result *ValidationResult, table string, at *BknActionType) {
	atKind := strings.TrimSpace(at.ActionType)
	intentKind := strings.TrimSpace(at.ActionIntent)
	if atKind != "" && !validActionKinds[strings.ToLower(atKind)] {
		appendError(result, table, "action_type", "invalid_action_type",
			fmt.Sprintf("action_type must be one of add, modify, delete, got %q", at.ActionType))
	}
	if intentKind != "" && !validActionKinds[strings.ToLower(intentKind)] {
		appendError(result, table, "action_intent", "invalid_action_intent",
			fmt.Sprintf("action_intent must be one of add, modify, delete, got %q", at.ActionIntent))
	}

	// A tool action type binds no object type; with a condition that names one, it acts on that
	// object type, and its parameters can take the properties of the object.
	bound := strings.TrimSpace(at.BoundObject)
	if bound == "" {
		if at.TriggerCondition != nil && strings.TrimSpace(at.TriggerCondition.ObjectTypeID) == "" {
			appendError(result, table, "trigger_condition", "invalid_action_type",
				"when bound object is empty, the trigger condition must name the object type it applies to (object_type_id)")
		}
		if at.ActsOn() == "" {
			for _, p := range at.Parameters {
				if strings.EqualFold(strings.TrimSpace(p.ValueFrom), valueFromProperty) {
					appendError(result, table, "parameters", "invalid_action_type",
						"parameter value_from property needs an object type: a bound object, or a trigger condition that names one")
					break
				}
			}
		}
	}

	if at.ActionSource != nil && strings.TrimSpace(at.ActionSource.Type) != "" {
		t := strings.TrimSpace(at.ActionSource.Type)
		if !validActionSourceTypes[strings.ToLower(t)] {
			appendError(result, table, "action_source", "invalid_action_type",
				fmt.Sprintf("action_source.type must be tool, tool_edits, mcp, assignment or cypher, got %q", at.ActionSource.Type))
		} else {
			switch strings.ToLower(t) {
			case "tool", ActionSourceToolEdits:
				if strings.TrimSpace(at.ActionSource.McpID) != "" || strings.TrimSpace(at.ActionSource.ToolName) != "" {
					appendError(result, table, "action_source", "invalid_action_type", t+" type must not set mcp_id or tool_name")
				}
			case "mcp":
				if strings.TrimSpace(at.ActionSource.BoxID) != "" || strings.TrimSpace(at.ActionSource.ToolID) != "" {
					appendError(result, table, "action_source", "invalid_action_type", "mcp type must not set box_id or tool_id")
				}
			}
		}
	}

	for _, p := range at.Parameters {
		if strings.TrimSpace(p.Name) == "" {
			appendError(result, table, "parameters", "invalid_action_type", "parameter name must not be empty")
		}
		if isPlatformWriteValueSource(p.ValueFrom) && !at.IsPlatformWrite() {
			appendError(result, table, "parameters", "invalid_action_type",
				fmt.Sprintf("parameter %q: value_from %s belongs to an action the platform writes by itself (Action Source type assignment or cypher)", p.Name, p.ValueFrom))
		}
	}
	if at.IsAssignment() {
		if bound == "" {
			appendError(result, table, "Bound Object", "invalid_action_type", "a property assignment writes the bound object: name its object type")
		}
		if at.OperationConfig != nil && at.OperationConfig.Type != "object" {
			appendError(result, table, "operation_config", "invalid_action_type",
				fmt.Sprintf("a property assignment writes one object: operation_config.type must be object, got %q", at.OperationConfig.Type))
		}
	}

	if at.hasSource(ActionSourceToolEdits) && len(at.ImpactContracts) == 0 && at.AffectObject == nil {
		appendError(result, table, "impact_contracts", "invalid_action_type",
			"a tool_edits action source needs Impact Contracts: the object types whose changes the tool returns")
	}
	if at.IsCypher() {
		if strings.TrimSpace(at.ActionSource.Statement) == "" {
			appendError(result, table, "action_source", "invalid_action_type",
				"a cypher action source needs its statement: a ```cypher block under the Action Source table")
		}
		if bound == "" || at.OperationConfig != nil && at.OperationConfig.Type != "object" && at.OperationConfig.Type != "relation" {
			appendError(result, table, "operation_config", "invalid_action_type",
				"a Cypher statement writes objects: name a bound object, and give operation_config.type object or relation")
		}
	}

	// Only a tool action's condition may name the object type it acts on alone; a bound action's
	// condition has a clause, as importing it requires.
	if at.TriggerCondition != nil && !(strings.TrimSpace(at.BoundObject) == "" && at.TriggerCondition.OnlyNamesObjectType()) {
		validateActionCondition(result, table, at.TriggerCondition, 0)
	}
}

func validateActionCondition(result *ValidationResult, table string, cfg *ActionCondCfg, depth int) {
	if cfg == nil {
		return
	}
	op := strings.TrimSpace(strings.ToLower(cfg.Operation))
	if op == "" {
		appendError(result, table, "condition", "invalid_action_condition", "operation must not be empty")
		return
	}
	if op == "and" || op == "or" {
		if len(cfg.SubConds) > actionCondMaxSub {
			appendError(result, table, "condition", "invalid_action_condition", fmt.Sprintf("too many sub conditions (max %d)", actionCondMaxSub))
			return
		}
		for _, sub := range cfg.SubConds {
			validateActionCondition(result, table, sub, depth+1)
		}
		return
	}
	if !actionCondOps[op] {
		appendError(result, table, "condition", "invalid_action_condition", fmt.Sprintf("unsupported operation %q", cfg.Operation))
	}
	if strings.TrimSpace(cfg.Field) == "" {
		appendError(result, table, "condition", "invalid_action_condition", "field must not be empty for leaf condition")
	}
}

func tableName(kind, id string) string {
	if strings.TrimSpace(id) == "" {
		return kind + ":<unknown>"
	}
	return fmt.Sprintf("%s:%s", kind, id)
}

func validateDefFrontmatter(result *ValidationResult, table, typ, id, name string) {
	if strings.TrimSpace(typ) == "" {
		appendError(result, table, "type", "missing_frontmatter_field", "frontmatter 'type' is required")
	}
	if strings.TrimSpace(id) == "" {
		appendError(result, table, "id", "missing_frontmatter_field", "frontmatter 'id' is required")
	}
	if strings.TrimSpace(name) == "" {
		appendError(result, table, "name", "missing_frontmatter_field", "frontmatter 'name' is required")
	}
	if strings.TrimSpace(id) != "" {
		if err := validateIDString(id); err != "" {
			appendError(result, table, "id", "invalid_id", err)
		}
	}
	if strings.TrimSpace(name) != "" {
		if err := validateResourceName(name); err != "" {
			appendError(result, table, "name", "invalid_name", err)
		}
	}
}
