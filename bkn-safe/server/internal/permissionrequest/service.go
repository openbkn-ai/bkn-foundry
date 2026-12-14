// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package permissionrequest owns the durable approval workflow for a user's
// missing resource permission. KN proxy grants remain bkn-backend's derived
// binding concern and are never approval recipients here.
// never the replace-style object-grant API.
package permissionrequest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/finegrained"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permissionproposal"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

const (
	StatusPending         = "pending"
	StatusResourceDeleted = "resource_deleted"
	StatusNoReviewer      = "no_reviewer"
	StatusGranted         = "granted"
	StatusCancelled       = "cancelled"
	StatusRejected        = "rejected"
	StatusInvalidated     = "invalidated"

	DecisionInvalidated = "invalidated"

	ReviewerActive  = "active"
	ReviewerRevoked = "revoked"
)

var (
	ErrInvalidRequest           = errors.New("invalid permission request")
	ErrNotFound                 = errors.New("permission request not found")
	ErrForbidden                = errors.New("permission request is forbidden")
	ErrClosed                   = errors.New("permission request is closed")
	ErrResourceDeleted          = errors.New("permission request resource is deleted")
	ErrResourceUnavailable      = errors.New("permission request resource is unavailable")
	ErrUnsupportedResourceType  = errors.New("permission request resource type is unsupported")
	ErrPermissionAlreadyGranted = errors.New("permission request permission is already granted")
	ErrPrerequisiteMissing      = errors.New("permission request prerequisite is missing")
	ErrProposalUnavailable      = errors.New("permission request proposal is unavailable")
)

type CreateInput struct {
	RequesterID                                       string
	ResourceType, ResourceID, ResourceName, Operation string // Operation is the legacy single-operation input.
	Operations                                        []string
	ProposalKind                                      string
	ProposalPayload                                   json.RawMessage
	Reason                                            string
}

type DecisionInput struct{ ReviewerID, Decision, Comment string }

// PageOptions mirrors the platform list contract. Sort is deliberately an
// allowlisted logical field rather than SQL supplied by a client.
type PageOptions struct {
	Limit, Offset   int
	Sort, Direction string
	ResourceType    string
	ResourceID      string
	Status          string
	ResourceName    string
	Requester       string
}

type RequestPage struct {
	Entries    []model.PermissionRequest
	TotalCount int64
}

// TodoSummary is deliberately limited to data held by the reviewer inbox
// index. It can be used by global navigation without loading or refreshing a
// full page of requests; the decision endpoint remains the realtime authority.
type TodoSummary struct {
	PendingCount int64 `json:"pending_count"`
}

func normalizePage(page PageOptions) PageOptions {
	if page.Limit <= 0 || page.Limit > 200 {
		page.Limit = 20
	}
	if page.Offset < 0 {
		page.Offset = 0
	}
	// created_at is currently the only stable list ordering exposed by this
	// API. Keeping the mapping here prevents an ORDER BY injection when more
	// fields are added later.
	if page.Sort != "created_at" {
		page.Sort = "created_at"
	}
	if strings.EqualFold(page.Direction, "asc") {
		page.Direction = "asc"
	} else {
		page.Direction = "desc"
	}
	page.ResourceType = strings.TrimSpace(page.ResourceType)
	if len(page.ResourceType) > 64 {
		page.ResourceType = ""
	}
	page.ResourceID = strings.TrimSpace(page.ResourceID)
	if len(page.ResourceID) > 257 {
		page.ResourceID = ""
	}
	page.Status = strings.TrimSpace(page.Status)
	if !map[string]bool{StatusPending: true, StatusNoReviewer: true, StatusResourceDeleted: true, StatusGranted: true, StatusRejected: true, StatusCancelled: true, StatusInvalidated: true}[page.Status] {
		page.Status = ""
	}
	page.ResourceName = strings.TrimSpace(page.ResourceName)
	page.Requester = strings.TrimSpace(page.Requester)
	if len(page.ResourceName) > 256 {
		page.ResourceName = ""
	}
	if len(page.Requester) > 256 {
		page.Requester = ""
	}
	return page
}

func applyRequestFilters(q *gorm.DB, page PageOptions) *gorm.DB {
	if page.ResourceType != "" {
		q = q.Where("permission_request.resource_type = ?", page.ResourceType)
	}
	if page.ResourceID != "" {
		q = q.Where("permission_request.resource_id = ?", page.ResourceID)
	}
	if page.Status != "" {
		q = q.Where("permission_request.status = ?", page.Status)
	}
	like := func(value string) string { return "%" + value + "%" }
	if page.ResourceName != "" {
		q = q.Where("permission_request.resource_name LIKE ?", like(page.ResourceName))
	}
	if page.Requester != "" {
		q = q.Where("permission_request.requester_id IN (SELECT id FROM users WHERE account LIKE ? OR name LIKE ?)", like(page.Requester), like(page.Requester))
	}
	return q
}

// requestPageOrder keeps list ordering structural. Sort is currently a
// one-field public contract, so it never needs to be interpolated into SQL.
func requestPageOrder(table string, page PageOptions) clause.OrderByColumn {
	return clause.OrderByColumn{
		Column: clause.Column{Table: table, Name: "created_at"},
		Desc:   page.Direction == "desc",
	}
}

type Service struct {
	db                        *gorm.DB
	enforcer                  *authz.Enforcer
	resources                 ResourceLivenessResolver
	notifier                  notify.Publisher
	legacyStatusMigrationMu   sync.Mutex
	legacyStatusMigrationDone bool
}

func New(db *gorm.DB, enforcer *authz.Enforcer, resources ...ResourceLivenessResolver) *Service {
	service := &Service{db: db, enforcer: enforcer}
	if len(resources) > 0 {
		service.resources = resources[0]
	}
	return service
}

// normalizeLegacyConfigurationStatuses closes the short-lived intermediate
// state used by an earlier row-filter workflow. Approval is now terminal;
// policy configuration remains a separate administrative action.
func (s *Service) normalizeLegacyConfigurationStatuses(ctx context.Context) error {
	// Do not use sync.Once here: a cancelled request or a transient database
	// failure must not make every later list/detail request fail until restart.
	// The historic intermediate status only existed for row-filter requests,
	// before proposal_kind was persisted, so old rows have a NULL/empty kind.
	s.legacyStatusMigrationMu.Lock()
	defer s.legacyStatusMigrationMu.Unlock()
	if s.legacyStatusMigrationDone {
		return nil
	}
	if err := s.db.WithContext(ctx).
		Model(&model.PermissionRequest{}).
		Where("status = ?", "pending_configuration").
		Update("status", StatusGranted).Error; err != nil {
		return err
	}
	s.legacyStatusMigrationDone = true
	return nil
}

func clean(v string, max int) (string, bool) {
	if strings.ContainsAny(v, "\x00\r\n") {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != "" && len(v) <= max
}

// runeCountAtMost applies user-visible text limits by Unicode code point,
// rather than by UTF-8 byte length, so multibyte input is not rejected early.
func runeCountAtMost(v string, max int) bool {
	return utf8.RuneCountInString(v) <= max
}

func validDecisionInput(in *DecisionInput) bool {
	in.ReviewerID = strings.TrimSpace(in.ReviewerID)
	in.Decision = strings.TrimSpace(in.Decision)
	in.Comment = strings.TrimSpace(in.Comment)
	return in.ReviewerID != "" && len(in.ReviewerID) <= 64 &&
		(in.Decision == "approve" || in.Decision == "reject") && runeCountAtMost(in.Comment, 512)
}

// requireLiveResource asks the resource's owning service instead of inferring
// liveness from authorization. In particular, admin-authz:grant is global and
// cannot prove that an individual object still exists.
func (s *Service) requireLiveResource(ctx context.Context, resourceType, resourceID string) error {
	if s.resources == nil {
		return nil
	}
	exists, err := s.resources.Exists(ctx, resourceType, resourceID)
	if err != nil {
		if errors.Is(err, ErrUnsupportedResourceType) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrResourceUnavailable, err)
	}
	if !exists {
		return ErrResourceDeleted
	}
	return nil
}

