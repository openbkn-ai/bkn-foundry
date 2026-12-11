// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

const conceptSyncPageLimit = 1000

var (
	cSyncerOnce sync.Once
	cSyncer     *ConceptSyncer
)

type ConceptSyncer struct {
	appSetting *common.AppSetting
	ata        interfaces.ActionTypeAccess
	cga        interfaces.ConceptGroupAccess
	mfs        interfaces.ModelFactoryService
	kna        interfaces.KNAccess
	vbs        interfaces.VegaBackendService
	ota        interfaces.ObjectTypeAccess
	rta        interfaces.RelationTypeAccess
	riskTypeA  interfaces.RiskTypeAccess
	// knva and db tell versioned networks apart; the syncer leaves those to the version service.
	knva interfaces.KNVersionAccess
	db   *sql.DB

	cachedDefaultModel *interfaces.SmallModel
	cleanupAfter       knBranch // Last branch given a cleanup batch.
}

// getDefaultModel caches the model for the current sync round. The syncer
// processes several concept types in one pass, all of which use the same model.
func (cs *ConceptSyncer) getDefaultModel(ctx context.Context) (*interfaces.SmallModel, error) {
	if cs.cachedDefaultModel != nil {
		return cs.cachedDefaultModel, nil
	}

	model, err := cs.mfs.GetDefaultModel(ctx)
	if err != nil || model == nil {
		return model, err
	}
	cs.cachedDefaultModel = model
	return model, nil
}

func (cs *ConceptSyncer) resetDefaultModelCache() {
	cs.cachedDefaultModel = nil
}

func NewConceptSyncer(appSetting *common.AppSetting) *ConceptSyncer {
	cSyncerOnce.Do(func() {
		cSyncer = &ConceptSyncer{
			appSetting: appSetting,
			ata:        logics.ATA,
			mfs:        model_factory.NewModelFactoryService(appSetting, logics.MFA),
			kna:        logics.KNA,
			cga:        logics.CGA,
			vbs:        vega_backend.NewVegaBackendService(appSetting, logics.VBA),
			ota:        logics.OTA,
			rta:        logics.RTA,
			riskTypeA:  logics.RiskTypeAccess,
			knva:       logics.KNVA,
			db:         logics.DB,
		}
	})
	return cSyncer
}

// KNDetailInfo contains knowledge-network detail information.
type KNDetailInfo struct {
	NetworkInfo   map[string]any `json:"network_info"`
	ObjectTypes   []SimpleItem   `json:"object_types"`
	RelationTypes []SimpleItem   `json:"relation_types"`
	ActionTypes   []SimpleItem   `json:"action_types"`
	ConceptGroups []SimpleItem   `json:"concept_groups"`
}

// SimpleItem is a simplified item retaining only id, name, tag, and comment.
type SimpleItem struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Tags    []string `json:"tags"`
	Comment string   `json:"comment"`

	// for relation types
	SourceObjectTypeName string `json:"source_object_type_name,omitempty"`
	TargetObjectTypeName string `json:"target_object_type_name,omitempty"`

	// for action types
	ObjectTypeName string `json:"object_type_name,omitempty"`
}

// GeneratorTicker schedules business knowledge-network detail generation.
func (cs *ConceptSyncer) Start() {
	for {
		err := cs.handleKNs()
		if err != nil {
			logger.Errorf("[handleKNs] Failed: %v", err)
		}
		time.Sleep(5 * time.Minute)
	}
}

// handleKNs synchronizes non-versioned knowledge networks with their concept index.
func (cs *ConceptSyncer) handleKNs() error {
	defer func() {
		if rerr := recover(); rerr != nil {
			logger.Errorf("[handleKNs] Failed: %v", rerr)
			debug.PrintStack()
			return
		}
	}()

	logger.Debug("[handleKNs] Start")
	cs.resetDefaultModelCache()

	ctx := context.Background()

	knsInDB, err := cs.kna.GetAllKNs(ctx)
	if err != nil {
		logger.Errorf("Failed to list knowledge networks: %v", err)
		return err
	}

	knsInDataset, err := cs.getAllKNsFromDataset(ctx)
	if err != nil {
		logger.Errorf("Failed to list knowledge networks in dataset: %v", err)
		return err
	}

	versioned, err := cs.versionedKNIDs(ctx)
	if err != nil {
		logger.Errorf("Failed to list versioned knowledge networks: %v", err)
		return err
	}

	var cleanup []conceptCleanupScope
	for _, knInDB := range knsInDB {
		need_update := false
		knInDataset, exist := knsInDataset[knBranch{knInDB.KNID, knInDB.Branch}]
		// Definition writes and version operations keep the concept index of every branch
		// of a versioned network under the network lock; rebuilding it here from rows read
		// earlier could bring back what a publish or reset removed.
		if versioned[knInDB.KNID] {
			if !exist {
				logger.Warnf("Versioned knowledge network %s (%s %s) has no concept document; rebuild its index through the version service",
					knInDB.KNName, knInDB.KNID, knInDB.Branch)
			}
			continue
		}
		if !exist {
			need_update = true
		} else if knInDB.UpdateTime != knInDataset.UpdateTime {
			need_update = true
		}

		err := cs.handleKnowledgeNetwork(ctx, knInDB, need_update, &cleanup)
		if err != nil {
			logger.Errorf("Failed to handle knowledge network %s (%s %s): %v", knInDB.KNName, knInDB.KNID, knInDB.Branch, err)
			continue
		}
	}

	cs.reconcileConceptOrphans(ctx, cleanup)

	logger.Info("handle KNs completed")
	return nil
}

