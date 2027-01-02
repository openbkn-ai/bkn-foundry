// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package logics

import (
	"encoding/json"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"math"
	"slices"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func ToADPNetWork(bknNetwork *bknsdk.BknNetwork) *interfaces.KN {
	return &interfaces.KN{
		KNID:   bknNetwork.ID,
		KNName: bknNetwork.Name,
		CommonInfo: interfaces.CommonInfo{
			Tags:          bknNetwork.Tags,
			Comment:       bknNetwork.Description,
			BKNRawContent: bknNetwork.RawContent,
		},

		SkillContent: bknNetwork.SkillContent,

		Branch: bknNetwork.Branch,
	}
}

func ToBKNNetWork(kn *interfaces.KN) *bknsdk.BknNetwork {
	return &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{
			Type: interfaces.MODULE_TYPE_KN,
			ID:   kn.KNID,
			Name: kn.KNName,
			Tags: kn.Tags,

			Branch: kn.Branch,
		},
		Summary:      bknsdk.ExtractSummary(kn.Comment),
		Description:  kn.Comment,
		RawContent:   kn.BKNRawContent,
		SkillContent: kn.SkillContent,
	}
}

// ToADPObjectType converts a BKN ObjectType to an ADP ObjectType.
func ToADPObjectType(knID string, branch string, bknObj *bknsdk.BknObjectType) *interfaces.ObjectType {
	adpObj := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID:           bknObj.ID,
			OTName:         bknObj.Name,
			PrimaryKeys:    bknObj.PrimaryKeys,
			DisplayKey:     bknObj.DisplayKey,
			IncrementalKey: bknObj.IncrementalKey,
		},
		CommonInfo: interfaces.CommonInfo{
			Tags:    bknObj.Tags,
			Comment: bknObj.Description,
		},
		Aliases:   interfaces.NormalizeAliases(bknObj.Aliases),
		Lifecycle: toADPLifecycle(bknObj.Lifecycle),
		Kinds:     slices.Clone(bknObj.Kinds),
		KNID:      knID,
		Branch:    branch,
	}
	adpObj.Event = ToADPEvent(bknObj.Event)

	// Convert DataSource.
	if bknObj.DataSource != nil {
		adpObj.DataSource = &interfaces.ResourceInfo{
			ID:   bknObj.DataSource.ID,
			Type: bknObj.DataSource.Type,
			Name: bknObj.DataSource.Name,
		}
	}

	// Convert DataProperties.
	adpObj.DataProperties = toADPDataProperties(bknObj.DataProperties)

	// Convert LogicProperties.
	for _, lp := range bknObj.LogicProperties {
		adpLP := &interfaces.LogicProperty{
			Name:        lp.Name,
			DisplayName: lp.DisplayName,
			Type:        lp.Type,
			Comment:     lp.Description,
		}

		if lp.DataSource != nil {
			adpLP.DataSource = &interfaces.ResourceInfo{
				ID:         lp.DataSource.ID,
				Type:       lp.DataSource.Type,
				Name:       lp.DataSource.Name,
				BoxID:      lp.DataSource.BoxID,
				ToolID:     lp.DataSource.ToolID,
				ResultPath: lp.DataSource.ResultPath,
				Statement:  lp.DataSource.Statement,
			}
		}

		for _, param := range lp.Parameters {
			adpLP.Parameters = append(adpLP.Parameters, interfaces.Parameter{
				Name:        param.Name,
				Type:        param.Type,
				Source:      param.Source,
				Operation:   param.Operation,
				ValueFrom:   param.ValueFrom,
				Value:       param.Value,
				IfSystemGen: &param.IfSystemGen,
				Comment:     &param.Description,
			})
		}

		for _, dim := range lp.AnalysisDims {
			adpLP.AnalysisDims = append(adpLP.AnalysisDims, interfaces.Field{
				Name:        dim.Name,
				Type:        dim.Type,
				DisplayName: dim.DisplayName,
			})
		}

		adpObj.LogicProperties = append(adpObj.LogicProperties, adpLP)
	}

	return adpObj
}

