// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permissionrequest

import (
	"context"
	"log/slog"
	"net/url"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// NotifySource is bkn-safe's name in bkn-notify, its Helm chart name.
const NotifySource = "bkn-safe"

// SetNotifier turns on in-app notifications: a reminder to the reviewers of a
// new request, closed when the request ends, and the result to the
// requester. nil leaves them off. The kinds are listed in
// docs/api/bkn-notify/kinds.md.
func (s *Service) SetNotifier(p notify.Publisher) {
	s.notifier = p
}

// createdKey names a request's reminder to its reviewers. The request ends
// once, so the ID alone tells it apart.
func createdKey(requestID string) string {
	return requestID + ":created"
}

// requestLink opens the request in Studio: the reviewer's todo tab or the
// requester's own list.
func requestLink(tab, requestID string) string {
	return "/account/permission-requests?tab=" + tab + "&order_type=permission&request_id=" + url.QueryEscape(requestID)
}

func resourceLabel(req *model.PermissionRequest) string {
	if name := strings.TrimSpace(req.ResourceName); name != "" {
		return name
	}
	return req.ResourceID
}

func english() bool {
	return i18n.DefaultLanguage == i18n.AmericanEnglish
}

// notifyCreated reminds each reviewer eligible now of a new request. Users
// who become eligible later find it in their todo list. It runs after the
// request and its reviewer set are stored.
func (s *Service) notifyCreated(ctx context.Context, req *model.PermissionRequest) {
	if s.notifier == nil || req.Status != StatusPending {
		return
	}
	var reviewers []string
	if err := s.db.WithContext(ctx).Model(&model.PermissionRequestReviewer{}).
		Where("request_id = ? AND eligibility_status = ?", req.ID, ReviewerActive).
		Order("reviewer_id").Pluck("reviewer_id", &reviewers).Error; err != nil {
		slog.Warn("skip permission request notification", "request_id", req.ID, "error", err)
		return
	}
	if len(reviewers) == 0 {
		return
	}
	hydrated := []model.PermissionRequest{*req}
	if err := s.hydrateRequests(ctx, s.db, hydrated); err != nil {
		slog.Warn("skip permission request notification", "request_id", req.ID, "error", err)
		return
	}
	requester := hydrated[0].RequesterName
	if requester == "" {
		requester = req.RequesterID
	}
	resource := resourceLabel(req)
	params := map[string]string{
		"requester_name": requester,
		"resource_name":  resource,
		"resource_type":  req.ResourceType,
	}
	if operations := hydrated[0].Operations; len(operations) > 0 {
		params["operations"] = strings.Join(operations, ",")
	}
	title, label := requester+" 申请 "+resource+" 的权限", "去审批"
	if english() {
		title, label = requester+" requests access to "+resource, "Review"
	}
	link := requestLink("todo", req.ID)
	s.publish(ctx, req.ID, notify.Notification{
		Kind:          NotifySource + ".permission_request.created",
		DedupKey:      createdKey(req.ID),
		Recipients:    reviewers,
		Params:        params,
		FallbackTitle: title,
		Link:          link,
		Actions:       []notify.Action{{ID: "review", FallbackLabel: label, Link: link}},
		// The request is already in each reviewer's pending count in the top
		// bar, so the bell must not count it again.
		TodoReminder: true,
	})
}

// resultTitles are the requester's notification titles, by final status.
var resultTitles = map[string][2]string{
	StatusGranted:         {"权限申请已通过：", "Access request approved: "},
	StatusRejected:        {"权限申请已驳回：", "Access request rejected: "},
	StatusInvalidated:     {"权限申请已失效：", "Access request no longer valid: "},
	StatusResourceDeleted: {"权限申请的资源已删除：", "Resource of the access request was deleted: "},
}

// notifyEnded closes the reviewers' reminder of a request that has ended and,
// unless the requester ended it, tells the requester the result. It runs
// after the change commits.
func (s *Service) notifyEnded(ctx context.Context, req *model.PermissionRequest) {
	if s.notifier == nil {
		return
	}
	if err := s.notifier.CloseReminder(ctx, createdKey(req.ID)); err != nil {
		slog.Warn("skip closing permission request reminder", "request_id", req.ID, "error", err)
	}
	titles, ok := resultTitles[req.Status]
	if !ok {
		return
	}
	title, label := titles[0]+resourceLabel(req), "查看申请"
	if english() {
		title, label = titles[1]+resourceLabel(req), "View request"
	}
	link := requestLink("mine", req.ID)
	s.publish(ctx, req.ID, notify.Notification{
		Kind:          NotifySource + ".permission_request." + req.Status,
		DedupKey:      req.ID + ":" + req.Status,
		Recipients:    []string{req.RequesterID},
		Params:        map[string]string{"resource_name": resourceLabel(req), "resource_type": req.ResourceType},
		FallbackTitle: title,
		Link:          link,
		Actions:       []notify.Action{{ID: "view_request", FallbackLabel: label, Link: link}},
	})
}

// notifyDecided follows a decision: a request that ended closes everyone's
// reminder and tells the requester; a rejection that leaves other reviewers
// closes only this reviewer's.
func (s *Service) notifyDecided(ctx context.Context, req *model.PermissionRequest, reviewerID string) {
	if s.notifier == nil {
		return
	}
	if req.Status == StatusPending {
		if err := s.notifier.CloseReminder(ctx, createdKey(req.ID), notify.OnlyFor(reviewerID)); err != nil {
			slog.Warn("skip closing permission request reminder", "request_id", req.ID, "error", err)
		}
		return
	}
	s.notifyEnded(ctx, req)
}

func (s *Service) publish(ctx context.Context, requestID string, n notify.Notification) {
	if err := s.notifier.Publish(ctx, n); err != nil {
		slog.Warn("skip permission request notification", "request_id", requestID, "kind", n.Kind, "error", err)
	}
}