// handleKnowledgeNetwork processes one knowledge network.
func (cs *ConceptSyncer) handleKnowledgeNetwork(ctx context.Context, kn *interfaces.KN, need_update bool, cleanup *[]conceptCleanupScope) error {
	logger.Debugf("Handle knowledge network: %s (%s %s), %s", kn.KNName, kn.KNID, kn.Branch)

	// Get the object-type list.
	objectTypes, ot_need_update, otOrphans, err := cs.handleObjectTypes(ctx, kn.KNID, kn.Branch)
	if err != nil {
		logger.Errorf("Failed to handle object types %s %s: %v", kn.KNID, kn.Branch, err)
		return err
	}

	// Get the relation-type list.
	relationTypes, rt_need_update, rtOrphans, err := cs.handleRelationTypes(ctx, kn.KNID, kn.Branch)
	if err != nil {
		logger.Errorf("Failed to handle relation types %s %s: %v", kn.KNID, kn.Branch, err)
		return err
	}

	// Get the action-type list.
	actionTypes, at_need_update, atOrphans, err := cs.handleActionTypes(ctx, kn.KNID, kn.Branch)
	if err != nil {
		logger.Errorf("Failed to handle action types %s %s: %v", kn.KNID, kn.Branch, err)
		return err
	}

	conceptGroups, cg_need_update, err := cs.handleConceptGroups(ctx, kn.KNID, kn.Branch)
	if err != nil {
		logger.Errorf("Failed to handle concept groups %s %s: %v", kn.KNID, kn.Branch, err)
		return err
	}

	riskTypes, rtRisk_need_update, err := cs.handleRiskTypes(ctx, kn.KNID, kn.Branch)
	if err != nil {
		logger.Errorf("Failed to handle risk types %s %s: %v", kn.KNID, kn.Branch, err)
		return err
	}

	if cleanup != nil && len(otOrphans)+len(rtOrphans)+len(atOrphans) > 0 {
		*cleanup = append(*cleanup, conceptCleanupScope{
			branch:     knBranch{kn.KNID, kn.Branch},
			candidates: slices.Concat(otOrphans, rtOrphans, atOrphans),
		})
	}

	if !need_update && !ot_need_update && !rt_need_update && !at_need_update && !cg_need_update && !rtRisk_need_update {
		logger.Debugf("Knowledge network %s (%s %s) does not need update", kn.KNName, kn.KNID, kn.Branch)
		return nil
	}

	kn.ObjectTypes = objectTypes
	kn.RelationTypes = relationTypes
	kn.ActionTypes = actionTypes
	kn.ConceptGroups = conceptGroups
	kn.RiskTypes = riskTypes

	bknNetwork := logics.ToBKNNetWork(kn)
	kn.BKNRawContent = bknsdk.SerializeBknNetwork(bknNetwork)

	// Update knowledge-network details.
	written, err := cs.writeKNDetail(ctx, kn)
	if err != nil {
		logger.Errorf("Failed to update KN detail for %s (%s %s): %v", kn.KNName, kn.KNID, kn.Branch, err)
		return err
	}
	if !written {
		return nil
	}

	err = cs.insertDatasetDataForKN(ctx, kn)
	if err != nil {
		logger.Errorf("Failed to insert dataset data for KN %s (%s %s): %v", kn.KNName, kn.KNID, kn.Branch, err)
		return err
	}

	logger.Debugf("Generated KN detail for %s (%s %s): %s", kn.KNName, kn.KNID, kn.Branch, kn.BKNRawContent)
	return nil
}

// versionedKNIDs returns the networks that have a version state. Without version access
// wired in, no network is versioned.
func (cs *ConceptSyncer) versionedKNIDs(ctx context.Context) (map[string]bool, error) {
	versioned := map[string]bool{}
	if cs.knva == nil {
		return versioned, nil
	}
	ids, err := cs.knva.ListVersionedKNIDs(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		versioned[id] = true
	}
	return versioned, nil
}