// ToBKNObjectType converts an ADP ObjectType to a BKN ObjectType.
func ToBKNObjectType(adpObj *interfaces.ObjectType) *bknsdk.BknObjectType {
	bknObj := &bknsdk.BknObjectType{
		BknObjectTypeFrontmatter: bknsdk.BknObjectTypeFrontmatter{
			Type:      interfaces.MODULE_TYPE_OBJECT_TYPE,
			ID:        adpObj.OTID,
			Name:      adpObj.OTName,
			Tags:      adpObj.Tags,
			Aliases:   adpObj.Aliases,
			Lifecycle: toBKNLifecycle(adpObj.Lifecycle),
			Kinds:     slices.Clone(adpObj.Kinds),
		},
		Summary:        bknsdk.ExtractSummary(adpObj.Comment),
		Description:    adpObj.Comment,
		PrimaryKeys:    adpObj.PrimaryKeys,
		DisplayKey:     adpObj.DisplayKey,
		IncrementalKey: adpObj.IncrementalKey,
	}
	bknObj.Event = ToBKNEvent(adpObj.Event)

	// Convert DataSource.
	if adpObj.DataSource != nil {
		bknObj.DataSource = &bknsdk.ResourceInfo{
			ID:   adpObj.DataSource.ID,
			Type: adpObj.DataSource.Type,
			Name: adpObj.DataSource.Name,
		}
	}

	// Convert DataProperties.
	bknObj.DataProperties = toBKNDataProperties(adpObj.DataProperties)

	// Convert LogicProperties.
	for _, adpLP := range adpObj.LogicProperties {
		lp := &bknsdk.LogicProperty{
			Name:        adpLP.Name,
			DisplayName: adpLP.DisplayName,
			Type:        adpLP.Type,
			Description: adpLP.Comment,
		}

		if adpLP.DataSource != nil {
			lp.DataSource = &bknsdk.ResourceInfo{
				ID:         adpLP.DataSource.ID,
				Type:       adpLP.DataSource.Type,
				Name:       adpLP.DataSource.Name,
				BoxID:      adpLP.DataSource.BoxID,
				ToolID:     adpLP.DataSource.ToolID,
				ResultPath: adpLP.DataSource.ResultPath,
				Statement:  adpLP.DataSource.Statement,
			}
		}

		for _, adpParam := range adpLP.Parameters {
			param := bknsdk.Parameter{
				Name:        adpParam.Name,
				Type:        adpParam.Type,
				Source:      adpParam.Source,
				Operation:   adpParam.Operation,
				ValueFrom:   adpParam.ValueFrom,
				Value:       adpParam.Value,
				Description: "",
			}
			if adpParam.Comment != nil {
				param.Description = *adpParam.Comment
			}
			if adpParam.IfSystemGen != nil {
				param.IfSystemGen = *adpParam.IfSystemGen
			}
			lp.Parameters = append(lp.Parameters, param)
		}

		for _, adpDim := range adpLP.AnalysisDims {
			lp.AnalysisDims = append(lp.AnalysisDims, bknsdk.Field{
				Name:        adpDim.Name,
				Type:        adpDim.Type,
				DisplayName: adpDim.DisplayName,
			})
		}

		bknObj.LogicProperties = append(bknObj.LogicProperties, lp)
	}

	return bknObj
}

// ToADPRelationType converts a BKN RelationType to an ADP RelationType.
func ToADPRelationType(knID string, branch string, bknRel *bknsdk.BknRelationType) *interfaces.RelationType {
	relType := &interfaces.RelationType{
		RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
			RTID:   bknRel.ID,
			RTName: bknRel.Name,
		},
		CommonInfo: interfaces.CommonInfo{
			Tags:    bknRel.Tags,
			Comment: bknRel.Description,
		},
		KNID:   knID,
		Branch: branch,
		RelationDeclarations: interfaces.RelationDeclarations{
			ReverseName:  bknRel.ReverseName,
			Aliases:      interfaces.NormalizeAliases(bknRel.Aliases),
			Cardinality:  bknRel.Endpoint.Cardinality,
			Lifecycle:    toADPLifecycle(bknRel.Lifecycle),
			Importance:   bknRel.Importance,
			FallbackFor:  bknRel.FallbackFor,
			Verification: bknRel.Verification,
		},
	}
	if len(bknRel.RequiredEnds) > 0 || len(bknRel.Characteristics) > 0 {
		relType.Constraints = &interfaces.RelationConstraints{
			Required:        append([]string(nil), bknRel.RequiredEnds...),
			Characteristics: append([]string(nil), bknRel.Characteristics...),
		}
	}

	// Convert Endpoint.
	relType.SourceObjectTypeID = bknRel.Endpoint.Source
	relType.TargetObjectTypeID = bknRel.Endpoint.Target
	relType.Type = bknRel.Endpoint.Type

	// Convert MappingRules.
	if bknRel.MappingRules != nil {
		switch rules := bknRel.MappingRules.(type) {
		case bknsdk.DirectMappingRule:
			var mappings []interfaces.Mapping
			for _, rule := range rules {
				mappings = append(mappings, interfaces.Mapping{
					SourceProp: interfaces.SimpleProperty{
						Name: rule.SourceProperty,
					},
					TargetProp: interfaces.SimpleProperty{
						Name: rule.TargetProperty,
					},
				})
			}
			relType.MappingRules = mappings

		case *bknsdk.InDirectMappingRule:
			indirect := &interfaces.InDirectMapping{}
			if rules.BackingDataSource != nil {
				indirect.BackingDataSource = &interfaces.ResourceInfo{
					Type: rules.BackingDataSource.Type,
					ID:   rules.BackingDataSource.ID,
					Name: rules.BackingDataSource.Name,
				}
			}
			for _, rule := range rules.SourceMappingRules {
				indirect.SourceMappingRules = append(indirect.SourceMappingRules, interfaces.Mapping{
					SourceProp: interfaces.SimpleProperty{Name: rule.SourceProperty},
					TargetProp: interfaces.SimpleProperty{Name: rule.TargetProperty},
				})
			}
			for _, rule := range rules.TargetMappingRules {
				indirect.TargetMappingRules = append(indirect.TargetMappingRules, interfaces.Mapping{
					SourceProp: interfaces.SimpleProperty{Name: rule.SourceProperty},
					TargetProp: interfaces.SimpleProperty{Name: rule.TargetProperty},
				})
			}
			indirect.Properties = toADPDataProperties(bknRel.DataProperties)
			relType.MappingRules = indirect

		case *bknsdk.FilteredCrossJoinMapping:
			filtered := &interfaces.FilteredCrossJoinMapping{
				SourceCondition: toADPCondCfg(rules.SourceCondition),
				TargetCondition: toADPCondCfg(rules.TargetCondition),
			}
			relType.MappingRules = filtered

		default:
			logger.Errorf("Unknown mappingRules type: %T", rules)
		}
	}

	return relType
}

