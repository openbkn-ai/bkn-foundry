// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/adminwrite"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/audit"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

const adminPathPrefix = "/api/safe/v1/admin/"

// A committed directory change can be followed by failed external cleanup.
// Preserve its business fact independently of the cleanup's HTTP response.
const ctxAuditCommittedStatus = "audit_committed_status"

// maxAuditBody caps how much of the request body the audit middleware buffers
// for the Detail snapshot — enough for any normal admin payload, bounded so a
// huge body can't blow up memory or the column.
const maxAuditBody = 64 << 10

// maxAuditDetail caps the stored Detail string (the column is 2048).
const maxAuditDetail = 2000

// auditRecordTimeout bounds one audit write once it is detached from the
// request's cancellation.
const auditRecordTimeout = 10 * time.Second

// sensitiveBodyKeys are masked in the audit Detail snapshot so credentials never
// land in the trail.
var auditKeyNormalizer = strings.NewReplacer("_", "", "-", "")
var sensitiveBodyKeys = map[string]bool{
	"password": true, "newpassword": true, "oldpassword": true, "secret": true,
	"clientsecret": true, "webhooksecret": true, "accesstoken": true,
	"refreshtoken": true, "idtoken": true, "token": true, "assertion": true,
	"privatekey": true, "apikey": true,
}

func redactAuditSecrets(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			canonical := auditKeyNormalizer.Replace(strings.ToLower(key))
			if sensitiveBodyKeys[canonical] {
				value[key] = "***"
			} else {
				redactAuditSecrets(child)
			}
		}
	case []any:
		for _, child := range value {
			redactAuditSecrets(child)
		}
	}
}

// auditMiddleware records every mutating (non-GET) admin request that reaches a
// handler — i.e. one that already passed RequireAdmin, so the accessor id is
// set. It buffers the request body up front (restoring it for the handler), runs
// the request, then records actor/action/target, the resulting status, and a
// redacted Detail snapshot of the body. Recording errors are attached to the gin
// context (logged) but never fail the request: auditing must not break the
// operation it audits. Read requests are skipped, so the audit-log read endpoint
// itself produces no entries (no feedback loop).
type auditBatchRecorder interface {
	RecordBatch(context.Context, []audit.Entry) error
}