// writeKNDetail writes the network row of one branch and reports whether it did. It holds
// the network lock and reads the version state under it, so a network whose versioning was
// enabled after this round listed the versioned ones is not written. The lock is on the main
// row: writing main takes it exclusively, as version operations do, since upgrading a share
// lock on the row it then updates can deadlock with them; other branches take it in share
// mode. A branch row that is gone is not written either.
func (cs *ConceptSyncer) writeKNDetail(ctx context.Context, kn *interfaces.KN) (bool, error) {
	if cs.knva == nil || cs.db == nil {
		return true, cs.kna.UpdateKNDetail(ctx, nil, kn.KNID, kn.Branch, kn.BKNRawContent)
	}
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := cs.knva.LockNetwork(ctx, tx, kn.KNID, kn.Branch == interfaces.MAIN_BRANCH); err != nil {
		return false, err
	}
	state, err := cs.knva.GetState(ctx, tx, kn.KNID, false)
	if err != nil {
		return false, err
	}
	if state != nil {
		logger.Infof("Knowledge network %s (%s %s) became versioned during the sync round; left to the version service",
			kn.KNName, kn.KNID, kn.Branch)
		return false, nil
	}
	if err := cs.kna.UpdateKNDetail(ctx, tx, kn.KNID, kn.Branch, kn.BKNRawContent); err != nil {
		if errors.Is(err, common.ErrRowNotFound) {
			logger.Infof("Knowledge network %s (%s %s) is gone; nothing to sync", kn.KNName, kn.KNID, kn.Branch)
			return false, nil
		}
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

// handleObjectTypes gets object types for a knowledge network.
func (cs *ConceptSyncer) handleObjectTypes(ctx context.Context, knID string,
	branch string) ([]*interfaces.ObjectType, bool, []conceptOrphan, error) {

	logger.Debugf("Handle object types for knowledge network %s %s", knID, branch)
	objectTypesInDB, err := cs.ota.GetAllObjectTypesByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ObjectType{}, false, nil, err
	}

	objectTypesInDataset, err := cs.getAllObjectTypesFromDatasetByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ObjectType{}, false, nil, err
	}

	need_update := false
	add_list := []*interfaces.ObjectType{}
	for _, otInDB := range objectTypesInDB {
		otInDataset, exist := objectTypesInDataset[otInDB.OTID]
		if !exist {
			add_list = append(add_list, otInDB)
		} else if otInDB.UpdateTime != otInDataset.UpdateTime {
			add_list = append(add_list, otInDB)
		}
	}
	if len(add_list) > 0 {
		logger.Debugf("Need add (%d) object types to dataset", len(add_list))
		need_update = true
	}

	err = cs.insertDatasetDataForObjectTypes(ctx, add_list)
	if err != nil {
		return []*interfaces.ObjectType{}, false, nil, err
	}

	// Property documents of the object types whose own document is current. Those of the
	// object types just written were written with them.
	if err := cs.syncPropertyIndex(ctx, knID, branch, objectTypesInDB, add_list); err != nil {
		return []*interfaces.ObjectType{}, false, nil, err
	}

	arrObjectTypes := make([]*interfaces.ObjectType, 0, len(objectTypesInDB))
	for _, otInDB := range objectTypesInDB {
		arrObjectTypes = append(arrObjectTypes, otInDB)
	}

	logger.Debugf("Handle object types for knowledge network %s %s done", knID, branch)
	return arrObjectTypes, need_update, findConceptOrphans(interfaces.MODULE_TYPE_OBJECT_TYPE, objectTypesInDB, objectTypesInDataset), nil
}

// handleRelationTypes gets relation types for a knowledge network.
func (cs *ConceptSyncer) handleRelationTypes(ctx context.Context, knID string,
	branch string) ([]*interfaces.RelationType, bool, []conceptOrphan, error) {
	logger.Debugf("Handle relation types for knowledge network %s %s", knID, branch)
	relationTypesInDB, err := cs.rta.GetAllRelationTypesByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.RelationType{}, false, nil, err
	}

	relationTypesInDataset, err := cs.getAllRelationTypesFromDatasetByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.RelationType{}, false, nil, err
	}

	need_update := false
	add_list := []*interfaces.RelationType{}
	for _, rtInDB := range relationTypesInDB {
		rtInDataset, exist := relationTypesInDataset[rtInDB.RTID]
		if !exist {
			add_list = append(add_list, rtInDB)
		} else if rtInDB.UpdateTime != rtInDataset.UpdateTime {
			add_list = append(add_list, rtInDB)
		}
	}
	if len(add_list) > 0 {
		logger.Debugf("Need add (%d) relation types to dataset", len(add_list))
		need_update = true
	}

	err = cs.insertDatasetDataForRelationTypes(ctx, add_list)
	if err != nil {
		return []*interfaces.RelationType{}, false, nil, err
	}

	arrRelationTypes := make([]*interfaces.RelationType, 0, len(relationTypesInDB))
	for _, rtInDB := range relationTypesInDB {
		arrRelationTypes = append(arrRelationTypes, rtInDB)
	}

	logger.Debugf("Handle relation types for knowledge network %s %s done", knID, branch)
	return arrRelationTypes, need_update, findConceptOrphans(interfaces.MODULE_TYPE_RELATION_TYPE, relationTypesInDB, relationTypesInDataset), nil
}

// handleActionTypes gets action types for a knowledge network.
func (cs *ConceptSyncer) handleActionTypes(ctx context.Context, knID string,
	branch string) ([]*interfaces.ActionType, bool, []conceptOrphan, error) {
	logger.Debugf("Handle action types for knowledge network %s %s", knID, branch)
	actionTypesInDB, err := cs.ata.GetAllActionTypesByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ActionType{}, false, nil, err
	}

	actionTypesInDataset, err := cs.getAllActionTypesFromDatasetByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ActionType{}, false, nil, err
	}

	need_update := false
	add_list := []*interfaces.ActionType{}
	for _, atInDB := range actionTypesInDB {
		atInDataset, exist := actionTypesInDataset[atInDB.ATID]
		if !exist {
			add_list = append(add_list, atInDB)
		} else if atInDB.UpdateTime != atInDataset.UpdateTime {
			add_list = append(add_list, atInDB)
		}
	}
	if len(add_list) > 0 {
		logger.Debugf("Need add (%d) action types to dataset", len(add_list))
		need_update = true
	}

	err = cs.insertDatasetDataForActionTypes(ctx, add_list)
	if err != nil {
		return []*interfaces.ActionType{}, false, nil, err
	}

	arrActionTypes := make([]*interfaces.ActionType, 0, len(actionTypesInDB))
	for _, atInDB := range actionTypesInDB {
		arrActionTypes = append(arrActionTypes, atInDB)
	}

	logger.Debugf("Handle action types for knowledge network %s %s done", knID, branch)
	return arrActionTypes, need_update, findConceptOrphans(interfaces.MODULE_TYPE_ACTION_TYPE, actionTypesInDB, actionTypesInDataset), nil
}