// ToBKNRelationType converts an ADP RelationType to a BKN RelationType.
func ToBKNRelationType(adpRel *interfaces.RelationType) *bknsdk.BknRelationType {
	bknRel := &bknsdk.BknRelationType{
		BknRelationTypeFrontmatter: bknsdk.BknRelationTypeFrontmatter{
			Type: interfaces.MODULE_TYPE_RELATION_TYPE,
			ID:   adpRel.RTID,
			Name: adpRel.RTName,
			Tags: adpRel.Tags,

			ReverseName:  adpRel.ReverseName,
			Aliases:      adpRel.Aliases,
			Importance:   adpRel.Importance,
			FallbackFor:  adpRel.FallbackFor,
			Verification: adpRel.Verification,
			Lifecycle:    toBKNLifecycle(adpRel.Lifecycle),
		},
		Summary:     bknsdk.ExtractSummary(adpRel.Comment),
		Description: adpRel.Comment,
		Endpoint: bknsdk.Endpoint{
			Source:      adpRel.SourceObjectTypeID,
			Target:      adpRel.TargetObjectTypeID,
			Type:        adpRel.Type,
			Cardinality: adpRel.Cardinality,
		},
	}
	if adpRel.Constraints != nil {
		bknRel.RequiredEnds = append([]string(nil), adpRel.Constraints.Required...)
		bknRel.Characteristics = append([]string(nil), adpRel.Constraints.Characteristics...)
	}
	if bknRel.Importance == interfaces.IMPORTANCE_PRIMARY {
		bknRel.Importance = ""
	}

	// Convert MappingRules.
	if adpRel.MappingRules != nil {
		switch rules := adpRel.MappingRules.(type) {
		case []interfaces.Mapping:
			var mappingRules bknsdk.DirectMappingRule
			for _, rule := range rules {
				mappingRules = append(mappingRules, bknsdk.MappingRule{
					SourceProperty: rule.SourceProp.Name,
					TargetProperty: rule.TargetProp.Name,
				})
			}
			bknRel.MappingRules = mappingRules

		case *interfaces.InDirectMapping:
			indirectRules := &bknsdk.InDirectMappingRule{}
			if rules.BackingDataSource != nil {
				indirectRules.BackingDataSource = &bknsdk.ResourceInfo{
					Type: rules.BackingDataSource.Type,
					ID:   rules.BackingDataSource.ID,
					Name: rules.BackingDataSource.Name,
				}
			}
			for _, rule := range rules.SourceMappingRules {
				indirectRules.SourceMappingRules = append(indirectRules.SourceMappingRules, bknsdk.MappingRule{
					SourceProperty: rule.SourceProp.Name,
					TargetProperty: rule.TargetProp.Name,
				})
			}
			for _, rule := range rules.TargetMappingRules {
				indirectRules.TargetMappingRules = append(indirectRules.TargetMappingRules, bknsdk.MappingRule{
					SourceProperty: rule.SourceProp.Name,
					TargetProperty: rule.TargetProp.Name,
				})
			}
			bknRel.MappingRules = indirectRules
			bknRel.DataProperties = toBKNDataProperties(rules.Properties)
		case *interfaces.FilteredCrossJoinMapping:
			filteredRules := &bknsdk.FilteredCrossJoinMapping{
				SourceCondition: toBKNCondCfg(rules.SourceCondition),
				TargetCondition: toBKNCondCfg(rules.TargetCondition),
			}
			bknRel.MappingRules = filteredRules
		default:
			logger.Errorf("Unknown mappingRules type: %T", rules)
		}
	}

	return bknRel
}

