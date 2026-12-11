// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package logics contains business logic implementations.
package logics

import (
	"database/sql"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

var (
	DB    *sql.DB
	AA    interfaces.AuthAccess
	BAA   interfaces.BknAgentAccess
	BSA   interfaces.BuildScheduleAccess
	BTA   interfaces.BuildTaskAccess
	CA    interfaces.CatalogAccess
	CHCSA interfaces.CatalogHealthCheckScheduleAccess
	CTA   interfaces.ConnectorTypeAccess
	DSA   interfaces.DiscoverScheduleAccess
	DTA   interfaces.DiscoverTaskAccess
	KA    interfaces.KafkaAccess
	MFA   interfaces.ModelFactoryAccess
	PA    interfaces.PermissionAccess
	PAA   interfaces.ProxyAuthorizationAccess
	RA    interfaces.ResourceAccess
	SUTA  interfaces.SemanticUnderstandingTaskAccess
	UMA   interfaces.UserMgmtAccess

	// NP publishes in-app notifications; nil while they are off.
	NP notify.Publisher
)

func SetDB(db *sql.DB) {
	DB = db
}

func SetNotifyPublisher(np notify.Publisher) {
	NP = np
}

func SetAuthAccess(aa interfaces.AuthAccess) {
	AA = aa
}

func SetBuildTaskAccess(bta interfaces.BuildTaskAccess) {
	BTA = bta
}

func SetBuildScheduleAccess(bsa interfaces.BuildScheduleAccess) {
	BSA = bsa
}

func SetCatalogAccess(ca interfaces.CatalogAccess) {
	CA = ca
}

func SetCatalogHealthCheckScheduleAccess(chcsa interfaces.CatalogHealthCheckScheduleAccess) {
	CHCSA = chcsa
}

func SetConnectorTypeAccess(cta interfaces.ConnectorTypeAccess) {
	CTA = cta
}

func SetDiscoverScheduleAccess(dsa interfaces.DiscoverScheduleAccess) {
	DSA = dsa
}

func SetDiscoverTaskAccess(dta interfaces.DiscoverTaskAccess) {
	DTA = dta
}

func SetKafkaAccess(ka interfaces.KafkaAccess) {
	KA = ka
}

func SetModelFactoryAccess(mfa interfaces.ModelFactoryAccess) {
	MFA = mfa
}

func SetPermissionAccess(pa interfaces.PermissionAccess) {
	PA = pa
}

func SetProxyAuthorizationAccess(paa interfaces.ProxyAuthorizationAccess) {
	PAA = paa
}

func SetResourceAccess(ra interfaces.ResourceAccess) {
	RA = ra
}

func SetBknAgentAccess(baa interfaces.BknAgentAccess) {
	BAA = baa
}

func SetSemanticUnderstandingTaskAccess(suta interfaces.SemanticUnderstandingTaskAccess) {
	SUTA = suta
}

func SetUserMgmtAccess(uma interfaces.UserMgmtAccess) {
	UMA = uma
}