// handleRiskTypes gets risk types for a knowledge network.
func (cs *ConceptSyncer) handleRiskTypes(ctx context.Context, knID string, branch string) ([]*interfaces.RiskType, bool, error) {
	if cs.riskTypeA == nil {
		return []*interfaces.RiskType{}, false, nil
	}
	logger.Debugf("Handle risk types for knowledge network %s %s", knID, branch)
	riskTypesInDB, err := cs.riskTypeA.GetAllRiskTypesByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.RiskType{}, false, err
	}

	riskTypesInDataset, err := cs.getAllRiskTypesFromDatasetByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.RiskType{}, false, err
	}

	need_update := false
	add_list := []*interfaces.RiskType{}
	for _, rtInDB := range riskTypesInDB {
		rtInDataset, exist := riskTypesInDataset[rtInDB.RTID]
		if !exist {
			add_list = append(add_list, rtInDB)
		} else if rtInDB.UpdateTime != rtInDataset.UpdateTime {
			add_list = append(add_list, rtInDB)
		}
	}
	if len(add_list) > 0 {
		logger.Debugf("Need add (%d) risk types to dataset", len(add_list))
		need_update = true
	}

	err = cs.insertDatasetDataForRiskTypes(ctx, add_list)
	if err != nil {
		return []*interfaces.RiskType{}, false, err
	}

	arrRiskTypes := append([]*interfaces.RiskType{}, riskTypesInDB...)

	logger.Debugf("Handle risk types for knowledge network %s %s done", knID, branch)
	return arrRiskTypes, need_update, nil
}

// handleConceptGroups gets concept groups for a knowledge network.
func (cs *ConceptSyncer) handleConceptGroups(ctx context.Context, knID string,
	branch string) ([]*interfaces.ConceptGroup, bool, error) {

	logger.Debugf("Handle concept groups for knowledge network %s %s", knID, branch)
	conceptGroupsInDB, err := cs.cga.GetAllConceptGroupsByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ConceptGroup{}, false, err
	}

	conceptGroupsInDataset, err := cs.getAllConceptGroupsFromDatasetByKnID(ctx, knID, branch)
	if err != nil {
		return []*interfaces.ConceptGroup{}, false, err
	}

	need_update := false
	add_list := []*interfaces.ConceptGroup{}
	for _, cgInDB := range conceptGroupsInDB {
		cgInDataset, exist := conceptGroupsInDataset[cgInDB.CGID]
		if !exist {
			add_list = append(add_list, cgInDB)
		} else if cgInDB.UpdateTime != cgInDataset.UpdateTime {
			add_list = append(add_list, cgInDB)
		}
	}
	if len(add_list) > 0 {
		logger.Debugf("Need add (%d) concept groups to dataset", len(add_list))
		need_update = true
	}

	err = cs.insertDatasetDataForConceptGroups(ctx, add_list)
	if err != nil {
		return []*interfaces.ConceptGroup{}, false, err
	}

	// Retain only id, name, tag, and comment.
	arrConceptGroups := make([]*interfaces.ConceptGroup, 0, len(conceptGroupsInDB))
	for _, cgInDB := range conceptGroupsInDB {
		arrConceptGroups = append(arrConceptGroups, cgInDB)
	}

	logger.Debugf("Handle concept groups for knowledge network %s %s done", knID, branch)
	return arrConceptGroups, need_update, nil
}

func (cs *ConceptSyncer) insertDatasetDataForKN(ctx context.Context, kn *interfaces.KN) error {
	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{kn.KNName}
		words = append(words, kn.Tags...)
		words = append(words, kn.Comment, kn.BKNRawContent)
		word := strings.Join(words, "\n")

		defaultModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, defaultModel, []string{word})
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		kn.Vector = vectors[0].Vector
	}

	docid := interfaces.GenerateConceptDocuemtnID(kn.KNID, interfaces.MODULE_TYPE_KN, kn.KNID, kn.Branch)
	kn.ModuleType = interfaces.MODULE_TYPE_KN

	// Child concepts have documents of their own. Embedded here, their free-typed
	// values (e.g. action-type parameters) can conflict in the mapping (#1710).
	networkDoc := *kn
	networkDoc.ConceptGroups = nil
	networkDoc.ObjectTypes = nil
	networkDoc.RelationTypes = nil
	networkDoc.ActionTypes = nil
	networkDoc.RiskTypes = nil
	networkDoc.ObjectMetrics = nil

	// Convert to map for dataset
	docBytes, err := jsoncodec.Marshal(&networkDoc)
	if err != nil {
		logger.Errorf("Failed to marshal KN: %s", err.Error())
		return err
	}

	var doc map[string]any
	if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
		logger.Errorf("Failed to unmarshal KN: %s", err.Error())
		return err
	}

	// Set document ID
	doc["_id"] = docid

	err = cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc})
	if err != nil {
		logger.Errorf("WriteDatasetDocument error: %s", err.Error())
		return err
	}

	return nil
}