// refreshResourceLiveness turns an active request terminal only after the
// resource's authoritative service returns 404. Read callers may choose to
// tolerate an unavailable upstream, but decision paths must fail closed.
//
// The update applies only while the request is still active, so a read that
// loaded the request before a concurrent decision cannot overwrite the
// decision; such a read reloads the stored row instead. It reports whether
// this call ended the request.
func (s *Service) refreshResourceLiveness(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) (bool, error) {
	if req.Status != StatusPending && req.Status != StatusNoReviewer {
		return false, nil
	}
	err := s.requireLiveResource(ctx, req.ResourceType, req.ResourceID)
	if !errors.Is(err, ErrResourceDeleted) {
		return false, err
	}
	key := retiredRequestKey(req.ID, StatusResourceDeleted)
	result := db.WithContext(ctx).Model(&model.PermissionRequest{}).
		Where("id = ? AND status IN ?", req.ID, []string{StatusPending, StatusNoReviewer}).
		Updates(map[string]any{"status": StatusResourceDeleted, "request_key": key})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, db.WithContext(ctx).First(req, "id = ?", req.ID).Error
	}
	req.Status, req.RequestKey = StatusResourceDeleted, key
	return true, nil
}

// refreshForRead ends a request whose resource was deleted when a list or
// detail read finds it, and tells the requester. An unavailable resource
// service leaves the request as it is: reads stay available, and Decide
// fails closed on its own.
func (s *Service) refreshForRead(ctx context.Context, req *model.PermissionRequest) {
	ended, err := s.refreshResourceLiveness(ctx, s.db, req)
	if err == nil && ended {
		s.notifyEnded(ctx, req)
	}
}

func retiredRequestKey(requestID, status string) string {
	sum := sha256.Sum256([]byte("retired-permission-request\x00" + requestID + "\x00" + status))
	return hex.EncodeToString(sum[:])
}

func retireRequestKey(req *model.PermissionRequest) {
	req.RequestKey = retiredRequestKey(req.ID, req.Status)
}

func grantID(id string) string {
	sum := sha256.Sum256([]byte("permission-request-grant\x00" + id))
	return hex.EncodeToString(sum[:])
}

func grantIDForOperation(requestID, operation string) string {
	sum := sha256.Sum256([]byte("permission-request-grant\x00" + requestID + "\x00" + operation))
	return hex.EncodeToString(sum[:])
}

// requestGrantSourceExists proves that a granted request's own source still
// exists. It deliberately does not ask whether the permission is effective:
// another source may make it effective, while an independently revoked request
// source must never be recreated by an HTTP retry.
func requestGrantSourceExists(db *gorm.DB, req *model.PermissionRequest, operations []string) (bool, error) {
	expected := make(map[string]string, len(operations))
	for _, operation := range operations {
		grantID := req.GrantID
		if len(operations) > 1 {
			grantID = grantIDForOperation(req.ID, operation)
		}
		if grantID == "" {
			return false, nil
		}
		expected[grantID] = operation
	}
	var grants []model.AuthorizationGrant
	if err := db.Where("grant_id IN ?", mapKeys(expected)).Find(&grants).Error; err != nil {
		return false, err
	}
	if len(grants) != len(expected) {
		return false, nil
	}
	policySource := authz.PolicySourceProfessionalRule
	if !finegrained.Assembled() {
		policySource = authz.PolicySourceCommunityBundle
	}
	for _, grant := range grants {
		operation, ok := expected[grant.GrantID]
		if !ok || grant.AccessorID != req.RequesterID || grant.Object != req.ResourceType+":"+req.ResourceID ||
			grant.Operation != operation || grant.Effect != authz.EffectAllow ||
			grant.PolicySource != string(policySource) ||
			grant.AuthoritySource != string(authz.AuthoritySourcePermissionRequest) {
			return false, nil
		}
	}
	return true, nil
}

func mapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