// ToADPActionType converts a BKN ActionType to an ADP ActionType.
func ToADPActionType(knID string, branch string, bknAction *bknsdk.BknActionType) *interfaces.ActionType {
	adpAction := &interfaces.ActionType{
		ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
			ATID:         bknAction.ID,
			ATName:       bknAction.Name,
			ActionType:   bknAction.ActionType,
			ActionIntent: bknAction.ActionIntent,
			ObjectTypeID: bknAction.BoundObject,
		},
		CommonInfo: interfaces.CommonInfo{
			Tags:    bknAction.Tags,
			Comment: bknAction.Description,
		},
		Aliases:   interfaces.NormalizeAliases(bknAction.Aliases),
		Lifecycle: toADPLifecycle(bknAction.Lifecycle),
		KNID:      knID,
		Branch:    branch,
	}
	if adpAction.ActionIntent == "" && bknAction.ActionType != "" {
		adpAction.ActionIntent = bknAction.ActionType
	}

	if cfg := bknAction.OperationConfig; cfg != nil {
		adpAction.OperationConfig = &interfaces.ActionOperationConfig{
			Type: cfg.Type, RelationTypeID: cfg.RelationTypeID, RelationOperation: cfg.RelationOperation,
			AnchorRole: cfg.AnchorRole, OtherObjectCondition: toADPActionCondCfg(cfg.OtherObjectCondition),
			EventClass: cfg.EventClass, Targets: toADPEventTargets(cfg.Targets),
		}
	}
	for _, ic := range bknAction.ImpactContracts {
		if ic == nil {
			continue
		}
		adpAction.ImpactContracts = append(adpAction.ImpactContracts, interfaces.ImpactContractItem{
			ObjectTypeID:      ic.ObjectTypeID,
			ExpectedOperation: ic.ExpectedOperation,
			Description:       ic.Description,
			AffectedFields:    append([]string(nil), ic.AffectedFields...),
		})
	}

	// Convert Affect.
	if bknAction.AffectObject != nil {
		adpAction.Affect = &interfaces.ActionAffect{
			ObjectTypeID: bknAction.AffectObject.ObjectType,
			Comment:      bknAction.AffectObject.Description,
		}
	}

	// Convert Condition.
	if bknAction.TriggerCondition != nil {
		adpAction.Condition = toADPActionCondCfg(bknAction.TriggerCondition)
	}

	// Convert ActionSource.
	if bknAction.ActionSource != nil {
		adpAction.ActionSource = interfaces.ActionSource{
			Type:      bknAction.ActionSource.Type,
			BoxID:     bknAction.ActionSource.BoxID,
			ToolID:    bknAction.ActionSource.ToolID,
			McpID:     bknAction.ActionSource.McpID,
			ToolName:  bknAction.ActionSource.ToolName,
			Statement: bknAction.ActionSource.Statement,
		}
		if adpAction.ActionSource.Type == bknsdk.ActionSourceToolEdits {
			adpAction.ActionSource.Type, adpAction.ActionSource.ApplyEdits = interfaces.ACTION_SOURCE_TYPE_TOOL, true
		}
	}

	// Convert Parameters.
	for _, param := range bknAction.Parameters {
		adpAction.Parameters = append(adpAction.Parameters, interfaces.Parameter{
			Name:        param.Name,
			Type:        param.Type,
			Source:      param.Source,
			Operation:   param.Operation,
			ValueFrom:   param.ValueFrom,
			Value:       param.Value,
			IfSystemGen: &param.IfSystemGen,
			Comment:     &param.Description,
			Required:    param.Required,
		})
	}

	// Convert Schedule.
	if bknAction.Schedule != nil {
		adpAction.Schedule = interfaces.Schedule{
			Type:       bknAction.Schedule.Type,
			Expression: bknAction.Schedule.Expression,
			Timezone:   bknAction.Schedule.Timezone,
		}
	}

	return adpAction
}

// ToBKNActionType converts an ADP ActionType to a BKN ActionType.
func ToBKNActionType(adpAction *interfaces.ActionType) *bknsdk.BknActionType {
	bknAction := &bknsdk.BknActionType{
		BknActionTypeFrontmatter: bknsdk.BknActionTypeFrontmatter{
			Type:         interfaces.MODULE_TYPE_ACTION_TYPE,
			ID:           adpAction.ATID,
			Name:         adpAction.ATName,
			Tags:         adpAction.Tags,
			ActionType:   adpAction.ActionType,
			ActionIntent: adpAction.ActionIntent,
			Aliases:      adpAction.Aliases,
			Lifecycle:    toBKNLifecycle(adpAction.Lifecycle),
		},
		Summary:     bknsdk.ExtractSummary(adpAction.Comment),
		Description: adpAction.Comment,
		BoundObject: adpAction.ObjectTypeID,
	}
	if bknAction.ActionIntent == "" && bknAction.ActionType != "" {
		bknAction.ActionIntent = bknAction.ActionType
	}
	if bknAction.ActionType == "" && bknAction.ActionIntent != "" {
		bknAction.ActionType = bknAction.ActionIntent
	}

	if cfg := adpAction.OperationConfig; cfg != nil {
		bknAction.OperationConfig = &bknsdk.ActionOperationConfig{
			Type: cfg.Type, RelationTypeID: cfg.RelationTypeID, RelationOperation: cfg.RelationOperation,
			AnchorRole: cfg.AnchorRole, OtherObjectCondition: toBKNActionCondCfg(cfg.OtherObjectCondition),
			EventClass: cfg.EventClass, Targets: toBKNEventTargets(cfg.Targets),
		}
	}
	for _, ic := range adpAction.ImpactContracts {
		bknAction.ImpactContracts = append(bknAction.ImpactContracts,
			&bknsdk.ImpactContractItem{
				ObjectTypeID:      ic.ObjectTypeID,
				ExpectedOperation: ic.ExpectedOperation,
				Description:       ic.Description,
				AffectedFields:    append([]string(nil), ic.AffectedFields...),
			},
		)
	}

	if adpAction.Affect != nil {
		bknAction.AffectObject = &bknsdk.ActionAffect{
			ObjectType:  adpAction.Affect.ObjectTypeID,
			Description: adpAction.Affect.Comment,
		}
	}
	// Convert Condition.
	if adpAction.Condition != nil {
		bknAction.TriggerCondition = toBKNActionCondCfg(adpAction.Condition)
	}

	// Convert ActionSource.
	if adpAction.ActionSource.Type != "" {
		bknAction.ActionSource = &bknsdk.ActionSource{
			Type:      adpAction.ActionSource.Type,
			BoxID:     adpAction.ActionSource.BoxID,
			ToolID:    adpAction.ActionSource.ToolID,
			McpID:     adpAction.ActionSource.McpID,
			ToolName:  adpAction.ActionSource.ToolName,
			Statement: adpAction.ActionSource.Statement,
		}
		if adpAction.AppliesEdits() {
			bknAction.ActionSource.Type = bknsdk.ActionSourceToolEdits
		}
	}

	// Convert Parameters.
	for _, adpParam := range adpAction.Parameters {
		param := bknsdk.Parameter{
			Name:      adpParam.Name,
			Type:      adpParam.Type,
			Source:    adpParam.Source,
			Operation: adpParam.Operation,
			ValueFrom: adpParam.ValueFrom,
			Value:     adpParam.Value,
			Required:  adpParam.Required,
		}
		if adpParam.Comment != nil {
			param.Description = *adpParam.Comment
		}
		if adpParam.IfSystemGen != nil {
			param.IfSystemGen = *adpParam.IfSystemGen
		}
		bknAction.Parameters = append(bknAction.Parameters, param)
	}

	// Convert Schedule.
	if adpAction.Schedule.Type != "" {
		bknAction.Schedule = &bknsdk.Schedule{
			Type:       adpAction.Schedule.Type,
			Expression: adpAction.Schedule.Expression,
			Timezone:   adpAction.Schedule.Timezone,
		}
	}
	// The execution subject, the rule version and the trial of a recognition action are the
	// platform's: a package does not carry them.

	return bknAction
}