func (cs *ConceptSyncer) insertDatasetDataForObjectTypes(ctx context.Context, objectTypes []*interfaces.ObjectType) error {
	if len(objectTypes) == 0 {
		return nil
	}

	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, objectType := range objectTypes {
			arr := []string{objectType.OTName}
			// Aliases follow the name; without them the text is as before.
			arr = append(arr, objectType.Aliases...)
			arr = append(arr, objectType.Tags...)
			arr = append(arr, objectType.Comment, objectType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		if len(vectors) != len(objectTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(objectTypes), len(vectors))
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(objectTypes), len(vectors))
		}

		for i, objectType := range objectTypes {
			objectType.Vector = vectors[i].Vector
		}
	}

	for _, objectType := range objectTypes {
		docid := interfaces.GenerateConceptDocuemtnID(objectType.KNID, interfaces.MODULE_TYPE_OBJECT_TYPE,
			objectType.OTID, objectType.Branch)
		objectType.ModuleType = interfaces.MODULE_TYPE_OBJECT_TYPE

		// Convert to map for dataset
		docBytes, err := jsoncodec.Marshal(objectType)
		if err != nil {
			logger.Errorf("Failed to marshal ObjectType: %s", err.Error())
			return err
		}

		var doc map[string]any
		if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
			logger.Errorf("Failed to unmarshal ObjectType: %s", err.Error())
			return err
		}

		interfaces.IndexLifecycleStatus(doc)
		if err := interfaces.EncodeIndexedConstraints(doc); err != nil {
			logger.Errorf("Failed to encode data_properties constraints: %s", err.Error())
			return err
		}
		// Serialize logic_properties[].parameters to JSON string
		if logicProps, ok := doc["logic_properties"].([]any); ok {
			for _, lp := range logicProps {
				if lpMap, ok := lp.(map[string]any); ok {
					if params, exists := lpMap["parameters"]; exists {
						paramsBytes, err := jsoncodec.Marshal(params)
						if err != nil {
							logger.Errorf("Failed to marshal logic_properties parameters: %s", err.Error())
							return err
						}
						lpMap["parameters"] = string(paramsBytes)
					}
				}
			}
		}

		// Set document ID
		doc["_id"] = docid
		if err := cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc}); err != nil {
			logger.Errorf("WriteDatasetDocument error: %s", err.Error())
			return err
		}
	}

	if err := object_type.WritePropertyIndex(conceptSyncVegaContext(ctx), cs.vbs, cs.propertyEmbedder(), objectTypes); err != nil {
		logger.Errorf("WritePropertyIndex error: %s", err.Error())
		return err
	}
	return nil
}

// propertyEmbedder embeds property documents with the default small model, or is nil when it is
// not enabled.
func (cs *ConceptSyncer) propertyEmbedder() object_type.EmbedFunc {
	if !cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		return nil
	}
	return func(ctx context.Context, texts []string) ([]*cond.VectorResp, error) {
		model, err := cs.getDefaultModel(ctx)
		if err != nil {
			return nil, err
		}
		return cs.mfs.GetVector(ctx, model, texts)
	}
}

// syncPropertyIndex rewrites the property documents of the object types of one branch whose
// documents are missing or older than the object type, leaving out those in written, whose
// documents were just written. It fills in the property documents of the object types indexed
// before property documents existed, and repairs a property write that failed.
func (cs *ConceptSyncer) syncPropertyIndex(ctx context.Context, knID, branch string,
	objectTypes map[string]*interfaces.ObjectType, written []*interfaces.ObjectType) error {
	skip := make(map[string]bool, len(written))
	for _, objectType := range written {
		skip[objectType.OTID] = true
	}
	candidates := []*interfaces.ObjectType{}
	for _, otID := range slices.Sorted(maps.Keys(objectTypes)) {
		objectType := objectTypes[otID]
		if !skip[otID] && len(object_type.PropertyDocumentIDs(objectType)) > 0 {
			candidates = append(candidates, objectType)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	indexed, err := cs.getPropertyIndexTimesByKnID(ctx, knID, branch)
	if err != nil {
		return err
	}
	stale := []*interfaces.ObjectType{}
	for _, objectType := range candidates {
		times, ok := indexed[objectType.OTID]
		if !ok || len(times) != 1 || !times[objectType.UpdateTime] {
			stale = append(stale, objectType)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	logger.Debugf("Need rewrite property documents of (%d) object types of %s %s", len(stale), knID, branch)
	return object_type.WritePropertyIndex(conceptSyncVegaContext(ctx), cs.vbs, cs.propertyEmbedder(), stale)
}

// getPropertyIndexTimesByKnID reads the update_time each property document of one branch carries,
// by object type. An object type whose documents were all written together has one.
func (cs *ConceptSyncer) getPropertyIndexTimesByKnID(ctx context.Context, knID, branch string) (map[string]map[int64]bool, error) {
	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{"field": "kn_id", "operation": "==", "value": knID, "value_from": "const"},
			{"field": "branch", "operation": "==", "value": branch, "value_from": "const"},
			{"field": "module_type", "operation": "==", "value": interfaces.MODULE_TYPE_DATA_PROPERTY, "value_from": "const"},
		},
	}
	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition, "object_type_id", "update_time")
	if err != nil {
		return nil, err
	}
	times := map[string]map[int64]bool{}
	for _, entry := range entries {
		otID, _ := entry["object_type_id"].(string)
		if otID == "" {
			continue
		}
		var updateTime int64
		if err := mapstructure.WeakDecode(entry["update_time"], &updateTime); err != nil {
			return nil, err
		}
		if times[otID] == nil {
			times[otID] = map[int64]bool{}
		}
		times[otID][updateTime] = true
	}
	return times, nil
}

func (cs *ConceptSyncer) insertDatasetDataForActionTypes(ctx context.Context, actionTypes []*interfaces.ActionType) error {
	if len(actionTypes) == 0 {
		return nil
	}

	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, actionType := range actionTypes {
			arr := []string{actionType.ATName}
			// Aliases follow the name; without them the text is as before.
			arr = append(arr, actionType.Aliases...)
			arr = append(arr, actionType.Tags...)
			arr = append(arr, actionType.Comment, actionType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		if len(vectors) != len(actionTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(actionTypes), len(vectors))
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(actionTypes), len(vectors))
		}

		for i, actionType := range actionTypes {
			actionType.Vector = vectors[i].Vector
		}
	}

	for _, actionType := range actionTypes {
		docid := interfaces.GenerateConceptDocuemtnID(actionType.KNID, interfaces.MODULE_TYPE_ACTION_TYPE,
			actionType.ATID, actionType.Branch)
		actionType.ModuleType = interfaces.MODULE_TYPE_ACTION_TYPE

		// Convert to map for dataset
		docBytes, err := jsoncodec.Marshal(actionType)
		if err != nil {
			logger.Errorf("Failed to marshal ActionType: %s", err.Error())
			return err
		}

		var doc map[string]any
		if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
			logger.Errorf("Failed to unmarshal ActionType: %s", err.Error())
			return err
		}
		interfaces.IndexLifecycleStatus(doc)

		// Serialize parameters to JSON string
		if params, exists := doc["parameters"]; exists {
			paramsBytes, err := jsoncodec.Marshal(params)
			if err != nil {
				logger.Errorf("Failed to marshal action_type parameters: %s", err.Error())
				return err
			}
			doc["parameters"] = string(paramsBytes)
		}

		// Serialize condition to JSON string
		if cond, exists := doc["condition"]; exists && cond != nil {
			condBytes, err := jsoncodec.Marshal(cond)
			if err != nil {
				logger.Errorf("Failed to marshal action_type condition: %s", err.Error())
				return err
			}
			doc["condition"] = string(condBytes)
		}

		// Set document ID
		doc["_id"] = docid
		if err := cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc}); err != nil {
			logger.Errorf("WriteDatasetDocument error: %s", err.Error())
			return err
		}
	}

	return nil
}