func auditMiddleware(store auditBatchRecorder, dir *directory.Service, db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Every normal audit fact has an authenticated actor. A caller that
		// reaches this middleware without one is not allowed into the business
		// audit stream; it may still complete its request normally.
		if c.GetString(ctxAccessorID) == "" {
			c.Next()
			return
		}
		requestID := ensureRequestID(c)
		var raw []byte
		if isAuditedManagementOperation(c.Request.Method, c.FullPath()) && c.Request.Body != nil {
			// Buffer a bounded prefix for the Detail snapshot, then hand the
			// handler that prefix followed by whatever is still unread. The
			// snapshot is capped; the request is not — a resource-parents batch
			// at the documented 1000-item limit runs past 64KB and must still
			// parse whole.
			raw, _ = io.ReadAll(io.LimitReader(c.Request.Body, maxAuditBody))
			c.Request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), c.Request.Body))
		}
		resource, _ := auditTarget(c.FullPath())
		action := auditAction(c.Request.Method, c.FullPath())
		targetID := c.Param("id")
		detail := auditDetail(raw)
		if detail == "" && len(raw) >= maxAuditBody {
			// The snapshot hit the cap, so the JSON is cut mid-way. Salvage the
			// top-level fields that precede the oversized part — for a
			// resource-parents batch that is resource_type and parent_type,
			// for a policy grant the resource — and say the snapshot is partial.
			detail = auditDetailFromPrefix(raw)
		}
		if targetID == "" {
			targetID = auditDetailTargetID(resource, detail)
		}
		beforeName := auditTargetName(c.Request.Context(), dir, db, resource, targetID, detail)
		actorID := c.GetString(ctxAccessorID)
		actorName := auditActorName(c.Request.Context(), dir, db, actorID)
		actorType, authMethod, sourceChannel := "user", "oauth", "api"
		operationEntry := audit.Entry{
			ActorID: actorID, ActorNameSnapshot: actorName,
			ActorType: actorType, AuthMethod: authMethod, RequestID: requestID, SourceChannel: sourceChannel,
			Method: c.Request.Method, Resource: resource, Action: action, TargetID: targetID, TargetName: beforeName,
			Detail: detail, ClientIP: c.ClientIP(),
		}
		requestOperation := audit.NewRequestOperation(operationEntry)
		if kafkaRecorder, ok := store.(*audit.KafkaRecorder); ok {
			requestOperation = audit.NewKafkaRequestOperation(operationEntry, kafkaRecorder.Record)
		}
		c.Request = c.Request.WithContext(audit.WithRequestOperation(c.Request.Context(), requestOperation))
		c.Next()
		if !isAuditedManagementOperation(c.Request.Method, c.FullPath()) {
			return
		}
		status := c.Writer.Status()
		if committed := c.GetInt(ctxAuditCommittedStatus); committed != 0 {
			status = committed
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return
		}
		if requestOperation.Handled() {
			return
		}
		explicitTargetName := ""
		extensionTargetType := ""
		var snapshotErr error
		explicitOperation := false
		if rawOperation, ok := c.Get(ctxAuditOperation); ok {
			if operation, valid := rawOperation.(auditOperation); valid {
				if operation.Suppress {
					return
				}
				explicitOperation = true
				if operation.Action != "" {
					action = operation.Action
				}
				targetID = operation.TargetID
				explicitTargetName = operation.TargetName
				extensionTargetType = operation.TargetType
				snapshotErr = operation.SnapshotErr
			}
		}
		targetName := beforeName
		if explicitOperation && explicitTargetName != "" {
			targetName = explicitTargetName
		} else if snapshotErr == nil && status < http.StatusBadRequest {
			if name := auditTargetName(c.Request.Context(), dir, db, resource, targetID, detail); name != "" {
				targetName = name
			}
		}
		actorID = c.GetString(ctxAccessorID)
		actorType, authMethod, sourceChannel = "user", "oauth", "api"
		if strings.TrimSpace(actorName) == "" {
			logAuditCoverageGap(requestID, resource, action, targetID, "snapshot", "actor_snapshot_unavailable", errors.New("actor display name could not be resolved"))
			return
		}
		if strings.TrimSpace(targetName) == "" {
			if snapshotErr == nil {
				snapshotErr = errors.New("target display name could not be resolved")
			}
			logAuditCoverageGap(requestID, resource, action, targetID, "snapshot", "target_snapshot_unavailable", snapshotErr)
			return
		}
		// The write may have committed after the caller hung up (its deadline
		// passed mid-commit); its audit row must not be dropped with the
		// cancelled request context (#1511). It keeps a bound of its own, so a
		// stalled database cannot hold the handler indefinitely.
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(c.Request.Context()), auditRecordTimeout)
		defer cancelRecord()
		baseEntry := audit.Entry{
			ActorID:           actorID,
			ActorNameSnapshot: actorName,
			ActorType:         actorType,
			AuthMethod:        authMethod,
			RequestID:         requestID,
			SourceChannel:     sourceChannel,
			Method:            c.Request.Method,
			Resource:          resource,
			Action:            action,
			TargetID:          targetID,
			TargetName:        targetName,
			TargetType:        extensionTargetType,
			Status:            status,
			ClientIP:          c.ClientIP(),
		}
		baseEntry.Detail = withAuditGate(withAuditOutcome(detail, c), c)
		if err := store.RecordBatch(recordCtx, []audit.Entry{baseEntry}); err != nil {
			if !audit.CoverageGapWasLogged(err) {
				logAuditCoverageGap(requestID, resource, action, targetID, "record", "record_failed", err)
			}
			_ = c.Error(err)
		}
	}
}

func validAuditRequestID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	return !strings.ContainsFunc(value, func(character rune) bool {
		return character < 0x20 || character > 0x7e
	})
}

func auditActorName(ctx context.Context, dir *directory.Service, db *gorm.DB, actorID string) string {
	if actorID == "" {
		return ""
	}
	if dir != nil {
		names, err := dir.ResolveUserNames(ctx, []string{actorID})
		if err == nil && len(names) > 0 && strings.TrimSpace(names[0].Name) != "" {
			return names[0].Name
		}
	}
	if db == nil {
		return ""
	}
	var user model.User
	if err := db.WithContext(ctx).Select("name", "account").Where("id = ?", actorID).First(&user).Error; err != nil {
		return ""
	}
	if name := strings.TrimSpace(user.Name); name != "" {
		return name
	}
	return strings.TrimSpace(user.Account)
}