// requestFingerprint is the server-owned idempotency identity for a direct
// permission application. A browser-provided request ID cannot protect users
// from double-clicks or retries from another client. The reason and display
// name snapshot intentionally do not participate: neither changes the
// permission being requested.
func requestFingerprint(in CreateInput) string {
	parts := []string{
		"permission-request-v3", in.RequesterID,
		in.ResourceType, in.ResourceID, strings.Join(in.Operations, "\x00"), in.ProposalKind, string(in.ProposalPayload),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func validCreate(in *CreateInput) bool {
	for _, field := range []*string{&in.RequesterID, &in.ResourceType} {
		v, ok := clean(*field, 128)
		if !ok {
			return false
		}
		*field = v
	}
	resourceID, ok := clean(in.ResourceID, 257)
	if !ok {
		return false
	}
	in.ResourceID = resourceID
	if strings.ContainsAny(in.ResourceName, "\x00\r\n") {
		return false
	}
	in.ResourceName = strings.TrimSpace(in.ResourceName)
	if len(in.ResourceName) > 256 {
		return false
	}
	// Reason follows the same multiline text contract as a review comment.
	// NUL remains invalid because it cannot be represented safely by all
	// storage and downstream logging integrations.
	if strings.Contains(in.Reason, "\x00") {
		return false
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if !runeCountAtMost(in.Reason, 512) {
		return false
	}
	in.ProposalKind = strings.TrimSpace(in.ProposalKind)
	if in.ProposalKind != "" && in.ProposalKind != "grant" {
		if (in.ProposalKind == "row_filter" && in.Reason == "") || len(in.ProposalKind) > 32 || len(in.ProposalPayload) == 0 || len(in.ProposalPayload) > 32*1024 || !json.Valid(in.ProposalPayload) {
			return false
		}
		if len(in.Operations) != 0 || in.Operation != "" {
			return false
		}
		return true
	}
	in.ProposalKind = "grant"
	in.ProposalPayload = nil
	operations := in.Operations
	if len(operations) == 0 && in.Operation != "" {
		operations = []string{in.Operation}
	}
	if len(operations) == 0 || len(operations) > 32 {
		return false
	}
	set := make(map[string]struct{}, len(operations))
	for _, operation := range operations {
		operation, valid := clean(operation, 64)
		if !valid {
			return false
		}
		// Resource creation is a platform lifecycle operation, not a
		// permission that can be delegated through this workflow.
		if operation == "create" || operation == "authorize" {
			return false
		}
		set[operation] = struct{}{}
	}
	operations = operations[:0]
	for operation := range set {
		operations = append(operations, operation)
	}
	sort.Strings(operations)
	if len(operations) > 1 && !finegrained.Assembled() {
		// Community has only the full-business bundle as a durable grant shape;
		// accepting a multi-operation request would silently over-grant it.
		return false
	}
	in.Operations, in.Operation = operations, operations[0]
	return true
}

func sameOperations(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func (s *Service) requestOperations(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) ([]string, error) {
	if req.ProposalKind != "" && req.ProposalKind != "grant" {
		req.Operations = nil
		return nil, nil
	}
	if len(req.Operations) > 0 {
		return req.Operations, nil
	}
	var rows []model.PermissionRequestOperation
	if err := db.WithContext(ctx).Where("request_id = ?", req.ID).Order("operation ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		req.Operations = []string{req.Operation}
		return req.Operations, nil
	}
	req.Operations = make([]string, 0, len(rows))
	for _, row := range rows {
		req.Operations = append(req.Operations, row.Operation)
	}
	return req.Operations, nil
}

func proposalRequest(id string, in CreateInput, reviewerID string) permissionproposal.Request {
	return permissionproposal.Request{
		ID: id, RequesterID: in.RequesterID, ReviewerID: reviewerID,
		ResourceType: in.ResourceType, ResourceID: in.ResourceID, Reason: in.Reason,
		Proposal: permissionproposal.Proposal{Kind: in.ProposalKind, Payload: in.ProposalPayload},
	}
}

func proposalRequestFor(req *model.PermissionRequest, reviewerID string) permissionproposal.Request {
	return permissionproposal.Request{
		ID: req.ID, RequesterID: req.RequesterID, ReviewerID: reviewerID,
		ResourceType: req.ResourceType, ResourceID: req.ResourceID, Reason: req.Reason,
		Proposal: permissionproposal.Proposal{Kind: req.ProposalKind, Payload: []byte(req.ProposalPayload)},
	}
}

// hydrateRequestOperations fills only the durable operation rows.  Reviewer
// refreshes do not present requester names, so using hydrateRequests there
// would add an unnecessary directory query.
func (s *Service) hydrateRequestOperations(ctx context.Context, db *gorm.DB, requests []model.PermissionRequest) error {
	if len(requests) == 0 {
		return nil
	}
	ids := make([]string, 0, len(requests))
	for _, request := range requests {
		ids = append(ids, request.ID)
	}
	var rows []model.PermissionRequestOperation
	if err := db.WithContext(ctx).Where("request_id IN ?", ids).Order("operation ASC").Find(&rows).Error; err != nil {
		return err
	}
	byRequest := make(map[string][]string, len(requests))
	for _, row := range rows {
		byRequest[row.RequestID] = append(byRequest[row.RequestID], row.Operation)
	}
	for i := range requests {
		if operations := byRequest[requests[i].ID]; len(operations) > 0 {
			requests[i].Operations = operations
		} else {
			requests[i].Operations = []string{requests[i].Operation}
		}
	}
	return nil
}

func (s *Service) hydrateRequests(ctx context.Context, db *gorm.DB, requests []model.PermissionRequest) error {
	if len(requests) == 0 {
		return nil
	}
	requesterIDs := make([]string, 0, len(requests))
	for _, request := range requests {
		requesterIDs = append(requesterIDs, request.RequesterID)
	}
	if err := s.hydrateRequestOperations(ctx, db, requests); err != nil {
		return err
	}
	var users []model.User
	if err := db.WithContext(ctx).Where("id IN ?", requesterIDs).Find(&users).Error; err != nil {
		return err
	}
	requesterNames := make(map[string]string, len(users))
	for _, user := range users {
		name := strings.TrimSpace(user.Name)
		if name == "" {
			name = user.Account
		}
		requesterNames[user.ID] = name
	}
	for i := range requests {
		requests[i].RequesterName = requesterNames[requests[i].RequesterID]
	}
	return nil
}

// hydrateReviewedAt projects the current reviewer's decision timestamp for
// the "reviewed by me" list. ReviewedAt is an API-only field, not a column on
// permission_request, so this lookup must remain separate from request reads.
func (s *Service) hydrateReviewedAt(ctx context.Context, db *gorm.DB, reviewer string, requests []model.PermissionRequest) error {
	if len(requests) == 0 {
		return nil
	}
	requestIDs := make([]string, 0, len(requests))
	for _, request := range requests {
		requestIDs = append(requestIDs, request.ID)
	}
	var decisions []model.PermissionRequestDecision
	if err := db.WithContext(ctx).Where("request_id IN ? AND reviewer_id = ?", requestIDs, reviewer).Find(&decisions).Error; err != nil {
		return err
	}
	byRequest := make(map[string]time.Time, len(decisions))
	for _, decision := range decisions {
		byRequest[decision.RequestID] = decision.CreatedAt
	}
	for i := range requests {
		if reviewedAt, ok := byRequest[requests[i].ID]; ok {
			requests[i].ReviewedAt = &reviewedAt
		}
	}
	return nil
}

// hydrateReviewerSummary projects the latest decision maker after processing,
// or the active reviewer candidates while an application is still pending.
func (s *Service) hydrateReviewerSummary(ctx context.Context, db *gorm.DB, requests []model.PermissionRequest) error {
	if len(requests) == 0 {
		return nil
	}
	requestIDs := make([]string, 0, len(requests))
	for _, request := range requests {
		requestIDs = append(requestIDs, request.ID)
	}
	var decisions []model.PermissionRequestDecision
	if err := db.WithContext(ctx).Where("request_id IN ?", requestIDs).Order("created_at DESC").Find(&decisions).Error; err != nil {
		return err
	}
	latestReviewer := make(map[string]string, len(decisions))
	decidedReviewers := make(map[string]map[string]struct{}, len(requests))
	for _, decision := range decisions {
		if _, exists := latestReviewer[decision.RequestID]; !exists {
			latestReviewer[decision.RequestID] = decision.ReviewerID
		}
		if decidedReviewers[decision.RequestID] == nil {
			decidedReviewers[decision.RequestID] = make(map[string]struct{})
		}
		decidedReviewers[decision.RequestID][decision.ReviewerID] = struct{}{}
	}
	var candidates []model.PermissionRequestReviewer
	if err := db.WithContext(ctx).Where("request_id IN ? AND eligibility_status = ?", requestIDs, ReviewerActive).Order("reviewer_id ASC").Find(&candidates).Error; err != nil {
		return err
	}
	candidatesByRequest := make(map[string][]string, len(requests))
	for _, candidate := range candidates {
		if _, decided := decidedReviewers[candidate.RequestID][candidate.ReviewerID]; decided {
			continue
		}
		candidatesByRequest[candidate.RequestID] = append(candidatesByRequest[candidate.RequestID], candidate.ReviewerID)
	}
	reviewerIDSet := make(map[string]struct{}, len(latestReviewer)+len(candidates))
	for _, reviewerID := range latestReviewer {
		reviewerIDSet[reviewerID] = struct{}{}
	}
	for _, reviewerIDs := range candidatesByRequest {
		for _, reviewerID := range reviewerIDs {
			reviewerIDSet[reviewerID] = struct{}{}
		}
	}
	reviewerIDs := make([]string, 0, len(reviewerIDSet))
	for reviewerID := range reviewerIDSet {
		reviewerIDs = append(reviewerIDs, reviewerID)
	}
	var users []model.User
	if len(reviewerIDs) > 0 {
		if err := db.WithContext(ctx).Where("id IN ?", reviewerIDs).Find(&users).Error; err != nil {
			return err
		}
	}
	reviewerNames := make(map[string]string, len(users))
	for _, user := range users {
		name := strings.TrimSpace(user.Name)
		if name == "" {
			name = user.Account
		}
		reviewerNames[user.ID] = name
	}
	for i := range requests {
		reviewerIDs := candidatesByRequest[requests[i].ID]
		if requests[i].Status != StatusPending && requests[i].Status != StatusNoReviewer {
			if latestReviewerID := latestReviewer[requests[i].ID]; latestReviewerID != "" {
				reviewerIDs = []string{latestReviewerID}
			} else {
				reviewerIDs = nil
			}
		}
		reviewerNamesForRequest := make([]string, 0, len(reviewerIDs))
		for _, reviewerID := range reviewerIDs {
			if reviewerName := reviewerNames[reviewerID]; reviewerName != "" {
				reviewerNamesForRequest = append(reviewerNamesForRequest, reviewerName)
			}
		}
		requests[i].ReviewerID = strings.Join(reviewerIDs, ",")
		requests[i].ReviewerName = strings.Join(reviewerNamesForRequest, ",")
	}
	return nil
}

// Create is idempotent only while an equivalent request remains active. A
// terminal request releases its active key so the user may start a new review
// workflow for the same resource and operations.
func (s *Service) Create(ctx context.Context, in CreateInput) (*model.PermissionRequest, bool, error) {
	if !validCreate(&in) {
		return nil, false, ErrInvalidRequest
	}
	if err := s.requireLiveResource(ctx, in.ResourceType, in.ResourceID); err != nil {
		return nil, false, err
	}
	if in.ProposalKind != "grant" {
		handler, err := permissionproposal.HandlerFor(in.ProposalKind)
		if err != nil {
			return nil, false, ErrProposalUnavailable
		}
		if err := handler.Validate(ctx, proposalRequest("", in, "")); err != nil {
			if errors.Is(err, permissionproposal.ErrStale) {
				return nil, false, ErrInvalidRequest
			}
			return nil, false, err
		}
	} else if err := s.validateRequestOperations(ctx, in.ResourceType, in.Operations); err != nil {
		return nil, false, err
	}
	if in.ProposalKind == "grant" {
		alreadyGranted, err := s.hasRequestedPermission(ctx, in.RequesterID, in.ResourceType, in.ResourceID, in.Operations)
		if err != nil {
			return nil, false, err
		}
		if alreadyGranted {
			return nil, false, ErrPermissionAlreadyGranted
		}
	}
	// Reject a request that can never produce a usable grant. The decision path
	// repeats this check because an already-held prerequisite may be revoked
	// after creation but before a reviewer approves the request.
	if in.ProposalKind == "grant" && finegrained.Assembled() {
		err := s.enforcer.Transaction(ctx, func(tx *authz.PolicyTransaction) error {
			missing, err := missingUnrequestedPrerequisites(ctx, tx, in.RequesterID, in.ResourceType, in.ResourceID, in.Operations)
			if err != nil {
				return err
			}
			if len(missing) > 0 {
				return ErrPrerequisiteMissing
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	}
	requestKey := requestFingerprint(in)
	id := uuid.NewV7().String()
	req := model.PermissionRequest{
		ID: id, RequestKey: requestKey, RequesterID: in.RequesterID,
		ResourceType: in.ResourceType, ResourceID: in.ResourceID, ResourceName: in.ResourceName,
		Operation: in.Operation, ProposalKind: in.ProposalKind, ProposalPayload: string(in.ProposalPayload), Reason: in.Reason, Status: StatusPending, GrantID: grantID(id),
	}
	result := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&req)
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected == 1 {
		rows := make([]model.PermissionRequestOperation, 0, len(in.Operations))
		for _, operation := range in.Operations {
			operationID := uuid.NewV7().String()
			rows = append(rows, model.PermissionRequestOperation{ID: operationID, RequestID: req.ID, Operation: operation})
		}
		if len(rows) > 0 {
			if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
				return nil, false, err
			}
		}
	}
	var stored model.PermissionRequest
	if err := s.db.WithContext(ctx).First(&stored, "request_key = ?", requestKey).Error; err != nil {
		return nil, false, err
	}
	if stored.RequesterID != in.RequesterID || stored.ResourceType != in.ResourceType || stored.ResourceID != in.ResourceID {
		return nil, false, ErrInvalidRequest
	}
	storedOperations, err := s.requestOperations(ctx, s.db, &stored)
	if err != nil || !sameOperations(storedOperations, in.Operations) || stored.ProposalKind != in.ProposalKind || stored.ProposalPayload != string(in.ProposalPayload) {
		return nil, false, ErrInvalidRequest
	}
	if err := s.syncAllReviewers(ctx, s.db, &stored); err != nil {
		return nil, false, err
	}
	if stored.Status != StatusPending && stored.Status != StatusNoReviewer {
		retireRequestKey(&stored)
		if err := s.db.WithContext(ctx).Model(&stored).Update("request_key", stored.RequestKey).Error; err != nil {
			return nil, false, err
		}
		return s.Create(ctx, in)
	}
	created := result.RowsAffected == 1
	if created {
		s.notifyCreated(ctx, &stored)
	}
	return &stored, created, nil
}

// validateRequestOperations rejects operations that do not exist on the
// target type. Child permissions inherit only the explicitly configured parent
// operation mapping; accepting arbitrary knowledge-network operations would
// create applications that no legitimate reviewer can approve.
func (s *Service) validateRequestOperations(ctx context.Context, resourceType string, operations []string) error {
	if !finegrained.Assembled() {
		if len(operations) != 1 || operations[0] != authz.ActFullBusinessAccess {
			return ErrInvalidRequest
		}
		if _, ok := authz.CommunityBundleOperations(resourceType); !ok {
			return ErrInvalidRequest
		}
		return nil
	}
	registered, err := s.enforcer.Registry().Operations(ctx, resourceType)
	if err != nil {
		return err
	}
	available := make(map[string]bool, len(registered))
	for _, operation := range registered {
		available[operation.ID] = operation.IsGrantable()
	}
	seen := make(map[string]bool, len(operations))
	for _, operation := range operations {
		if seen[operation] || !available[operation] {
			return ErrInvalidRequest
		}
		seen[operation] = true
	}
	return nil
}

// hasRequestedPermission checks whether creating a request would duplicate an
// existing effective permission. Community stores one full-business bundle, so
// it is already granted only when every bundled operation is effective. In a
// fine-grained request, one existing requested operation is sufficient: callers
// must submit only the operations that are actually missing. Approval must not
// use this check: an approved request owns an independent grant source even
// when another source has already made the permission effective.
func (s *Service) hasRequestedPermission(ctx context.Context, accessorID, resourceType, resourceID string, operations []string) (bool, error) {
	checkOperations := operations
	communityBundle := false
	if !finegrained.Assembled() {
		var ok bool
		checkOperations, ok = authz.CommunityBundleOperations(resourceType)
		if !ok {
			return false, ErrInvalidRequest
		}
		communityBundle = true
	}
	for _, operation := range checkOperations {
		allowed, err := s.enforcer.CheckContext(ctx, accessorID, resourceType, resourceID, operation)
		if err != nil {
			return false, err
		}
		if allowed && !communityBundle {
			return true, nil
		}
		if !allowed && communityBundle {
			return false, nil
		}
	}
	return communityBundle, nil
}

// missingUnrequestedPrerequisites verifies that the requested operations will
// still be usable when they are granted. A prerequisite included in the same
// request is valid because the approval writes both grants atomically.
func missingUnrequestedPrerequisites(ctx context.Context, tx *authz.PolicyTransaction, accessorID, resourceType, resourceID string, operations []string) ([]string, error) {
	requirements, err := tx.Requirements(ctx, resourceType, operations)
	if err != nil {
		return nil, err
	}
	requested := make(map[string]bool, len(operations))
	for _, operation := range operations {
		requested[operation] = true
	}
	missing := make([]string, 0)
	seen := make(map[string]bool)
	for _, operation := range operations {
		for _, required := range requirements[operation] {
			if requested[required] || seen[required] {
				continue
			}
			allowed, err := tx.Check(accessorID, resourceType, resourceID, required)
			if err != nil {
				return nil, err
			}
			if !allowed {
				missing = append(missing, required)
				seen[required] = true
			}
		}
	}
	return missing, nil
}

// authorizationRoot follows the registered instance parent chain. This covers
// both BKN children and Resource -> Catalog without hard-coding resource types.
func (s *Service) authorizationRoot(ctx context.Context, resourceType, resourceID string) (string, string, error) {
	seen := map[string]bool{}
	for i := 0; i < 16; i++ {
		key := resourceType + ":" + resourceID
		if seen[key] {
			return "", "", ErrInvalidRequest
		}
		seen[key] = true
		var parent model.ResourceParent
		lookup := s.db.WithContext(ctx).Where("resource_type_id = ? AND resource_id = ?", resourceType, resourceID).Limit(1).Find(&parent)
		if lookup.Error != nil {
			return "", "", lookup.Error
		}
		if lookup.RowsAffected == 0 {
			// Knowledge-network child IDs are canonically stored as
			// "<knowledge-network-id>/<child-id>". Use that trusted identity
			// shape as a fallback while lifecycle synchronization catches up,
			// so inherited root authorization remains effective.
			if parentID, ok := knowledgeNetworkParentFromChildID(resourceType, resourceID); ok {
				return "knowledge_network", parentID, nil
			}
			return resourceType, resourceID, nil
		}
		resourceType, resourceID = parent.ParentTypeID, parent.ParentID
	}
	return "", "", ErrInvalidRequest
}

func knowledgeNetworkParentFromChildID(resourceType, resourceID string) (string, bool) {
	switch resourceType {
	case "concept_group", "object_type", "relation_type", "action_type", "metric":
		parts := strings.SplitN(strings.TrimSpace(resourceID), "/", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], true
		}
	}
	return "", false
}

type reviewerContext struct {
	rootType, rootID string
	operations       []string
}

// resolveReviewerContext loads request-scoped data once. The same root and
// operations are used for every candidate reviewer, so resolving them inside
// each eligibility check turns one application into repeated database work.
func (s *Service) resolveReviewerContext(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) (reviewerContext, error) {
	operations, err := s.requestOperations(ctx, db, req)
	if err != nil {
		return reviewerContext{}, err
	}
	rootType, rootID, err := s.authorizationRoot(ctx, req.ResourceType, req.ResourceID)
	if err != nil {
		return reviewerContext{}, err
	}
	return reviewerContext{rootType: rootType, rootID: rootID, operations: operations}, nil
}

// syncReviewerWithContext updates one user's materialized eligibility. The
// final authorization decision is still checked at review time, so this row is
// an inbox index rather than an authority source.
func (s *Service) syncReviewerWithContext(ctx context.Context, db *gorm.DB, req *model.PermissionRequest, reviewerID string, reviewerContext reviewerContext) (bool, error) {
	reviewerID = strings.TrimSpace(reviewerID)
	if reviewerID == "" || reviewerID == req.RequesterID {
		return false, nil
	}
	eligible, err := s.canReviewWithContext(ctx, reviewerID, req, reviewerContext)
	if err != nil {
		return false, err
	}
	status := ReviewerRevoked
	if eligible {
		status = ReviewerActive
	}
	reviewerRecordID := uuid.NewV7().String()
	record := model.PermissionRequestReviewer{
		ID: reviewerRecordID, RequestID: req.ID, ReviewerID: reviewerID,
		EligibilityStatus: status, AuthorizationRootType: reviewerContext.rootType, AuthorizationRootID: reviewerContext.rootID,
	}
	if err := db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "request_id"}, {Name: "reviewer_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"eligibility_status":      status,
			"authorization_root_type": reviewerContext.rootType,
			"authorization_root_id":   reviewerContext.rootID,
			"updated_at":              time.Now().UTC(),
		}),
	}).Create(&record).Error; err != nil {
		return false, err
	}
	return eligible, nil
}