func (cs *ConceptSyncer) insertDatasetDataForRelationTypes(ctx context.Context, relationTypes []*interfaces.RelationType) error {
	if len(relationTypes) == 0 {
		return nil
	}

	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, relationType := range relationTypes {
			arr := []string{relationType.RTName}
			// Declarations come right after the name; without them the text is what it was.
			if relationType.ReverseName != "" {
				arr = append(arr, relationType.ReverseName)
			}
			arr = append(arr, relationType.Aliases...)
			arr = append(arr, relationType.Tags...)
			arr = append(arr, relationType.Comment, relationType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		if len(vectors) != len(relationTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(relationTypes), len(vectors))
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(relationTypes), len(vectors))
		}

		for i, relationType := range relationTypes {
			relationType.Vector = vectors[i].Vector
		}
	}

	for _, relationType := range relationTypes {
		docid := interfaces.GenerateConceptDocuemtnID(relationType.KNID, interfaces.MODULE_TYPE_RELATION_TYPE,
			relationType.RTID, relationType.Branch)
		relationType.ModuleType = interfaces.MODULE_TYPE_RELATION_TYPE

		// Convert to map for dataset
		docBytes, err := jsoncodec.Marshal(relationType)
		if err != nil {
			logger.Errorf("Failed to marshal RelationType: %s", err.Error())
			return err
		}

		var doc map[string]any
		if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
			logger.Errorf("Failed to unmarshal RelationType: %s", err.Error())
			return err
		}
		interfaces.IndexLifecycleStatus(doc)
		if err := interfaces.EncodeIndexedConstraints(doc); err != nil {
			logger.Errorf("Failed to encode relation property constraints: %s", err.Error())
			return err
		}

		// Set document ID
		doc["_id"] = docid
		if err := cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc}); err != nil {
			logger.Errorf("WriteDatasetDocument error: %s", err.Error())
			return err
		}
	}

	return nil
}

func (cs *ConceptSyncer) insertDatasetDataForConceptGroups(ctx context.Context, conceptGroups []*interfaces.ConceptGroup) error {
	if len(conceptGroups) == 0 {
		return nil
	}

	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, conceptGroup := range conceptGroups {
			arr := []string{conceptGroup.CGName}
			arr = append(arr, conceptGroup.Tags...)
			arr = append(arr, conceptGroup.Comment, conceptGroup.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		if len(vectors) != len(conceptGroups) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(conceptGroups), len(vectors))
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(conceptGroups), len(vectors))
		}

		for i, conceptGroup := range conceptGroups {
			conceptGroup.Vector = vectors[i].Vector
		}
	}

	for _, conceptGroup := range conceptGroups {
		docid := interfaces.GenerateConceptDocuemtnID(conceptGroup.KNID, interfaces.MODULE_TYPE_CONCEPT_GROUP,
			conceptGroup.CGID, conceptGroup.Branch)
		conceptGroup.ModuleType = interfaces.MODULE_TYPE_CONCEPT_GROUP

		// Convert to map for dataset
		docBytes, err := jsoncodec.Marshal(conceptGroup)
		if err != nil {
			logger.Errorf("Failed to marshal ConceptGroup: %s", err.Error())
			return err
		}

		var doc map[string]any
		if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
			logger.Errorf("Failed to unmarshal ConceptGroup: %s", err.Error())
			return err
		}

		// Set document ID
		doc["_id"] = docid
		if err := cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc}); err != nil {
			logger.Errorf("WriteDatasetDocument error: %s", err.Error())
			return err
		}
	}

	return nil
}