// isMutating reports whether the method is a write the audit trail records.
func isMutating(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// A few management APIs use POST to evaluate a proposed change without
// committing one. They are queries, not administration mutations.
func isAuditedManagementOperation(method, fullPath string) bool {
	if !isMutating(method) {
		return false
	}
	switch fullPath {
	case "/api/safe/v1/authz/explain",
		"/api/safe/v1/admin/permission-projection",
		"/api/safe/v1/admin/object-grants/preview",
		"/api/safe/v1/admin/row-filter-policies/explain",
		"/api/safe/v1/admin/data-permission/preview",
		"/api/safe/v1/admin/data-permission/relation-model":
		return false
	default:
		return true
	}
}

// auditDetail turns a JSON request body into a redacted, truncated snapshot for
// the audit Detail column: sensitive keys are masked, the rest is preserved so a
// reader can see WHAT changed. Returns "" for an empty or non-object body (no
// useful detail to record).
func auditDetail(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "" // array/scalar/invalid — nothing structured to summarize
	}
	redactAuditSecrets(m)
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	if len(b) > maxAuditDetail {
		// Never persist a byte prefix of JSON: callers cannot parse it and an
		// outcome cannot be merged into it. Keep the complete small top-level
		// facts and explicitly mark that arrays/oversized values were omitted.
		return auditDetailFromPrefix(raw)
	}
	return string(b)
}

// auditDetailFromPrefix builds the Detail snapshot of a body that was cut at
// maxAuditBody. It walks the top-level object in order and keeps every member
// that still decodes whole — scalars and small objects — and stops at the
// first value the cut runs through (in practice the large array). Arrays are
// never kept: a complete one would only bloat the row, and the cut one does
// not decode. The result always carries "_body_truncated": true so a reader
// knows the row describes a prefix, not the request.
func auditDetailFromPrefix(raw []byte) string {
	const marker = `{"_body_truncated":true}`
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return marker
	}
	m := map[string]any{"_body_truncated": true}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			break
		}
		key, ok := keyTok.(string)
		if !ok {
			break
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			break
		}
		if _, isArray := value.([]any); isArray {
			continue
		}
		m[key] = value
	}
	redactAuditSecrets(m)
	b, err := json.Marshal(m)
	if err != nil || len(b) > maxAuditDetail {
		return marker
	}
	return string(b)
}

// ctxAuditOutcome is the gin context key under which a handler stashes outcome
// facts for the audit trail — things only the handler knows and the request body
// does not say, e.g. how many grants a revoke actually removed.
const ctxAuditOutcome = "audit_outcome"

const ctxAuditOperation = "audit_operation"

type auditOperation = adminwrite.AuditOperation

func setAuditOperation(c *gin.Context, action, targetID, targetName string) {
	c.Set(ctxAuditOperation, auditOperation{Action: action, TargetID: targetID, TargetName: targetName})
}

func setAuditSnapshotFailure(c *gin.Context, action, targetID string, err error) {
	c.Set(ctxAuditOperation, auditOperation{Action: action, TargetID: targetID, SnapshotErr: err})
}

func suppressAuditOperation(c *gin.Context) {
	c.Set(ctxAuditOperation, auditOperation{Suppress: true})
}

func logAuditCoverageGap(requestID, resource, action, targetID, stage, reason string, err error) {
	attributes := []any{
		"request_id", requestID,
		"resource", resource,
		"action", action,
		"stage", stage,
		"reason", reason,
	}
	if targetID != "" {
		attributes = append(attributes, "target_id", targetID)
	}
	if err != nil {
		attributes = append(attributes, "error", err)
	}
	slog.Error("safe audit coverage gap", attributes...)
}

// setAuditOutcome records outcome facts for the audit Detail of the current
// request. Safe to call on a request that is not audited (auditing off, or a
// read): the value is then simply never consumed.
func setAuditOutcome(c *gin.Context, outcome map[string]any) {
	c.Set(ctxAuditOutcome, outcome)
}