func (s *Service) refreshRequestReviewerStatus(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) error {
	if req.Status != StatusPending && req.Status != StatusNoReviewer {
		return nil
	}
	var active int64
	if err := db.WithContext(ctx).Model(&model.PermissionRequestReviewer{}).
		Where("request_id = ? AND eligibility_status = ?", req.ID, ReviewerActive).Count(&active).Error; err != nil {
		return err
	}
	next := StatusNoReviewer
	if active > 0 {
		next = StatusPending
	}
	if next == req.Status {
		return nil
	}
	if err := db.WithContext(ctx).Model(req).Update("status", next).Error; err != nil {
		return err
	}
	req.Status = next
	return nil
}

// syncAllReviewers materializes every enabled human who can currently review
// this active request. It is used on create and immediately before a decision
// so role expansion is evaluated by the authorization engine, not by a raw
// policy-table scan.
func (s *Service) syncAllReviewers(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) error {
	if req.Status != StatusPending && req.Status != StatusNoReviewer {
		return nil
	}
	var users []model.User
	if err := db.WithContext(ctx).Where("enabled = ? AND account_type NOT IN ?", true, []model.AccountType{model.AccountTypeApp, model.AccountTypeContactor}).Find(&users).Error; err != nil {
		return err
	}
	reviewerContext, err := s.resolveReviewerContext(ctx, db, req)
	if err != nil {
		return err
	}
	userIDs := make([]string, 0, len(users))
	for _, user := range users {
		userIDs = append(userIDs, user.ID)
		if _, err := s.syncReviewerWithContext(ctx, db, req, user.ID, reviewerContext); err != nil {
			return err
		}
	}
	// A disabled/deleted non-human account no longer appears in the directory
	// query above. Retain its row for audit but remove it from the actionable
	// reviewer set.
	stale := db.WithContext(ctx).Model(&model.PermissionRequestReviewer{}).
		Where("request_id = ? AND eligibility_status = ?", req.ID, ReviewerActive)
	if len(userIDs) > 0 {
		stale = stale.Where("reviewer_id NOT IN ?", userIDs)
	}
	if err := stale.Update("eligibility_status", ReviewerRevoked).Error; err != nil {
		return err
	}
	return s.refreshRequestReviewerStatus(ctx, db, req)
}

