// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package factory provides connector factory for creating data source connectors.
package factory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/remote"
)

var (
	cFactoryOnce sync.Once
	cFactory     interfaces.ConnectorFactory

	// ErrConnectorUnavailable indicates that the requested connector is not
	// implemented by the running binary. Database records can outlive connector
	// implementations during a binary downgrade, so this condition must not
	// prevent the service from starting.
	ErrConnectorUnavailable = errors.New("connector unavailable in this binary")

	// ErrConnectorEntitlementDenied indicates that the connector implementation
	// exists in this binary but requires an edition unavailable to this process.
	ErrConnectorEntitlementDenied = errors.New("connector entitlement denied")

	// ErrConnectorDisabled indicates that an otherwise available connector is
	// disabled by its persisted connector-type configuration.
	ErrConnectorDisabled = errors.New("connector disabled")
)

// ConnectorFactory creates and manages data source connectors
// Supports two modes: local and remote
// -local: A connector that runs built-in within the vega-backend process
// -remote: A connector that runs as an independent service and is invoked via HTTP
type connectorFactory struct {
	mu sync.RWMutex

	appSetting *common.AppSetting
	cta        interfaces.ConnectorTypeAccess // Database Access layer

	connectors                map[string]interfaces.Connector // Built-in connector builder
	connectorRequiredEditions map[string]licverify.Edition

	localConnectorsFrozen bool
}

// NewConnectorFactory creates the process-wide connector factory in assembly state.
func NewConnectorFactory(appSetting *common.AppSetting) interfaces.ConnectorFactory {
	cFactoryOnce.Do(func() {
		cFactory = &connectorFactory{
			appSetting:                appSetting,
			cta:                       logics.CTA,
			connectors:                make(map[string]interfaces.Connector),
			connectorRequiredEditions: make(map[string]licverify.Edition),
		}
	})
	return cFactory
}

// RegisterConnector is a registered connector builder
func (cf *connectorFactory) RegisterConnector(ctx context.Context, tp string, ct *interfaces.ConnectorType) error {
	cf.mu.Lock()
	defer cf.mu.Unlock()

	connector, exist := cf.connectors[tp]
	if exist {
		if err := cf.validateConnectorRegistration(tp, ct, connector); err != nil {
			return err
		}
		if ct.Mode == interfaces.ConnectorModeLocal {
			connector.SetEnabled(ct.Enabled)
		} else {
			connector := remote.NewRemoteConnector(ct)
			cf.connectors[tp] = connector
		}
	} else {
		if ct.Mode == interfaces.ConnectorModeLocal {
			return fmt.Errorf("local connector %s:%s not implemented: %w", tp, ct.Name, ErrConnectorUnavailable)
		} else {
			connector := remote.NewRemoteConnector(ct)
			cf.connectors[tp] = connector
		}
	}
	return nil
}

func (cf *connectorFactory) validateConnectorRegistration(tp string, ct *interfaces.ConnectorType, connector interfaces.Connector) error {
	if tp != ct.Type {
		return fmt.Errorf("connector registration key mismatch: key=%s, requested=%s", tp, ct.Type)
	}
	registeredMode := connector.GetMode()
	registeredCategory := connector.GetCategory()
	if registeredMode != ct.Mode {
		return fmt.Errorf("connector type %s mode mismatch: registered=%s, requested=%s",
			ct.Type, registeredMode, ct.Mode)
	}
	if registeredCategory != ct.Category {
		return fmt.Errorf("connector type %s category mismatch: registered=%s, requested=%s",
			ct.Type, registeredCategory, ct.Category)
	}
	return nil
}