// withAuditGate notes in Detail which gate refused a mutating request that a
// permission point turned away, so a reader can tell a refused attempt from a
// failed one without decoding the status code.
func withAuditGate(detail string, c *gin.Context) string {
	gate := c.GetString(ctxGateFailure)
	if gate == "" {
		return detail
	}
	return withAuditFact(detail, "_gate", gate)
}

// withAuditFact merges one key into the Detail JSON object, keeping the
// original snapshot when the merged form would not fit the column.
func withAuditFact(detail, key string, value any) string {
	m := map[string]any{}
	if detail != "" {
		if err := json.Unmarshal([]byte(detail), &m); err != nil {
			m = map[string]any{}
		}
	}
	m[key] = value
	b, err := json.Marshal(m)
	if err != nil || len(b) > maxAuditDetail {
		return detail
	}
	return string(b)
}

// withAuditOutcome folds any handler-supplied outcome facts into the Detail
// snapshot under "_outcome". The request-body keys are left untouched, so a
// reader sees both what was asked for and what happened. Detail stays capped at
// maxAuditDetail; if the merged form would not fit, the original snapshot is
// kept — the body is the more important half, and a truncated JSON fragment
// would be unparseable for whoever reads the log.
func withAuditOutcome(detail string, c *gin.Context) string {
	raw, ok := c.Get(ctxAuditOutcome)
	if !ok {
		return detail
	}
	outcome, ok := raw.(map[string]any)
	if !ok || len(outcome) == 0 {
		return detail
	}
	m := map[string]any{}
	if detail != "" {
		if err := json.Unmarshal([]byte(detail), &m); err != nil {
			// Detail was truncated mid-JSON (oversized body). Record the outcome
			// alone rather than dropping it.
			m = map[string]any{}
		}
	}
	m["_outcome"] = outcome
	b, err := json.Marshal(m)
	if (err != nil || len(b) > maxAuditDetail) && m["grant_ids"] != nil {
		// Batch revoke requests can contain hundreds of opaque IDs. The
		// handler supplies a bounded ID sample plus the complete count in the
		// outcome; drop the duplicated request list so that outcome remains
		// readable and persisted within the audit column limit.
		delete(m, "grant_ids")
		b, err = json.Marshal(m)
	}
	if err != nil || len(b) > maxAuditDetail {
		return detail
	}
	return string(b)
}

func auditTargetName(
	ctx context.Context,
	dir *directory.Service,
	db *gorm.DB,
	resource string,
	targetID string,
	detail string,
) string {
	if resource == "role-bindings" || resource == "object-grants" || resource == "enterprise-object-grants" {
		return auditDetailName(ctx, dir, db, resource, detail)
	}
	if targetID == "" {
		return auditDetailName(ctx, dir, db, resource, detail)
	}
	switch resource {
	case "users":
		if dir == nil {
			return ""
		}
		names, err := dir.ResolveUserNames(ctx, []string{targetID})
		if err == nil && len(names) > 0 {
			return names[0].Name
		}
	case "departments":
		if dir == nil {
			return ""
		}
		names, err := dir.ResolveDepartmentNames(ctx, []string{targetID})
		if err == nil && len(names) > 0 {
			return names[0].Name
		}
	case "roles":
		if db == nil {
			return ""
		}
		var role model.Role
		if err := db.WithContext(ctx).Select("name").First(&role, "id = ?", targetID).Error; err == nil {
			return role.Name
		}
	case "api-keys":
		if db == nil {
			return ""
		}
		var key model.APIKey
		if err := db.WithContext(ctx).Select("name").First(&key, "id = ?", targetID).Error; err == nil {
			return key.Name
		}
	}
	return ""
}

func auditDetailName(
	ctx context.Context,
	dir *directory.Service,
	db *gorm.DB,
	resource string,
	detail string,
) string {
	if detail == "" {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(detail), &body); err != nil {
		return ""
	}
	if name, ok := body["name"].(string); ok && name != "" {
		return name
	}
	// Object-grant names must come from the owning resource catalog. Request
	// IDs and type names are not display snapshots and are never synthesized
	// here.
	if resource == "role-bindings" {
		roleID, _ := body["role_id"].(string)
		accessorID, _ := body["accessor_id"].(string)
		roleName := roleNameByID(ctx, db, roleID)
		accessorName := accessorNameByID(ctx, dir, accessorID)
		if roleName != "" && accessorName != "" {
			return roleName + " / " + accessorName
		}
		if roleName != "" {
			return roleName
		}
		return accessorName
	}
	return ""
}