// syncReviewerInbox catches authorization changes without relying on a caller
// to enumerate requests: when a user opens the todo list, all active requests
// are refreshed for that user.
func (s *Service) syncReviewerInbox(ctx context.Context, reviewerID string) error {
	eligibleAccount, err := s.isEligibleReviewerAccount(ctx, s.db, reviewerID)
	if err != nil {
		return err
	}
	if !eligibleAccount {
		// Keep an old materialized row for audit, but make it non-actionable if
		// the account was disabled or changed to a non-person account type.
		return s.db.WithContext(ctx).Model(&model.PermissionRequestReviewer{}).
			Where("reviewer_id = ? AND eligibility_status = ?", reviewerID, ReviewerActive).
			Update("eligibility_status", ReviewerRevoked).Error
	}
	var requests []model.PermissionRequest
	if err := s.db.WithContext(ctx).Where("status IN ? AND requester_id <> ?", []string{StatusPending, StatusNoReviewer}, reviewerID).Find(&requests).Error; err != nil {
		return err
	}
	if err := s.hydrateRequestOperations(ctx, s.db, requests); err != nil {
		return err
	}
	for i := range requests {
		reviewerContext, err := s.resolveReviewerContext(ctx, s.db, &requests[i])
		if err != nil {
			return err
		}
		if _, err := s.syncReviewerWithContext(ctx, s.db, &requests[i], reviewerID, reviewerContext); err != nil {
			return err
		}
		if err := s.refreshRequestReviewerStatus(ctx, s.db, &requests[i]); err != nil {
			return err
		}
	}
	return nil
}

// SyncReviewerInbox is the authorization-change hook for bkn-safe write
// paths. A grant or revoke for one user can call it after commit to make that
// user's active reviewer rows immediately consistent, without scanning the
// entire directory.
func (s *Service) SyncReviewerInbox(ctx context.Context, reviewerID string) error {
	reviewerID = strings.TrimSpace(reviewerID)
	if reviewerID == "" || len(reviewerID) > 64 {
		return ErrInvalidRequest
	}
	return s.syncReviewerInbox(ctx, reviewerID)
}