// toADPEventTargets converts the targets of a recognition action.
func toADPEventTargets(targets *bknsdk.ActionEventTargets) *interfaces.ActionEventTargets {
	if targets == nil {
		return nil
	}
	converted := &interfaces.ActionEventTargets{}
	if c := targets.Cypher; c != nil {
		converted.Cypher = &interfaces.ActionCypherTargets{Query: c.Query, Parameters: toADPTargetParameters(c.Parameters)}
	}
	if f := targets.Function; f != nil {
		converted.Function = &interfaces.ActionFunctionTargets{BoxID: f.BoxID, ToolID: f.ToolID,
			Parameters: toADPTargetParameters(f.Parameters)}
	}
	if m := targets.Metric; m != nil {
		converted.Metric = &interfaces.ActionMetricTargets{MetricID: m.MetricID, Version: m.Version,
			Operator: m.Operator, Value: m.Value, SubjectKey: m.SubjectKey}
	}
	return converted
}

func toADPTargetParameters(parameters map[string]bknsdk.ActionTargetParameter) map[string]interfaces.ActionTargetParameter {
	if parameters == nil {
		return nil
	}
	converted := make(map[string]interfaces.ActionTargetParameter, len(parameters))
	for name, p := range parameters {
		converted[name] = interfaces.ActionTargetParameter{ValueFrom: p.ValueFrom, Value: p.Value}
	}
	return converted
}

// toBKNEventTargets converts the targets of a recognition action.
func toBKNEventTargets(targets *interfaces.ActionEventTargets) *bknsdk.ActionEventTargets {
	if targets == nil {
		return nil
	}
	converted := &bknsdk.ActionEventTargets{}
	if c := targets.Cypher; c != nil {
		converted.Cypher = &bknsdk.ActionCypherTargets{Query: c.Query, Parameters: toBKNTargetParameters(c.Parameters)}
	}
	if f := targets.Function; f != nil {
		converted.Function = &bknsdk.ActionFunctionTargets{BoxID: f.BoxID, ToolID: f.ToolID,
			Parameters: toBKNTargetParameters(f.Parameters)}
	}
	if m := targets.Metric; m != nil {
		converted.Metric = &bknsdk.ActionMetricTargets{MetricID: m.MetricID, Version: m.Version,
			Operator: m.Operator, Value: m.Value, SubjectKey: m.SubjectKey}
	}
	return converted
}

func toBKNTargetParameters(parameters map[string]interfaces.ActionTargetParameter) map[string]bknsdk.ActionTargetParameter {
	if parameters == nil {
		return nil
	}
	converted := make(map[string]bknsdk.ActionTargetParameter, len(parameters))
	for name, p := range parameters {
		converted[name] = bknsdk.ActionTargetParameter{ValueFrom: p.ValueFrom, Value: p.Value}
	}
	return converted
}

// ToADPRiskType converts a BKN RiskType to an ADP RiskType.
func ToADPRiskType(knID string, branch string, bknRisk *bknsdk.BknRiskType) *interfaces.RiskType {
	adpRisk := &interfaces.RiskType{
		RTID:   bknRisk.ID,
		RTName: bknRisk.Name,
		CommonInfo: interfaces.CommonInfo{
			Tags:          bknRisk.Tags,
			Comment:       bknRisk.Description,
			BKNRawContent: bknRisk.RawContent,
		},
		KNID:   knID,
		Branch: branch,
	}

	return adpRisk
}

// ToBKNRiskType converts an ADP RiskType to a BKN RiskType.
func ToBKNRiskType(adpRisk *interfaces.RiskType) *bknsdk.BknRiskType {
	bknRisk := &bknsdk.BknRiskType{
		BknRiskTypeFrontmatter: bknsdk.BknRiskTypeFrontmatter{
			Type: interfaces.MODULE_TYPE_RISK_TYPE,
			ID:   adpRisk.RTID,
			Name: adpRisk.RTName,
			Tags: adpRisk.Tags,
		},
		Summary:     bknsdk.ExtractSummary(adpRisk.Comment),
		Description: adpRisk.Comment,
	}

	return bknRisk
}