func auditObjectGrantName(ctx context.Context, db *gorm.DB, dir *directory.Service, accessorID, resourceName string) string {
	accessorName := accessorNameByID(ctx, dir, accessorID)
	if accessorName == "" && db != nil && accessorID != "" {
		var user model.User
		if err := db.WithContext(ctx).Select("name", "account").First(&user, "id = ?", accessorID).Error; err == nil {
			accessorName = strings.TrimSpace(user.Name)
			if accessorName == "" {
				accessorName = strings.TrimSpace(user.Account)
			}
		}
		for _, target := range []any{&model.Department{}, &model.Group{}, &model.Role{}} {
			if accessorName != "" {
				break
			}
			var row struct{ Name string }
			if err := db.WithContext(ctx).Model(target).Select("name").Where("id = ?", accessorID).Scan(&row).Error; err == nil && row.Name != "" {
				accessorName = row.Name
				break
			}
		}
	}
	resourceName = strings.TrimSpace(resourceName)
	if accessorName == "" || resourceName == "" {
		return ""
	}
	return fmt.Sprintf("%s · authorization for %s", accessorName, resourceName)
}

func auditBindingTargetName(ctx context.Context, db *gorm.DB, accessorID, roleID string) string {
	accessorName := ""
	if db != nil {
		var user model.User
		if err := db.WithContext(ctx).Select("name", "account").First(&user, "id = ?", accessorID).Error; err == nil {
			accessorName = strings.TrimSpace(user.Name)
			if accessorName == "" {
				accessorName = strings.TrimSpace(user.Account)
			}
		}
		for _, target := range []any{&model.Department{}, &model.Group{}} {
			if accessorName != "" {
				break
			}
			var row struct{ Name string }
			if err := db.WithContext(ctx).Model(target).Select("name").Where("id = ?", accessorID).Scan(&row).Error; err == nil && row.Name != "" {
				accessorName = row.Name
				break
			}
		}
	}
	roleName := roleNameByID(ctx, db, roleID)
	if accessorName == "" || roleName == "" {
		return ""
	}
	return fmt.Sprintf("%s · %s role binding", accessorName, roleName)
}

func auditDetailTargetID(resource, detail string) string {
	if detail == "" {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(detail), &body); err != nil {
		return ""
	}
	switch resource {
	case "object-grants", "enterprise-object-grants":
		ref, _ := body["resource"].(map[string]any)
		id, _ := ref["id"].(string)
		if id == "" {
			id, _ = body["grant_id"].(string)
		}
		if id == "" {
			grantIDs, _ := body["grant_ids"].([]any)
			if len(grantIDs) > 0 {
				id, _ = grantIDs[0].(string)
			}
		}
		return id
	case "explain":
		ref, _ := body["resource"].(map[string]any)
		id, _ := ref["id"].(string)
		return id
	case "role-bindings":
		id, _ := body["accessor_id"].(string)
		return id
	case "policies":
		ref, _ := body["resource"].(map[string]any)
		id, _ := ref["id"].(string)
		return id
	case "resource-parents":
		rt, _ := body["resource_type"].(string)
		return rt
	default:
		return ""
	}
}

func roleNameByID(ctx context.Context, db *gorm.DB, id string) string {
	if db == nil || id == "" {
		return ""
	}
	var role model.Role
	if err := db.WithContext(ctx).Select("name").First(&role, "id = ?", id).Error; err != nil {
		return ""
	}
	return role.Name
}

func accessorNameByID(ctx context.Context, dir *directory.Service, id string) string {
	if dir == nil || id == "" {
		return ""
	}
	if names, err := dir.ResolveUserNames(ctx, []string{id}); err == nil && len(names) > 0 {
		return names[0].Name
	}
	if names, err := dir.ResolveDepartmentNames(ctx, []string{id}); err == nil && len(names) > 0 {
		return names[0].Name
	}
	return ""
}