// ValidateConnectorTypeRegistration validates a connector type registration
// against the implementations assembled in the running binary. Field
// definitions are intentionally not resolved here; they are read on demand by
// GetConnectorFieldConfig.
func (cf *connectorFactory) ValidateConnectorTypeRegistration(ct *interfaces.ConnectorType) error {
	if ct == nil {
		return fmt.Errorf("connector type registration is nil")
	}

	cf.mu.RLock()
	defer cf.mu.RUnlock()

	connector, exists := cf.connectors[ct.Type]
	if exists {
		if err := cf.validateConnectorRegistration(ct.Type, ct, connector); err != nil {
			return err
		}
	}
	if ct.Mode == interfaces.ConnectorModeRemote {
		return nil
	}

	if !exists {
		return fmt.Errorf("local connector %s:%s not implemented: %w", ct.Type, ct.Name, ErrConnectorUnavailable)
	}

	return nil
}

// GetConnectorFieldConfig returns runtime field semantics without applying
// registration validation or mutating connector registration state.
func (cf *connectorFactory) GetConnectorFieldConfig(ctx context.Context, ct *interfaces.ConnectorType) (map[string]interfaces.ConnectorFieldConfig, error) {
	if ct == nil {
		return nil, fmt.Errorf("connector type is nil")
	}
	if ct.Mode == interfaces.ConnectorModeRemote {
		return remote.GetFieldConfig(ctx, ct)
	}

	cf.mu.RLock()
	defer cf.mu.RUnlock()
	connector, exists := cf.connectors[ct.Type]
	if !exists {
		return nil, fmt.Errorf("local connector %s:%s not implemented: %w", ct.Type, ct.Name, ErrConnectorUnavailable)
	}
	if minimumEdition, hasMinimumEdition := cf.connectorRequiredEditions[ct.Type]; hasMinimumEdition && !entitlement.AtLeast(minimumEdition) {
		return nil, fmt.Errorf("local connector %s:%s requires edition %s: %w", ct.Type, ct.Name, minimumEdition, ErrConnectorEntitlementDenied)
	}
	if err := cf.validateConnectorRegistration(ct.Type, ct, connector); err != nil {
		return nil, err
	}
	return connector.GetFieldConfig(), nil
}

// DeleteConnector deletes the connector builder
func (cf *connectorFactory) DeleteConnector(tp string) {
	cf.mu.Lock()
	defer cf.mu.Unlock()

	connector, exist := cf.connectors[tp]
	if !exist {
		logger.Infof("Skip runtime connector deletion for %s: not registered in this process", tp)
		return
	}
	if connector.GetMode() == interfaces.ConnectorModeLocal {
		// Local connectors represent capabilities compiled into the binary.
		// Deleting their database registration must not remove the implementation.
		logger.Infof("Skip runtime connector deletion for %s: local connector implementations cannot be removed", tp)
		return
	}
	delete(cf.connectors, tp)
}

func (cf *connectorFactory) SetConnectorEnabled(tp string, enabled bool) {
	cf.mu.Lock()
	defer cf.mu.Unlock()

	connector, exist := cf.connectors[tp]
	if exist {
		connector.SetEnabled(enabled)
		return
	}
	logger.Infof("Skip runtime enabled update for connector %s: not registered in this process", tp)
}

// GetConnectorAvailability reads runtime state and declared capabilities
// from one registry snapshot without opening a source connection.
func (cf *connectorFactory) GetConnectorAvailability(tp string) interfaces.ConnectorAvailability {
	cf.mu.RLock()
	defer cf.mu.RUnlock()

	connector, exists := cf.connectors[tp]
	if !exists {
		return interfaces.ConnectorAvailability{}
	}
	minimumEdition, hasMinimumEdition := cf.connectorRequiredEditions[tp]
	return interfaces.ConnectorAvailability{
		Available:       !hasMinimumEdition || entitlement.AtLeast(minimumEdition),
		Enabled:         connector.GetEnabled(),
		RequiredEdition: minimumEdition,
		SupportDiscover: connector.SupportDiscover(),
	}
}