// isEligibleReviewerAccount verifies the directory identity that is behind a
// reviewer ID. Authorization alone is insufficient here: application and
// contact accounts may hold resource permissions, but are never people who
// can participate in an approval workflow.
func (s *Service) isEligibleReviewerAccount(ctx context.Context, db *gorm.DB, reviewerID string) (bool, error) {
	reviewerID = strings.TrimSpace(reviewerID)
	if reviewerID == "" || len(reviewerID) > 64 {
		return false, nil
	}
	var user model.User
	err := db.WithContext(ctx).First(&user, "id = ?", reviewerID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return user.Enabled && user.AccountType != model.AccountTypeApp && user.AccountType != model.AccountTypeContactor, nil
}

func (s *Service) canReview(ctx context.Context, reviewer string, req *model.PermissionRequest) (bool, error) {
	if reviewer == "" || reviewer == req.RequesterID {
		return false, nil
	}
	eligibleAccount, err := s.isEligibleReviewerAccount(ctx, s.db, reviewer)
	if err != nil || !eligibleAccount {
		return false, err
	}
	admin, err := s.enforcer.CheckContext(ctx, reviewer, "admin-authz", "*", "grant")
	if err != nil || admin {
		return admin, err
	}
	reviewerContext, err := s.resolveReviewerContext(ctx, s.db, req)
	if err != nil {
		return false, err
	}
	return s.canReviewWithContext(ctx, reviewer, req, reviewerContext)
}

// canReviewWithContext keeps the final eligibility decision realtime while
// sharing request-scoped lookup results among a batch of candidate reviewers.
func (s *Service) canReviewWithContext(ctx context.Context, reviewer string, req *model.PermissionRequest, reviewerContext reviewerContext) (bool, error) {
	if reviewer == "" || reviewer == req.RequesterID {
		return false, nil
	}
	admin, err := s.enforcer.CheckContext(ctx, reviewer, "admin-authz", "*", "grant")
	if err != nil || admin {
		return admin, err
	}
	// A user may be explicitly delegated authorize on the child itself. The
	// parent root check keeps inherited knowledge-network authorization valid.
	authorize, err := s.enforcer.CheckContext(ctx, reviewer, req.ResourceType, req.ResourceID, "authorize")
	if err != nil {
		return false, err
	}
	if !authorize && (reviewerContext.rootType != req.ResourceType || reviewerContext.rootID != req.ResourceID) {
		authorize, err = s.enforcer.CheckContext(ctx, reviewer, reviewerContext.rootType, reviewerContext.rootID, "authorize")
		if err != nil {
			return false, err
		}
	}
	// full_business_access is the one logical Community request operation. It
	// never matches CheckContext by design, so only this exact operation may use
	// the durable bundle as reviewer evidence; authorize and every other
	// operation still follow the normal checks below.
	if !finegrained.Assembled() && len(reviewerContext.operations) == 1 && reviewerContext.operations[0] == authz.ActFullBusinessAccess {
		records, err := s.enforcer.PolicyRecords(authz.PolicyFilter{
			AccessorID: reviewer, Object: req.ResourceType + ":" + req.ResourceID,
			Operation: authz.ActFullBusinessAccess, Effect: authz.EffectAllow,
			PolicySource: authz.PolicySourceCommunityBundle,
		})
		return len(records) > 0, err
	}
	for _, operation := range reviewerContext.operations {
		allowedOperation, err := s.enforcer.CheckContext(ctx, reviewer, req.ResourceType, req.ResourceID, operation)
		if err != nil || !allowedOperation {
			return false, err
		}
	}
	if authorize {
		return true, nil
	}
	// Community authorization is a full-business bundle rather than a
	// professional object rule. A bundle holder may approve requests for this
	// exact resource, while the bundle deliberately remains non-authorize at
	// runtime and cannot be used through generic object-grant endpoints.
	if !finegrained.Assembled() {
		records, err := s.enforcer.PolicyRecords(authz.PolicyFilter{
			AccessorID: reviewer, Object: req.ResourceType + ":" + req.ResourceID,
			Operation: authz.ActFullBusinessAccess, Effect: authz.EffectAllow,
			PolicySource: authz.PolicySourceCommunityBundle,
		})
		return len(records) > 0, err
	}
	return false, nil
}

// CanReview exposes the same current-time reviewer check used by decisions.
func (s *Service) CanReview(ctx context.Context, reviewer string, req *model.PermissionRequest) (bool, error) {
	return s.canReview(ctx, reviewer, req)
}

// CanView allows the requester and an actual historical reviewer to read an
// immutable request record even after the resource has been deleted or the
// reviewer's grant has since been revoked. It deliberately falls back to the
// realtime CanReview check only for users that have not made a decision.
// Decision endpoints continue to use CanReview, so historical access never
// revives approval authority.
func (s *Service) CanView(ctx context.Context, accessor string, req *model.PermissionRequest) (bool, error) {
	if accessor == "" {
		return false, nil
	}
	if accessor == req.RequesterID {
		return true, nil
	}
	var count int64
	if err := s.db.WithContext(ctx).Model(&model.PermissionRequestDecision{}).
		Where("request_id = ? AND reviewer_id = ?", req.ID, accessor).Count(&count).Error; err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	return s.canReview(ctx, accessor, req)
}

// hasUnreviewedEligibleReviewer determines whether rejection should leave the
// request pending. The final eligibility check is intentionally realtime.
func (s *Service) hasUnreviewedEligibleReviewer(ctx context.Context, db *gorm.DB, req *model.PermissionRequest) (bool, error) {
	var users []model.User
	if err := db.WithContext(ctx).Where("enabled = ? AND account_type NOT IN ?", true, []model.AccountType{model.AccountTypeApp, model.AccountTypeContactor}).Find(&users).Error; err != nil {
		return false, err
	}
	var reviewed []string
	if err := db.WithContext(ctx).Model(&model.PermissionRequestDecision{}).Where("request_id = ?", req.ID).Pluck("reviewer_id", &reviewed).Error; err != nil {
		return false, err
	}
	reviewerContext, err := s.resolveReviewerContext(ctx, db, req)
	if err != nil {
		return false, err
	}
	done := make(map[string]bool, len(reviewed))
	for _, id := range reviewed {
		done[id] = true
	}
	for _, user := range users {
		if done[user.ID] {
			continue
		}
		ok, err := s.canReviewWithContext(ctx, user.ID, req, reviewerContext)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// Decide records one review. The first valid approval closes the request and
// grants the requesting user's exact permission tuple. Rejection only removes that reviewer's todo;
// another currently eligible reviewer may still approve.
func (s *Service) Decide(ctx context.Context, requestID string, in DecisionInput) (*model.PermissionRequest, error) {
	if !validDecisionInput(&in) {
		return nil, ErrInvalidRequest
	}
	var result model.PermissionRequest
	err := s.enforcer.Transaction(ctx, func(tx *authz.PolicyTransaction) error {
		var req model.PermissionRequest
		if err := tx.DB().Clauses(clause.Locking{Strength: "UPDATE"}).First(&req, "id = ?", requestID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if req.Status != StatusPending && req.Status != StatusNoReviewer {
			// A client may retry after the approval transaction has committed but
			// before it receives the response. The original reviewer's identical
			// approval is therefore a no-op success only while this request's own
			// grant source still exists. Do not extend this exception to other
			// reviewers, decisions, or independently revoked sources.
			if req.Status == StatusGranted && in.Decision == "approve" {
				var prior model.PermissionRequestDecision
				err := tx.DB().Where("request_id = ? AND reviewer_id = ? AND decision = ?", req.ID, in.ReviewerID, "approve").First(&prior).Error
				if err == nil {
					operations, operationsErr := s.requestOperations(ctx, tx.DB(), &req)
					if operationsErr != nil {
						return operationsErr
					}
					exists, sourceErr := requestGrantSourceExists(tx.DB(), &req, operations)
					if sourceErr != nil {
						return sourceErr
					}
					if exists {
						result = req
						return nil
					}
				}
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
			return ErrClosed
		}
		// Inside the decision the change rolls back with ErrResourceDeleted,
		// so a later read records it and tells the requester.
		if _, err := s.refreshResourceLiveness(ctx, tx.DB(), &req); err != nil {
			return err
		}
		if req.Status == StatusResourceDeleted {
			return ErrResourceDeleted
		}
		// Refresh the materialized reviewer set under the same transaction that
		// records the decision. A no_reviewer request may only become pending
		// through this resolver; it cannot be claimed by an arbitrary caller.
		if err := s.syncAllReviewers(ctx, tx.DB(), &req); err != nil {
			return err
		}
		if req.Status != StatusPending {
			return ErrForbidden
		}
		ok, err := s.canReview(ctx, in.ReviewerID, &req)
		if err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
		if in.Decision == "reject" {
			decisionID := uuid.NewV7().String()
			decision := model.PermissionRequestDecision{ID: decisionID, RequestID: req.ID, ReviewerID: in.ReviewerID, Decision: in.Decision, Comment: in.Comment}
			if err := tx.DB().Create(&decision).Error; err != nil {
				return err
			}
			hasNext, err := s.hasUnreviewedEligibleReviewer(ctx, tx.DB(), &req)
			if err != nil {
				return err
			}
			if !hasNext {
				now := time.Now().UTC()
				req.Status, req.RejectedAt = StatusRejected, &now
				retireRequestKey(&req)
				if err := tx.DB().Save(&req).Error; err != nil {
					return err
				}
			}
		}
		if in.Decision == "approve" {
			operations, err := s.requestOperations(ctx, tx.DB(), &req)
			if err != nil {
				return err
			}
			if req.ProposalKind != "" && req.ProposalKind != "grant" {
				handler, err := permissionproposal.HandlerFor(req.ProposalKind)
				if err != nil {
					return ErrProposalUnavailable
				}
				proposal := proposalRequestFor(&req, in.ReviewerID)
				if err := handler.Validate(ctx, proposal); err != nil {
					if !errors.Is(err, permissionproposal.ErrStale) {
						return err
					}
					decisionID := uuid.NewV7().String()
					decision := model.PermissionRequestDecision{ID: decisionID, RequestID: req.ID, ReviewerID: in.ReviewerID, Decision: DecisionInvalidated, Comment: in.Comment}
					if err := tx.DB().Create(&decision).Error; err != nil {
						return err
					}
					req.Status = StatusInvalidated
					retireRequestKey(&req)
					if err := tx.DB().Save(&req).Error; err != nil {
						return err
					}
					result = req
					return nil
				}
				decisionID := uuid.NewV7().String()
				decision := model.PermissionRequestDecision{ID: decisionID, RequestID: req.ID, ReviewerID: in.ReviewerID, Decision: in.Decision, Comment: in.Comment}
				if err := tx.DB().Create(&decision).Error; err != nil {
					return err
				}
				if handler.ApprovalMode() == permissionproposal.ApprovalModeApproveOnly {
					now := time.Now().UTC()
					req.Status, req.ApprovedBy, req.ApprovedAt = StatusGranted, in.ReviewerID, &now
					retireRequestKey(&req)
					if err := tx.DB().Save(&req).Error; err != nil {
						return err
					}
					result = req
					return nil
				}
				if err := handler.Apply(ctx, tx.DB(), proposal); err != nil {
					if !errors.Is(err, permissionproposal.ErrStale) {
						return err
					}
					if err := tx.DB().Model(&model.PermissionRequestDecision{}).Where("id = ?", decision.ID).Update("decision", DecisionInvalidated).Error; err != nil {
						return err
					}
					req.Status = StatusInvalidated
					retireRequestKey(&req)
					if err := tx.DB().Save(&req).Error; err != nil {
						return err
					}
					result = req
					return nil
				}
				now := time.Now().UTC()
				req.Status, req.ApprovedBy, req.ApprovedAt = StatusGranted, in.ReviewerID, &now
				retireRequestKey(&req)
				if err := tx.DB().Save(&req).Error; err != nil {
					return err
				}
				result = req
				return nil
			}
			if finegrained.Assembled() {
				missing, err := missingUnrequestedPrerequisites(ctx, tx, req.RequesterID, req.ResourceType, req.ResourceID, operations)
				if err != nil {
					return err
				}
				if len(missing) > 0 {
					decisionID := uuid.NewV7().String()
					decision := model.PermissionRequestDecision{ID: decisionID, RequestID: req.ID, ReviewerID: in.ReviewerID, Decision: DecisionInvalidated, Comment: in.Comment}
					if err := tx.DB().Create(&decision).Error; err != nil {
						return err
					}
					req.Status = StatusInvalidated
					retireRequestKey(&req)
					if err := tx.DB().Save(&req).Error; err != nil {
						return err
					}
					result = req
					return nil
				}
			}
			decisionID := uuid.NewV7().String()
			decision := model.PermissionRequestDecision{ID: decisionID, RequestID: req.ID, ReviewerID: in.ReviewerID, Decision: in.Decision, Comment: in.Comment}
			if err := tx.DB().Create(&decision).Error; err != nil {
				return err
			}
			if finegrained.Assembled() {
				for _, operation := range operations {
					grantID := req.GrantID
					if len(operations) > 1 {
						grantID = grantIDForOperation(req.ID, operation)
					}
					if _, err = tx.GrantPolicy(authz.PolicyGrant{
						GrantID: grantID, AccessorID: req.RequesterID,
						Object: req.ResourceType + ":" + req.ResourceID, Operation: operation,
						Effect: authz.EffectAllow, PolicySource: authz.PolicySourceProfessionalRule,
						AuthoritySource: authz.AuthoritySourcePermissionRequest, CreatedBy: in.ReviewerID,
					}); err != nil {
						return err
					}
				}
			} else {
				_, err = tx.GrantCommunityBundleBy(req.GrantID, req.RequesterID, req.ResourceType, req.ResourceID,
					authz.AuthoritySourcePermissionRequest, in.ReviewerID)
			}
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			req.Status, req.ApprovedBy, req.ApprovedAt = StatusGranted, in.ReviewerID, &now
			retireRequestKey(&req)
			if err := tx.DB().Save(&req).Error; err != nil {
				return err
			}
		}
		result = req
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyDecided(ctx, &result, in.ReviewerID)
	return &result, nil
}

func (s *Service) ListRequested(ctx context.Context, requester string) ([]model.PermissionRequest, error) {
	if err := s.normalizeLegacyConfigurationStatuses(ctx); err != nil {
		return nil, err
	}
	var rows []model.PermissionRequest
	err := s.db.WithContext(ctx).Where("requester_id = ?", requester).Order("created_at DESC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		// A temporary resource-service outage must not hide the applicant's
		// history. Approval remains fail-closed in Decide.
		s.refreshForRead(ctx, &rows[i])
	}
	if err := s.hydrateRequests(ctx, s.db, rows); err != nil {
		return nil, err
	}
	return rows, s.hydrateReviewerSummary(ctx, s.db, rows)
}

func (s *Service) ListRequestedPage(ctx context.Context, requester string, page PageOptions) (RequestPage, error) {
	if err := s.normalizeLegacyConfigurationStatuses(ctx); err != nil {
		return RequestPage{}, err
	}
	page = normalizePage(page)
	q := applyRequestFilters(s.db.WithContext(ctx).Model(&model.PermissionRequest{}).Where("requester_id = ?", requester), page)
	var result RequestPage
	if err := q.Count(&result.TotalCount).Error; err != nil {
		return result, err
	}
	err := q.Order(requestPageOrder("", page)).Limit(page.Limit).Offset(page.Offset).Find(&result.Entries).Error
	if err != nil {
		return result, err
	}
	for i := range result.Entries {
		s.refreshForRead(ctx, &result.Entries[i])
	}
	if err := s.hydrateRequests(ctx, s.db, result.Entries); err != nil {
		return result, err
	}
	return result, s.hydrateReviewerSummary(ctx, s.db, result.Entries)
}

func (s *Service) Get(ctx context.Context, id string) (*model.PermissionRequest, error) {
	if err := s.normalizeLegacyConfigurationStatuses(ctx); err != nil {
		return nil, err
	}
	var request model.PermissionRequest
	if err := s.db.WithContext(ctx).First(&request, "id = ?", strings.TrimSpace(id)).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	// Detail should show a confirmed deletion, but an unavailable resource
	// service does not make the request itself unreadable.
	s.refreshForRead(ctx, &request)
	requests := []model.PermissionRequest{request}
	if err := s.hydrateRequests(ctx, s.db, requests); err != nil {
		return nil, err
	}
	if err := s.hydrateReviewerSummary(ctx, s.db, requests); err != nil {
		return nil, err
	}
	return &requests[0], nil
}

func (s *Service) ListDecisions(ctx context.Context, id string) ([]model.PermissionRequestDecision, error) {
	var rows []model.PermissionRequestDecision
	if err := s.db.WithContext(ctx).Where("request_id = ?", strings.TrimSpace(id)).Order("created_at ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return rows, nil
	}
	reviewerIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		reviewerIDs = append(reviewerIDs, row.ReviewerID)
	}
	var users []model.User
	if err := s.db.WithContext(ctx).Where("id IN ?", reviewerIDs).Find(&users).Error; err != nil {
		return nil, err
	}
	names := make(map[string]string, len(users))
	for _, user := range users {
		name := strings.TrimSpace(user.Name)
		if name == "" {
			name = user.Account
		}
		names[user.ID] = name
	}
	for i := range rows {
		rows[i].ReviewerName = names[rows[i].ReviewerID]
	}
	return rows, nil
}

// Cancel lets the applicant withdraw an active request before a grant exists.
func (s *Service) Cancel(ctx context.Context, id, requester string) (*model.PermissionRequest, error) {
	var result model.PermissionRequest
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var request model.PermissionRequest
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&request, "id = ?", strings.TrimSpace(id)).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if request.RequesterID != requester {
			return ErrForbidden
		}
		if _, err := s.refreshResourceLiveness(ctx, tx, &request); err != nil {
			return err
		}
		if request.Status != StatusPending && request.Status != StatusNoReviewer {
			return ErrClosed
		}
		request.Status = StatusCancelled
		retireRequestKey(&request)
		if err := tx.Save(&request).Error; err != nil {
			return err
		}
		result = request
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The requester withdrew it: close the reviewers' reminder, nothing more.
	s.notifyEnded(ctx, &result)
	return &result, nil
}

func (s *Service) ListReviewed(ctx context.Context, reviewer string) ([]model.PermissionRequest, error) {
	if err := s.normalizeLegacyConfigurationStatuses(ctx); err != nil {
		return nil, err
	}
	var rows []model.PermissionRequest
	err := s.db.WithContext(ctx).Model(&model.PermissionRequest{}).Joins("JOIN permission_request_decision d ON d.request_id = permission_request.id").Where("d.reviewer_id = ?", reviewer).Order("d.created_at DESC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if err := s.hydrateRequests(ctx, s.db, rows); err != nil {
		return nil, err
	}
	return rows, s.hydrateReviewedAt(ctx, s.db, reviewer, rows)
}

func (s *Service) ListReviewedPage(ctx context.Context, reviewer string, page PageOptions) (RequestPage, error) {
	if err := s.normalizeLegacyConfigurationStatuses(ctx); err != nil {
		return RequestPage{}, err
	}
	page = normalizePage(page)
	q := applyRequestFilters(s.db.WithContext(ctx).Model(&model.PermissionRequest{}).Joins("JOIN permission_request_decision d ON d.request_id = permission_request.id").Where("d.reviewer_id = ?", reviewer), page)
	var result RequestPage
	if err := q.Count(&result.TotalCount).Error; err != nil {
		return result, err
	}
	// "created_at" means the time of the review for this view, rather than
	// the original submission time.
	err := q.Order(requestPageOrder("d", page)).Limit(page.Limit).Offset(page.Offset).Find(&result.Entries).Error
	if err != nil {
		return result, err
	}
	if err := s.hydrateRequests(ctx, s.db, result.Entries); err != nil {
		return result, err
	}
	return result, s.hydrateReviewedAt(ctx, s.db, reviewer, result.Entries)
}

func (s *Service) ListPending(ctx context.Context) ([]model.PermissionRequest, error) {
	var rows []model.PermissionRequest
	err := s.db.WithContext(ctx).Where("status = ?", StatusPending).Order("created_at ASC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	active := rows[:0]
	for i := range rows {
		s.refreshForRead(ctx, &rows[i])
		if rows[i].Status != StatusResourceDeleted {
			active = append(active, rows[i])
		}
	}
	rows = active
	return rows, s.hydrateRequests(ctx, s.db, rows)
}

func (s *Service) ListAllDecisions(ctx context.Context) ([]model.PermissionRequestDecision, error) {
	var rows []model.PermissionRequestDecision
	err := s.db.WithContext(ctx).Order("created_at DESC").Find(&rows).Error
	return rows, err
}

func (s *Service) ListTodo(ctx context.Context, reviewer string) ([]model.PermissionRequest, error) {
	page, err := s.ListTodoPage(ctx, reviewer, PageOptions{Limit: 200, Sort: "created_at", Direction: "asc"})
	return page.Entries, err
}

// GetTodoSummary returns the lightweight navigation badge projection. Unlike
// ListTodoPage it does not perform an authorization refresh for every active
// request, so regular foreground polling cannot turn into a full inbox scan.
// The reviewer snapshot is refreshed by application creation and authorization
// write hooks; approval still checks eligibility against live authorization.
func (s *Service) GetTodoSummary(ctx context.Context, reviewer string) (TodoSummary, error) {
	reviewer = strings.TrimSpace(reviewer)
	if reviewer == "" || len(reviewer) > 64 {
		return TodoSummary{}, ErrInvalidRequest
	}
	eligibleAccount, err := s.isEligibleReviewerAccount(ctx, s.db, reviewer)
	if err != nil {
		return TodoSummary{}, err
	}
	if !eligibleAccount {
		return TodoSummary{}, nil
	}
	var result TodoSummary
	err = s.db.WithContext(ctx).Model(&model.PermissionRequest{}).
		Select("COUNT(*) AS pending_count").
		Joins("JOIN permission_request_reviewer r ON r.request_id = permission_request.id").
		Where("r.reviewer_id = ? AND r.eligibility_status = ? AND permission_request.status = ?", reviewer, ReviewerActive, StatusPending).
		Where("NOT EXISTS (SELECT 1 FROM permission_request_decision d WHERE d.request_id = permission_request.id AND d.reviewer_id = ?)", reviewer).
		Scan(&result).Error
	return result, err
}

// ListTodoPage uses the materialized reviewer set for database pagination.
// Before querying, it refreshes this reviewer's eligibility against current
// authorization so a revoked grant cannot leave a stale actionable todo.
func (s *Service) ListTodoPage(ctx context.Context, reviewer string, page PageOptions) (RequestPage, error) {
	page = normalizePage(page)
	eligibleAccount, err := s.isEligibleReviewerAccount(ctx, s.db, reviewer)
	if err != nil {
		return RequestPage{}, err
	}
	if err := s.syncReviewerInbox(ctx, reviewer); err != nil {
		return RequestPage{}, err
	}
	if !eligibleAccount {
		return RequestPage{}, nil
	}
	q := s.db.WithContext(ctx).Model(&model.PermissionRequest{}).
		Joins("JOIN permission_request_reviewer r ON r.request_id = permission_request.id").
		Where("r.reviewer_id = ? AND r.eligibility_status = ? AND permission_request.status = ?", reviewer, ReviewerActive, StatusPending).
		Where("NOT EXISTS (SELECT 1 FROM permission_request_decision d WHERE d.request_id = permission_request.id AND d.reviewer_id = ?)", reviewer)
	q = applyRequestFilters(q, page)
	var result RequestPage
	if err := q.Count(&result.TotalCount).Error; err != nil {
		return result, err
	}
	err = q.Order(requestPageOrder("permission_request", page)).Limit(page.Limit).Offset(page.Offset).Find(&result.Entries).Error
	if err != nil {
		return result, err
	}
	active := result.Entries[:0]
	for i := range result.Entries {
		s.refreshForRead(ctx, &result.Entries[i])
		if result.Entries[i].Status != StatusResourceDeleted {
			active = append(active, result.Entries[i])
		} else if result.TotalCount > 0 {
			result.TotalCount--
		}
	}
	result.Entries = active
	return result, s.hydrateRequests(ctx, s.db, result.Entries)
}