func (cs *ConceptSyncer) insertDatasetDataForRiskTypes(ctx context.Context, riskTypes []*interfaces.RiskType) error {
	if len(riskTypes) == 0 {
		return nil
	}

	if cs.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, riskType := range riskTypes {
			arr := []string{riskType.RTName}
			arr = append(arr, riskType.Tags...)
			arr = append(arr, riskType.Comment, riskType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := cs.getDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			return err
		}
		vectors, err := cs.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			return err
		}

		if len(vectors) != len(riskTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(riskTypes), len(vectors))
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(riskTypes), len(vectors))
		}

		for i, riskType := range riskTypes {
			riskType.Vector = vectors[i].Vector
		}
	}

	for _, riskType := range riskTypes {
		docid := interfaces.GenerateConceptDocuemtnID(riskType.KNID, interfaces.MODULE_TYPE_RISK_TYPE,
			riskType.RTID, riskType.Branch)
		riskType.ModuleType = interfaces.MODULE_TYPE_RISK_TYPE

		// Convert to map for dataset
		docBytes, err := jsoncodec.Marshal(riskType)
		if err != nil {
			logger.Errorf("Failed to marshal RiskType: %s", err.Error())
			return err
		}

		var doc map[string]any
		if err := jsoncodec.Unmarshal(docBytes, &doc); err != nil {
			logger.Errorf("Failed to unmarshal RiskType: %s", err.Error())
			return err
		}

		// Set document ID
		doc["_id"] = docid
		if err := cs.vbs.WriteConceptDatasetDocument(conceptSyncVegaContext(ctx), interfaces.DatasetDocument{ID: docid, Document: doc}); err != nil {
			logger.Errorf("WriteDatasetDocument error: %s", err.Error())
			return err
		}
	}

	return nil
}

// conceptSyncVegaContext identifies the platform actor for concept index I/O.
func conceptSyncVegaContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: interfaces.ADMIN_ACCOUNT_ID, Type: interfaces.ADMIN_ACCOUNT_TYPE,
	})
}

// queryAllDatasetEntries reads every entry matching filterCondition, with outputFields only when
// some are given.
func (cs *ConceptSyncer) queryAllDatasetEntries(ctx context.Context, filterCondition map[string]any,
	outputFields ...string) ([]map[string]any, error) {
	params := &interfaces.ResourceDataQueryParams{
		FilterCondition: filterCondition,
		Sort:            []*interfaces.SortParams{{Field: "id", Direction: "asc"}},
		Paging:          interfaces.ResourceDataPagingRequest{Mode: "cursor", Limit: conceptSyncPageLimit},
		OutputFields:    outputFields,
	}
	entries := make([]map[string]any, 0)
	for {
		response, err := cs.vbs.QueryConceptDatasetData(conceptSyncVegaContext(ctx), params)
		if err != nil {
			return nil, err
		}
		entries = append(entries, response.Entries...)
		if response.Paging == nil || response.Paging.NextCursor == nil {
			return entries, nil
		}
		params = &interfaces.ResourceDataQueryParams{Paging: interfaces.ResourceDataPagingRequest{Cursor: *response.Paging.NextCursor}}
	}
}

// knBranch identifies one branch of a knowledge network; each has its own concept document.
type knBranch struct{ id, branch string }

func (cs *ConceptSyncer) getAllKNsFromDataset(ctx context.Context) (map[knBranch]*interfaces.KN, error) {
	filterCondition := map[string]any{
		"field":      "module_type",
		"operation":  "==",
		"value":      interfaces.MODULE_TYPE_KN,
		"value_from": "const",
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[knBranch]*interfaces.KN{}, err
	}

	kns := map[knBranch]*interfaces.KN{}
	for _, entry := range entries {
		kn := interfaces.KN{}
		err := mapstructure.Decode(entry, &kn)
		if err != nil {
			return map[knBranch]*interfaces.KN{}, err
		}

		kns[knBranch{kn.KNID, kn.Branch}] = &kn
	}

	return kns, nil
}

func (cs *ConceptSyncer) getAllObjectTypesFromDatasetByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.ObjectType, error) {

	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{
				"field":      "kn_id",
				"operation":  "==",
				"value":      knID,
				"value_from": "const",
			},
			{
				"field":      "branch",
				"operation":  "==",
				"value":      branch,
				"value_from": "const",
			},
			{
				"field":      "module_type",
				"operation":  "==",
				"value":      interfaces.MODULE_TYPE_OBJECT_TYPE,
				"value_from": "const",
			},
		},
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[string]*interfaces.ObjectType{}, err
	}

	objectTypes := map[string]*interfaces.ObjectType{}
	for _, entry := range entries {
		if err := interfaces.DecodeIndexedConstraints(entry); err != nil {
			logger.Errorf("Failed to decode data_properties constraints: %s", err.Error())
			return map[string]*interfaces.ObjectType{}, err
		}
		// Deserialize logic_properties[].parameters from JSON string
		if logicProps, ok := entry["logic_properties"].([]any); ok {
			for _, lp := range logicProps {
				if lpMap, ok := lp.(map[string]any); ok {
					if paramsStr, exists := lpMap["parameters"]; exists {
						if paramsStrStr, ok := paramsStr.(string); ok {
							var params []interfaces.Parameter
							if err := jsoncodec.Unmarshal([]byte(paramsStrStr), &params); err != nil {
								logger.Errorf("Failed to unmarshal logic_properties parameters: %s", err.Error())
								return map[string]*interfaces.ObjectType{}, err
							}
							lpMap["parameters"] = params
						}
					}
				}
			}
		}

		objectType := interfaces.ObjectType{}
		err := mapstructure.Decode(entry, &objectType)
		if err != nil {
			return map[string]*interfaces.ObjectType{}, err
		}

		objectTypes[objectType.OTID] = &objectType
	}

	return objectTypes, nil
}