// ToADPConceptGroup converts a BKN ConceptGroup to an ADP ConceptGroup.
func ToADPConceptGroup(knID string, branch string, bknCG *bknsdk.BknConceptGroup) *interfaces.ConceptGroup {
	adpCG := &interfaces.ConceptGroup{
		CGID:   bknCG.ID,
		CGName: bknCG.Name,
		CommonInfo: interfaces.CommonInfo{
			Tags:    bknCG.Tags,
			Comment: bknCG.Description,
		},
		KNID:          knID,
		Branch:        branch,
		ObjectTypeIDs: bknCG.ObjectTypes,
	}

	return adpCG
}

// ToBKNConceptGroup converts an ADP ConceptGroup to a BKN ConceptGroup.
func ToBKNConceptGroup(adpCG *interfaces.ConceptGroup) *bknsdk.BknConceptGroup {
	bknCG := &bknsdk.BknConceptGroup{
		BknConceptGroupFrontmatter: bknsdk.BknConceptGroupFrontmatter{
			Type: interfaces.MODULE_TYPE_CONCEPT_GROUP,
			ID:   adpCG.CGID,
			Name: adpCG.CGName,
			Tags: adpCG.Tags,
		},
		Summary:     bknsdk.ExtractSummary(adpCG.Comment),
		Description: adpCG.Comment,
		ObjectTypes: adpCG.ObjectTypeIDs,
	}

	return bknCG
}

// toADPCondCfg converts a BKN CondCfg to an ADP CondCfg.
func toADPCondCfg(bknCond *bknsdk.CondCfg) *cond.CondCfg {
	if bknCond == nil {
		return nil
	}

	adpCond := &cond.CondCfg{
		Field:     bknCond.Field,
		Operation: bknCond.Operation,
		ValueFrom: bknCond.ValueFrom,
		Value:     bknCond.Value,
	}

	for _, subCond := range bknCond.SubConds {
		adpCond.SubConds = append(adpCond.SubConds, toADPCondCfg(subCond))
	}

	return adpCond
}

// toADPCondCfg converts a BKN CondCfg to an ADP CondCfg.
func toADPActionCondCfg(bknCond *bknsdk.ActionCondCfg) *interfaces.ActionCondCfg {
	if bknCond == nil {
		return nil
	}

	adpCond := &interfaces.ActionCondCfg{
		ObjectTypeID: bknCond.ObjectTypeID,
		Field:        bknCond.Field,
		Operation:    bknCond.Operation,
		ValueFrom:    bknCond.ValueFrom,
		Value:        bknCond.Value,
	}

	for _, subCond := range bknCond.SubConds {
		adpCond.SubConds = append(adpCond.SubConds, toADPActionCondCfg(subCond))
	}

	return adpCond
}

// toBKNCondCfg converts an ADP CondCfg to a BKN CondCfg.
func toBKNCondCfg(adpCond *cond.CondCfg) *bknsdk.CondCfg {
	if adpCond == nil {
		return nil
	}

	bknCond := &bknsdk.CondCfg{
		Field:     adpCond.Field,
		Operation: adpCond.Operation,
		ValueFrom: adpCond.ValueFrom,
		Value:     adpCond.Value,
	}

	for _, subCond := range adpCond.SubConds {
		bknCond.SubConds = append(bknCond.SubConds, toBKNCondCfg(subCond))
	}

	return bknCond
}

// toBKNCondCfg converts an ADP CondCfg to a BKN CondCfg.
func toBKNActionCondCfg(adpCond *interfaces.ActionCondCfg) *bknsdk.ActionCondCfg {
	if adpCond == nil {
		return nil
	}

	bknCond := &bknsdk.ActionCondCfg{
		ObjectTypeID: adpCond.ObjectTypeID,
		Field:        adpCond.Field,
		Operation:    adpCond.Operation,
		ValueFrom:    adpCond.ValueFrom,
		Value:        adpCond.Value,
	}

	for _, subCond := range adpCond.SubConds {
		bknCond.SubConds = append(bknCond.SubConds, toBKNActionCondCfg(subCond))
	}

	return bknCond
}

// toADPDataProperties converts the data properties of an object type or a relation type.
func toADPDataProperties(props []*bknsdk.DataProperty) []*interfaces.DataProperty {
	var out []*interfaces.DataProperty
	for _, dp := range props {
		adpDP := &interfaces.DataProperty{
			Name:        dp.Name,
			DisplayName: dp.DisplayName,
			Type:        dp.Type,
			Comment:     dp.Description,
			MaskRule:    dp.MaskRule,
			Aliases:     interfaces.NormalizeAliases(dp.Aliases),
			Semantic:    dp.Semantic,
			Required:    dp.Required,
			Constraints: toADPConstraints(dp.Constraints),
		}
		if dp.MappedField != "" {
			adpDP.MappedField = &interfaces.Field{
				Name: dp.MappedField,
			}
		}
		out = append(out, adpDP)
	}
	return out
}