// CreateConnector creates connector instances based on the type name
func (cf *connectorFactory) CreateConnectorInstance(ctx context.Context, tp string, cfg interfaces.ConnectorConfig) (interfaces.Connector, error) {
	cf.mu.Lock()
	defer cf.mu.Unlock()

	if connector, ok := cf.connectors[tp]; ok {
		if minimumEdition, hasMinimumEdition := cf.connectorRequiredEditions[tp]; hasMinimumEdition && !entitlement.AtLeast(minimumEdition) {
			return nil, fmt.Errorf("connector %s requires edition %s: %w", tp, minimumEdition, ErrConnectorEntitlementDenied)
		}
		if !connector.GetEnabled() {
			return nil, fmt.Errorf("connector %s is disabled: %w", tp, ErrConnectorDisabled)
		}

		cntor, err := connector.New(cfg)
		if err != nil {
			return nil, err
		}
		return cntor, nil
	}
	return nil, fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
}

// ValidateBuildSchema 复用已注册 builder，只读校验 schema，无需连接配置或源端 I/O。
func (cf *connectorFactory) ValidateBuildSchema(tp string, resource *interfaces.Resource) error {
	cf.mu.RLock()
	defer cf.mu.RUnlock()
	connector, ok := cf.connectors[tp]
	if !ok {
		return fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	if minimumEdition, exists := cf.connectorRequiredEditions[tp]; exists && !entitlement.AtLeast(minimumEdition) {
		return fmt.Errorf("connector %s requires edition %s: %w", tp, minimumEdition, ErrConnectorEntitlementDenied)
	}
	if !connector.GetEnabled() {
		return fmt.Errorf("connector %s is disabled: %w", tp, ErrConnectorDisabled)
	}
	if err := connector.ValidateBuildSchema(resource); err != nil {
		return err
	}
	return validateDatetimeKeySources(tp, connector, resource)
}

// validateDatetimeKeySources 只允许连接器确认无时区的源列作日期时间主键。
// 带时区的列在会话时区切换或夏令时回拨时读数会变化，文档 ID 无法保持稳定。
func validateDatetimeKeySources(tp string, connector interfaces.Connector, resource *interfaces.Resource) error {
	if resource == nil || resource.IndexConfig == nil {
		return nil
	}
	checker, supported := connector.(interfaces.ZonelessDatetimeKeyConnector)
	for _, field := range resource.IndexConfig.PrimaryKeyFields {
		i := slices.IndexFunc(resource.SchemaDefinition, func(property *interfaces.Property) bool {
			return property != nil && property.Name == field
		})
		if i < 0 {
			continue
		}
		property := resource.SchemaDefinition[i]
		if property.Type != interfaces.DataType_Datetime && property.Type != interfaces.DataType_Timestamp {
			continue
		}
		if !supported {
			return fmt.Errorf("primary key field %q: connector %s does not support %s primary keys", field, tp, property.Type)
		}
		if !checker.IsZonelessDatetimeType(property.OriginalType) {
			return fmt.Errorf("primary key field %q has source type %q, which carries a time zone; only zone-less date-time columns can be primary keys",
				field, property.OriginalType)
		}
	}
	return nil
}

// ValidateFilterCondition 直接复用连接器的完整条件转换，不访问源端。
func (cf *connectorFactory) ValidateFilterCondition(tp string, condition interfaces.FilterCondition, resource *interfaces.Resource) error {
	if condition == nil {
		return nil
	}
	cf.mu.RLock()
	defer cf.mu.RUnlock()

	connector, ok := cf.connectors[tp]
	if !ok {
		return fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	if minimumEdition, exists := cf.connectorRequiredEditions[tp]; exists && !entitlement.AtLeast(minimumEdition) {
		return fmt.Errorf("connector %s requires edition %s: %w", tp, minimumEdition, ErrConnectorEntitlementDenied)
	}
	if !connector.GetEnabled() {
		return fmt.Errorf("connector %s is disabled: %w", tp, ErrConnectorDisabled)
	}
	switch converter := connector.(type) {
	case interfaces.TableConnector:
		columns, err := table.ColumnMetadata(resource)
		if err != nil {
			return err
		}
		_, err = converter.ConvertFilterCondition(condition, resource.SchemaDefinition, columns)
		return err
	case interfaces.IndexConnector:
		_, err := converter.ConvertFilterCondition(condition, resource.SchemaDefinition)
		return err
	default:
		return interfaces.NewConditionBuildError("connector %s does not support filter condition conversion", tp)
	}
}

// ConvertSQLFilterCondition 为 SQL View 保留完整条件转换的结构化输出。
func (cf *connectorFactory) ConvertSQLFilterCondition(tp string, condition interfaces.FilterCondition, source *interfaces.Resource) (sqlbuilder.SqlNode, error) {
	if condition == nil {
		return nil, nil //nolint:nilnil // 无固定过滤时不产生 SQL 条件。
	}
	cf.mu.RLock()
	defer cf.mu.RUnlock()
	connector, ok := cf.connectors[tp]
	if !ok {
		return nil, fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	if minimumEdition, exists := cf.connectorRequiredEditions[tp]; exists && !entitlement.AtLeast(minimumEdition) {
		return nil, fmt.Errorf("connector %s requires edition %s: %w", tp, minimumEdition, ErrConnectorEntitlementDenied)
	}
	if !connector.GetEnabled() {
		return nil, fmt.Errorf("connector %s is disabled: %w", tp, ErrConnectorDisabled)
	}
	converter, ok := connector.(interfaces.TableConnector)
	if !ok || source == nil || (source.Category != interfaces.ResourceCategoryTable &&
		source.Category != interfaces.ResourceCategoryLogicalView) {
		return nil, interfaces.NewConditionBuildError("SQL filter conversion requires a table connector and a table or logical view source")
	}
	// 视图的直接投影列以公开列名携带原生元数据，计算列可以没有对应的源列。
	columns, err := table.ColumnMetadata(source)
	if err != nil {
		return nil, err
	}
	return converter.ConvertFilterCondition(condition, source.SchemaDefinition, columns)
}

// ValidateFilterability 只校验显式开启的字段，复用注册连接器且不创建源端连接。
func (cf *connectorFactory) ValidateFilterability(tp string, resource *interfaces.Resource) error {
	enabled := false
	for _, property := range resource.SchemaDefinition {
		if property.Filterable != nil && *property.Filterable {
			enabled = true
			break
		}
	}
	if !enabled {
		return nil
	}

	cf.mu.RLock()
	defer cf.mu.RUnlock()

	connector, ok := cf.connectors[tp]
	if !ok {
		return fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	if minimum, exists := cf.connectorRequiredEditions[tp]; exists && !entitlement.AtLeast(minimum) {
		return fmt.Errorf("connector %s requires edition %s: %w", tp, minimum, ErrConnectorEntitlementDenied)
	}
	if !connector.GetEnabled() {
		return fmt.Errorf("connector %s is disabled: %w", tp, ErrConnectorDisabled)
	}

	switch connector := connector.(type) {
	case interfaces.TableConnector:
		columns, err := table.ColumnMetadata(resource)
		if err != nil {
			return err
		}
		return table.ValidateFilterability(resource, connector, columns)
	case interfaces.IndexConnector:
		return connector.ValidateFilterability(resource)
	case interfaces.FilesetConnector:
		return connector.ValidateFilterability(resource)
	default:
		return interfaces.NewConditionBuildError("connector %s does not support field filterability validation", tp)
	}
}

// SupportDiscover reads discovery capability without creating a source connection.
func (cf *connectorFactory) SupportDiscover(tp string) (bool, error) {
	cf.mu.RLock()
	defer cf.mu.RUnlock()
	connector, ok := cf.connectors[tp]
	if !ok {
		return false, fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	return connector.SupportDiscover(), nil
}

// GetSensitiveFields delegates configuration-specific protection paths without creating a source instance.
func (cf *connectorFactory) GetSensitiveFields(tp string, cfg interfaces.ConnectorConfig) ([]string, error) {
	cf.mu.RLock()
	defer cf.mu.RUnlock()

	connector, ok := cf.connectors[tp]
	if !ok {
		return nil, fmt.Errorf("connector %s not found: %w", tp, ErrConnectorUnavailable)
	}
	return connector.GetSensitiveFields(cfg)
}