func (cs *ConceptSyncer) getAllRelationTypesFromDatasetByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.RelationType, error) {

	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{
				"field":      "kn_id",
				"operation":  "==",
				"value":      knID,
				"value_from": "const",
			},
			{
				"field":      "branch",
				"operation":  "==",
				"value":      branch,
				"value_from": "const",
			},
			{
				"field":      "module_type",
				"operation":  "==",
				"value":      interfaces.MODULE_TYPE_RELATION_TYPE,
				"value_from": "const",
			},
		},
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[string]*interfaces.RelationType{}, err
	}

	relationTypes := map[string]*interfaces.RelationType{}
	for _, entry := range entries {
		relationType := interfaces.RelationType{}
		err = mapstructure.Decode(entry, &relationType)
		if err != nil {
			return map[string]*interfaces.RelationType{}, err
		}

		relationTypes[relationType.RTID] = &relationType
	}

	return relationTypes, nil
}

func (cs *ConceptSyncer) getAllActionTypesFromDatasetByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.ActionType, error) {

	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{
				"field":      "kn_id",
				"operation":  "==",
				"value":      knID,
				"value_from": "const",
			},
			{
				"field":      "branch",
				"operation":  "==",
				"value":      branch,
				"value_from": "const",
			},
			{
				"field":      "module_type",
				"operation":  "==",
				"value":      interfaces.MODULE_TYPE_ACTION_TYPE,
				"value_from": "const",
			},
		},
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[string]*interfaces.ActionType{}, err
	}

	actionTypes := map[string]*interfaces.ActionType{}
	for _, entry := range entries {
		// Deserialize condition from JSON string
		if condStr, exists := entry["condition"]; exists {
			if condStrStr, ok := condStr.(string); ok && condStrStr != "" {
				var condCfg interfaces.ActionCondCfg
				if err := jsoncodec.Unmarshal([]byte(condStrStr), &condCfg); err != nil {
					logger.Errorf("Failed to unmarshal action_type condition: %s", err.Error())
					return map[string]*interfaces.ActionType{}, err
				}
				entry["condition"] = &condCfg
			} else if condStr == nil {
				entry["condition"] = nil
			}
		}

		// Deserialize parameters from JSON string
		if paramsStr, exists := entry["parameters"]; exists {
			if paramsStrStr, ok := paramsStr.(string); ok {
				var params []interfaces.Parameter
				if err := jsoncodec.Unmarshal([]byte(paramsStrStr), &params); err != nil {
					logger.Errorf("Failed to unmarshal action_type parameters: %s", err.Error())
					return map[string]*interfaces.ActionType{}, err
				}
				entry["parameters"] = params
			}
		}

		actionType := interfaces.ActionType{}
		err = mapstructure.Decode(entry, &actionType)
		if err != nil {
			return map[string]*interfaces.ActionType{}, err
		}

		actionTypes[actionType.ATID] = &actionType
	}

	return actionTypes, nil
}

func (cs *ConceptSyncer) getAllRiskTypesFromDatasetByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.RiskType, error) {

	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{
				"field":      "kn_id",
				"operation":  "==",
				"value":      knID,
				"value_from": "const",
			},
			{
				"field":      "branch",
				"operation":  "==",
				"value":      branch,
				"value_from": "const",
			},
			{
				"field":      "module_type",
				"operation":  "==",
				"value":      interfaces.MODULE_TYPE_RISK_TYPE,
				"value_from": "const",
			},
		},
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[string]*interfaces.RiskType{}, err
	}

	riskTypes := map[string]*interfaces.RiskType{}
	for _, entry := range entries {
		riskType := interfaces.RiskType{}
		err := mapstructure.Decode(entry, &riskType)
		if err != nil {
			return map[string]*interfaces.RiskType{}, err
		}

		riskTypes[riskType.RTID] = &riskType
	}

	return riskTypes, nil
}

func (cs *ConceptSyncer) getAllConceptGroupsFromDatasetByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.ConceptGroup, error) {

	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{
				"field":      "kn_id",
				"operation":  "==",
				"value":      knID,
				"value_from": "const",
			},
			{
				"field":      "branch",
				"operation":  "==",
				"value":      branch,
				"value_from": "const",
			},
			{
				"field":      "module_type",
				"operation":  "==",
				"value":      interfaces.MODULE_TYPE_CONCEPT_GROUP,
				"value_from": "const",
			},
		},
	}

	entries, err := cs.queryAllDatasetEntries(ctx, filterCondition)
	if err != nil {
		return map[string]*interfaces.ConceptGroup{}, err
	}

	conceptGroups := map[string]*interfaces.ConceptGroup{}
	for _, entry := range entries {
		conceptGroup := interfaces.ConceptGroup{}
		err := mapstructure.Decode(entry, &conceptGroup)
		if err != nil {
			return map[string]*interfaces.ConceptGroup{}, err
		}

		conceptGroups[conceptGroup.CGID] = &conceptGroup
	}

	return conceptGroups, nil
}