// toBKNDataProperties converts the data properties of an object type or a relation type.
func toBKNDataProperties(props []*interfaces.DataProperty) []*bknsdk.DataProperty {
	var out []*bknsdk.DataProperty
	for _, adpDP := range props {
		if adpDP == nil {
			continue
		}
		dp := &bknsdk.DataProperty{
			Name:        adpDP.Name,
			DisplayName: adpDP.DisplayName,
			Type:        adpDP.Type,
			Description: adpDP.Comment,
			MaskRule:    adpDP.MaskRule,
			Aliases:     adpDP.Aliases,
			Semantic:    adpDP.Semantic,
			Required:    adpDP.Required,
			Constraints: toBKNConstraints(adpDP.Constraints),
		}
		if adpDP.MappedField != nil {
			dp.MappedField = adpDP.MappedField.Name
		}
		out = append(out, dp)
	}
	return out
}

// toADPLifecycle converts a lifecycle; nil, active, stays nil.
func toADPLifecycle(lc *bknsdk.Lifecycle) *interfaces.Lifecycle {
	if lc == nil {
		return nil
	}
	return interfaces.NormalizeLifecycle(&interfaces.Lifecycle{Status: lc.Status, Reason: lc.Reason, ReplacedBy: lc.ReplacedBy})
}

// toBKNLifecycle converts a lifecycle; nil, active, stays nil.
func toBKNLifecycle(lc *interfaces.Lifecycle) *bknsdk.Lifecycle {
	if lc == nil {
		return nil
	}
	return &bknsdk.Lifecycle{Status: lc.Status, Reason: lc.Reason, ReplacedBy: lc.ReplacedBy}
}

// toADPConstraints carries a property's ### Property Constraints into the stored model.
func toADPConstraints(c *bknsdk.PropertyConstraints) *interfaces.PropertyConstraints {
	if c == nil {
		return nil
	}
	out := &interfaces.PropertyConstraints{
		ValueType: c.ValueType, Pattern: c.Pattern, Unit: c.Unit, Unique: c.Unique, CRS: c.CRS, Timezone: c.Timezone,
	}
	if c.Range != nil {
		out.Range = &interfaces.ValueRange{Min: c.Range.Min, Max: c.Range.Max}
	}
	if c.Length != nil {
		out.Length = &interfaces.LengthRange{Min: c.Length.Min, Max: c.Length.Max}
	}
	return out
}

// toBKNConstraints carries stored constraints into the specification model. A bound read from JSON
// is a float64; a whole number goes back as an integer, so a 3.0 export writes 0, not 0.0.
func toBKNConstraints(c *interfaces.PropertyConstraints) *bknsdk.PropertyConstraints {
	if c.IsEmpty() {
		return nil
	}
	out := &bknsdk.PropertyConstraints{
		ValueType: c.ValueType, Pattern: c.Pattern, Unit: c.Unit, Unique: c.Unique, CRS: c.CRS, Timezone: c.Timezone,
	}
	if c.Range != nil {
		out.Range = &bknsdk.ValueRange{Min: rangeBound(c.Range.Min), Max: rangeBound(c.Range.Max)}
	}
	if c.Length != nil {
		out.Length = &bknsdk.LengthRange{Min: c.Length.Min, Max: c.Length.Max}
	}
	return out
}