// auditTarget derives the resource (top-level admin noun) and action (dotted
// non-param route segments) from the matched route template. E.g.
// "/api/safe/v1/admin/departments/:id/members" -> ("departments",
// "departments.members"); "/api/safe/v1/admin/users" -> ("users", "users").
// Method (carried separately) distinguishes create/update/delete.
func auditTarget(fullPath string) (resource, action string) {
	rest := fullPath
	for _, prefix := range []string{adminPathPrefix, "/api/safe/v1/me/", "/api/safe/v1/authz/"} {
		if strings.HasPrefix(fullPath, prefix) {
			rest = strings.TrimPrefix(fullPath, prefix)
			break
		}
	}
	if fullPath == "/api/safe/v1/me" || fullPath == "/api/safe/v1/me/" {
		return "profile", "profile"
	}
	parts := make([]string, 0, 3)
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || strings.HasPrefix(seg, ":") {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", ""
	}
	return parts[0], strings.Join(parts, ".")
}

// auditAction maps the small BKN Safe management surface to stable business
// verbs. The route template is already the server's authoritative operation
// boundary; keeping this mapping here prevents Studio from reverse-engineering
// meaning from HTTP methods while avoiding a new event framework.
func auditAction(method, fullPath string) string {
	switch fullPath {
	case "/api/safe/v1/admin/users/:id/password":
		return "reset_password"
	case "/api/safe/v1/admin/departments/:id/members":
		if method == http.MethodDelete {
			return "remove_members"
		}
		return "add_members"
	case "/api/safe/v1/admin/role-bindings":
		if method == http.MethodDelete {
			return "unbind_role"
		}
		return "bind_role"
	case "/api/safe/v1/admin/object-grants":
		if method == http.MethodDelete {
			return "revoke"
		}
		return "grant"
	case "/api/safe/v1/admin/object-grants/revoke":
		return "revoke"
	case "/api/safe/v1/me/object-grants":
		if method == http.MethodDelete {
			return "revoke"
		}
		return "grant"
	case "/api/safe/v1/me/object-grants/revoke":
		return "revoke"
	case "/api/safe/v1/admin/enterprise-object-grants":
		return "revoke"
	case "/api/safe/v1/authz/explain":
		return "explain"
	case "/api/safe/v1/authz/policies":
		if method == http.MethodDelete {
			return "revoke"
		}
		return "grant"
	case "/api/safe/v1/authz/resource-parents":
		if method == http.MethodDelete {
			return "drop_parent"
		}
		return "set_parent"
	case "/api/safe/v1/admin/roles/:id/permissions":
		if method == http.MethodDelete {
			return "revoke_permission"
		}
		return "grant_permission"
	case "/api/safe/v1/admin/license/import":
		return "import"
	case "/api/safe/v1/admin/license/receipt":
		return "import_receipt"
	case "/api/safe/v1/admin/license/activate":
		return "activate"
	case "/api/safe/v1/admin/license":
		if method == http.MethodDelete {
			return "remove"
		}
	case "/api/safe/v1/admin/clients/:id/redirect-uris":
		if method == http.MethodDelete {
			return "remove_redirect_uri"
		}
		return "add_redirect_uri"
	case "/api/safe/v1/admin/oauth/access-origins":
		return "add_access_origin"
	case "/api/safe/v1/admin/oauth/access-origins/reconcile":
		return "reconcile_access_origins"
	case "/api/safe/v1/admin/oauth/access-origins/:id":
		return "remove_access_origin"
	case "/api/safe/v1/admin/oauth/clients/:client_id":
		return "remove_client"
	case "/api/safe/v1/me/oauth/clients/:client_id":
		return "disconnect_client"
	case "/api/safe/v1/me/permission-requests/:id/cancel":
		return "cancel"
	case "/api/safe/v1/me/permission-requests/:id/decision":
		return "decide"
	case "/api/safe/v1/me":
		return "update_profile"
	}
	switch method {
	case http.MethodPost:
		return "create"
	case http.MethodPut, http.MethodPatch:
		return "update"
	case http.MethodDelete:
		return "delete"
	default:
		return strings.ToLower(strings.TrimSpace(method))
	}
}