func rangeBound(v any) any {
	switch n := v.(type) {
	case float64:
		if n == math.Trunc(n) && math.Abs(n) < 1<<53 {
			return int64(n)
		}
	case int:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return v
}

// ToADPValueType converts a BKN value type to the stored model.
func ToADPValueType(knID string, branch string, vt *bknsdk.BknValueType) *interfaces.ValueType {
	out := &interfaces.ValueType{
		VTID:   vt.ID,
		VTName: vt.Name,
		CommonInfo: interfaces.CommonInfo{
			Tags:          vt.Tags,
			Comment:       vt.Description,
			BKNRawContent: vt.RawContent,
		},
		KNID:     knID,
		Branch:   branch,
		BaseType: vt.BaseType,
		ValueTypeDefinition: interfaces.ValueTypeDefinition{
			Pattern: vt.Pattern,
			Unit:    vt.Unit,
		},
		ModuleType: interfaces.MODULE_TYPE_VALUE_TYPE,
	}
	if vt.Enum != nil {
		out.Enum = make([]*interfaces.ValueTypeEnumItem, 0, len(vt.Enum))
		for _, item := range vt.Enum {
			out.Enum = append(out.Enum, &interfaces.ValueTypeEnumItem{
				Value: item.Value, Display: item.Display, Deprecated: item.Deprecated, Description: item.Description,
			})
		}
	}
	if vt.Range != nil {
		out.Range = &interfaces.ValueRange{Min: vt.Range.Min, Max: vt.Range.Max}
	}
	if vt.Length != nil {
		out.Length = &interfaces.LengthRange{Min: vt.Length.Min, Max: vt.Length.Max}
	}
	return out
}

// ToBKNValueType converts a stored value type to the specification model.
func ToBKNValueType(vt *interfaces.ValueType) *bknsdk.BknValueType {
	out := &bknsdk.BknValueType{
		BknValueTypeFrontmatter: bknsdk.BknValueTypeFrontmatter{
			Type: interfaces.MODULE_TYPE_VALUE_TYPE,
			ID:   vt.VTID,
			Name: vt.VTName,
			Tags: vt.Tags,
		},
		Summary:     bknsdk.ExtractSummary(vt.Comment),
		Description: vt.Comment,
		BaseType:    vt.BaseType,
		Pattern:     vt.Pattern,
		Unit:        vt.Unit,
	}
	if vt.Enum != nil {
		out.Enum = make([]*bknsdk.ValueTypeEnumItem, 0, len(vt.Enum))
		for _, item := range vt.Enum {
			if item == nil {
				continue
			}
			out.Enum = append(out.Enum, &bknsdk.ValueTypeEnumItem{
				Value: item.Value, Display: item.Display, Deprecated: item.Deprecated, Description: item.Description,
			})
		}
	}
	if vt.Range != nil {
		out.Range = &bknsdk.ValueRange{Min: rangeBound(vt.Range.Min), Max: rangeBound(vt.Range.Max)}
	}
	if vt.Length != nil {
		out.Length = &bknsdk.LengthRange{Min: vt.Length.Min, Max: vt.Length.Max}
	}
	return out
}

// ValueTypeReferences lists the data properties of objectTypes whose constraints name vtID, in
// object type and property order.
func ValueTypeReferences(objectTypes []*interfaces.ObjectType, vtID string) []interfaces.ValueTypeReference {
	var refs []interfaces.ValueTypeReference
	for _, ot := range objectTypes {
		if ot == nil {
			continue
		}
		for _, p := range ot.DataProperties {
			if p != nil && p.Constraints != nil && p.Constraints.ValueType == vtID {
				refs = append(refs, interfaces.ValueTypeReference{
					ObjectTypeID: ot.OTID, ObjectTypeName: ot.OTName, Property: p.Name, PropertyType: p.Type,
				})
			}
		}
	}
	return refs
}

// ValueTypeReferenceCounts counts, per value type id, the data properties of objectTypes whose
// constraints name it. A value type nothing names is absent.
func ValueTypeReferenceCounts(objectTypes []*interfaces.ObjectType) map[string]int {
	counts := map[string]int{}
	for _, ot := range objectTypes {
		if ot == nil {
			continue
		}
		for _, p := range ot.DataProperties {
			if p != nil && p.Constraints != nil && p.Constraints.ValueType != "" {
				counts[p.Constraints.ValueType]++
			}
		}
	}
	return counts
}

// ToBKNEvent is the event configuration of an event class as the specification has it, which its
// checks read; nil for nil.
func ToBKNEvent(event *interfaces.ObjectTypeEvent) *bknsdk.ObjectTypeEvent {
	if event == nil {
		return nil
	}
	spec := &bknsdk.ObjectTypeEvent{
		Source:       event.Source,
		Subject:      event.Subject,
		Severity:     event.Severity,
		MergeHours:   event.MergeHours,
		HandlingNote: event.HandlingNote,
	}
	for _, handling := range event.Handlings {
		spec.Handlings = append(spec.Handlings, bknsdk.EventHandling{
			ActionTypeID: handling.ActionTypeID, Mode: handling.Mode, Parameters: toBKNHandlingParameters(handling.Parameters),
		})
	}
	if escalation := event.Escalation; escalation != nil {
		spec.Escalation = &bknsdk.EventEscalation{AfterHours: escalation.AfterHours, Severity: escalation.Severity}
		if action := escalation.Action; action != nil {
			spec.Escalation.Action = &bknsdk.EventEscalationAction{
				ActionTypeID: action.ActionTypeID, Parameters: toBKNHandlingParameters(action.Parameters),
			}
		}
	}
	return spec
}

// ToADPEvent is the event configuration of an event class as the platform keeps it; nil for nil.
func ToADPEvent(spec *bknsdk.ObjectTypeEvent) *interfaces.ObjectTypeEvent {
	if spec == nil {
		return nil
	}
	event := &interfaces.ObjectTypeEvent{
		Source:       spec.Source,
		Subject:      spec.Subject,
		Severity:     spec.Severity,
		MergeHours:   spec.MergeHours,
		HandlingNote: spec.HandlingNote,
	}
	for _, handling := range spec.Handlings {
		event.Handlings = append(event.Handlings, interfaces.ObjectTypeEventHandling{
			ActionTypeID: handling.ActionTypeID, Mode: handling.Mode, Parameters: toADPHandlingParameters(handling.Parameters),
		})
	}
	if escalation := spec.Escalation; escalation != nil {
		event.Escalation = &interfaces.ObjectTypeEventEscalation{AfterHours: escalation.AfterHours, Severity: escalation.Severity}
		if action := escalation.Action; action != nil {
			event.Escalation.Action = &interfaces.ObjectTypeEventEscalationAction{
				ActionTypeID: action.ActionTypeID, Parameters: toADPHandlingParameters(action.Parameters),
			}
		}
	}
	return event
}

func toBKNHandlingParameters(parameters map[string]interfaces.ObjectTypeEventHandlingParameter) map[string]bknsdk.EventHandlingParameter {
	if len(parameters) == 0 {
		return nil
	}
	converted := make(map[string]bknsdk.EventHandlingParameter, len(parameters))
	for name, parameter := range parameters {
		converted[name] = bknsdk.EventHandlingParameter{ValueFrom: parameter.ValueFrom, Value: parameter.Value}
	}
	return converted
}

func toADPHandlingParameters(parameters map[string]bknsdk.EventHandlingParameter) map[string]interfaces.ObjectTypeEventHandlingParameter {
	if len(parameters) == 0 {
		return nil
	}
	converted := make(map[string]interfaces.ObjectTypeEventHandlingParameter, len(parameters))
	for name, parameter := range parameters {
		converted[name] = interfaces.ObjectTypeEventHandlingParameter{ValueFrom: parameter.ValueFrom, Value: parameter.Value}
	}
	return converted
}
