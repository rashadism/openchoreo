// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/openchoreo/openchoreo/internal/openchoreo-api/api/gen"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/models"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/services"
	k8sresourcessvc "github.com/openchoreo/openchoreo/internal/openchoreo-api/services/k8sresources"
)

const (
	ateDisabledMessage     = "Agent Substrate support is not enabled in this control plane"
	ateNotInstalledMessage = "Agent Substrate support is not installed in the environment's data plane"
	ateNotRenderedMessage  = "The component has no AteTemplate in this environment yet"
	ateAmbiguousMessage    = "The component's release does not render exactly one AteTemplate in its own namespace"
	ateTimeoutMessage      = "The data plane did not answer in time. A change that was asked for may still complete"
	ateBusyMessage         = "The data plane is handling too many session calls. Try again shortly"

	ateMaxSessionPage = 100
)

type ateSessionFailure struct {
	status  int
	message string
	// resource names what was not found, for a 404.
	resource string
	// retryAfter is in seconds, for a 429.
	retryAfter int
}

func (h *Handler) ateEnabled() bool {
	return h.Config != nil && h.Config.AgentSubstrate.Enabled
}

func (h *Handler) ateSessionFailure(err error) ateSessionFailure {
	var busy *k8sresourcessvc.AteSessionConflictError
	var overloaded *k8sresourcessvc.AteBusyError
	switch {
	case errors.Is(err, services.ErrForbidden):
		return ateSessionFailure{status: http.StatusForbidden}
	case errors.Is(err, k8sresourcessvc.ErrNotAteWorkload):
		return ateSessionFailure{status: http.StatusBadRequest,
			message: "Sessions are only available for components with workload type ate"}
	case errors.Is(err, k8sresourcessvc.ErrAteInvalidQuery):
		return ateSessionFailure{status: http.StatusBadRequest, message: "The limit or cursor is not valid"}
	case errors.Is(err, k8sresourcessvc.ErrReleaseBindingNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "ReleaseBinding"}
	case errors.Is(err, k8sresourcessvc.ErrProjectReleaseBindingNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "ProjectReleaseBinding"}
	case errors.Is(err, k8sresourcessvc.ErrComponentReleaseNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "ComponentRelease"}
	case errors.Is(err, k8sresourcessvc.ErrRenderedReleaseNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "RenderedRelease"}
	case errors.Is(err, k8sresourcessvc.ErrEnvironmentNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "Environment"}
	case errors.Is(err, k8sresourcessvc.ErrAteTemplateNotFound):
		return ateSessionFailure{status: http.StatusConflict, message: ateNotRenderedMessage}
	case errors.Is(err, k8sresourcessvc.ErrAteTemplateAmbiguous):
		return ateSessionFailure{status: http.StatusConflict, message: ateAmbiguousMessage}
	case errors.Is(err, k8sresourcessvc.ErrAteTimeout):
		return ateSessionFailure{status: http.StatusGatewayTimeout, message: ateTimeoutMessage}
	case errors.As(err, &overloaded):
		message := ateBusyMessage
		if overloaded.Message != "" {
			message = overloaded.Message
		}
		return ateSessionFailure{status: http.StatusTooManyRequests, message: message, retryAfter: overloaded.RetryAfter}
	case errors.Is(err, k8sresourcessvc.ErrAteSessionNotFound):
		return ateSessionFailure{status: http.StatusNotFound, resource: "Session"}
	case errors.As(err, &busy):
		return ateSessionFailure{status: http.StatusConflict, message: busy.Message}
	case errors.Is(err, k8sresourcessvc.ErrAteNotInstalled):
		return ateSessionFailure{status: http.StatusNotImplemented, message: ateNotInstalledMessage}
	}
	h.logger.Error("Session call failed", "error", err)
	return ateSessionFailure{status: http.StatusInternalServerError}
}

func toGenAteSession(s models.AteSession) gen.AteSession {
	out := gen.AteSession{
		Id:           s.ID,
		State:        s.State,
		Revision:     s.Revision,
		CreatedAt:    s.CreatedAt,
		LastActivity: s.LastActivity,
	}
	if s.ActorState != "" {
		out.ActorState = &s.ActorState
	}
	if s.Message != "" {
		out.Message = &s.Message
	}
	if s.Creator != nil {
		out.Creator = &gen.AteSessionCreator{Kind: gen.AteSessionCreatorKind(s.Creator.Kind), Id: s.Creator.ID}
		if s.Creator.Name != "" {
			out.Creator.Name = &s.Creator.Name
		}
	}
	return out
}

// GetReleaseBindingAteTemplate returns the revisions and session counts of a component that runs on Agent Substrate.
func (h *Handler) GetReleaseBindingAteTemplate(
	ctx context.Context,
	request gen.GetReleaseBindingAteTemplateRequestObject,
) (gen.GetReleaseBindingAteTemplateResponseObject, error) {
	if !h.ateEnabled() {
		return gen.GetReleaseBindingAteTemplate501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	status, err := h.services.K8sResourcesService.GetAteTemplate(ctx, request.NamespaceName, request.ReleaseBindingName)
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.GetReleaseBindingAteTemplate403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.GetReleaseBindingAteTemplate400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.GetReleaseBindingAteTemplate404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.GetReleaseBindingAteTemplate409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.GetReleaseBindingAteTemplate429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.GetReleaseBindingAteTemplate504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.GetReleaseBindingAteTemplate501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.GetReleaseBindingAteTemplate500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	out := gen.AteTemplateStatus{
		Name:      status.Name,
		Namespace: status.Namespace,
		Revisions: make([]gen.AteTemplateRevision, 0, len(status.Revisions)),
	}
	if status.ReadyRevision != "" {
		out.ReadyRevision = &status.ReadyRevision
	}
	for _, r := range status.Revisions {
		item := gen.AteTemplateRevision{
			Revision:     r.Revision,
			State:        r.State,
			CreatedAt:    r.CreatedAt,
			SleepTrigger: r.SleepTrigger,
			Sessions: gen.AteSessionCounts{
				Total: r.Sessions.Total, Awake: r.Sessions.Awake,
				Suspended: r.Sessions.Suspended, Failed: r.Sessions.Failed,
			},
		}
		if r.Message != "" {
			item.Message = &r.Message
		}
		if r.IdleAfterSeconds > 0 {
			item.IdleAfterSeconds = &r.IdleAfterSeconds
		}
		out.Revisions = append(out.Revisions, item)
	}
	return gen.GetReleaseBindingAteTemplate200JSONResponse(out), nil
}

// ListReleaseBindingAteSessions lists the sessions of a component that runs on Agent Substrate.
func (h *Handler) ListReleaseBindingAteSessions(
	ctx context.Context,
	request gen.ListReleaseBindingAteSessionsRequestObject,
) (gen.ListReleaseBindingAteSessionsResponseObject, error) {
	if !h.ateEnabled() {
		return gen.ListReleaseBindingAteSessions501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	limit := 0
	if request.Params.Limit != nil {
		limit = *request.Params.Limit
		if limit < 1 || limit > ateMaxSessionPage {
			return gen.ListReleaseBindingAteSessions400JSONResponse{
				BadRequestJSONResponse: badRequest("The limit must be between 1 and 100")}, nil
		}
	}
	cursor := ""
	if request.Params.Cursor != nil {
		cursor = *request.Params.Cursor
	}
	list, err := h.services.K8sResourcesService.ListAteSessions(ctx, request.NamespaceName, request.ReleaseBindingName, limit, cursor)
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.ListReleaseBindingAteSessions403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.ListReleaseBindingAteSessions400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.ListReleaseBindingAteSessions404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.ListReleaseBindingAteSessions409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.ListReleaseBindingAteSessions429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.ListReleaseBindingAteSessions504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.ListReleaseBindingAteSessions501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.ListReleaseBindingAteSessions500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	out := gen.AteSessionList{Items: make([]gen.AteSession, 0, len(list.Items))}
	for _, s := range list.Items {
		out.Items = append(out.Items, toGenAteSession(s))
	}
	if list.NextCursor != "" {
		out.Pagination.NextCursor = &list.NextCursor
	}
	return gen.ListReleaseBindingAteSessions200JSONResponse(out), nil
}

// GetReleaseBindingAteSession returns one session.
func (h *Handler) GetReleaseBindingAteSession(
	ctx context.Context,
	request gen.GetReleaseBindingAteSessionRequestObject,
) (gen.GetReleaseBindingAteSessionResponseObject, error) {
	if !h.ateEnabled() {
		return gen.GetReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	session, err := h.services.K8sResourcesService.GetAteSession(ctx, request.NamespaceName, request.ReleaseBindingName,
		request.SessionId.String())
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.GetReleaseBindingAteSession403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.GetReleaseBindingAteSession400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.GetReleaseBindingAteSession404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.GetReleaseBindingAteSession409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.GetReleaseBindingAteSession429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.GetReleaseBindingAteSession504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.GetReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.GetReleaseBindingAteSession500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	return gen.GetReleaseBindingAteSession200JSONResponse(toGenAteSession(*session)), nil
}

// SuspendReleaseBindingAteSession saves a session's state and frees its sandbox.
func (h *Handler) SuspendReleaseBindingAteSession(
	ctx context.Context,
	request gen.SuspendReleaseBindingAteSessionRequestObject,
) (gen.SuspendReleaseBindingAteSessionResponseObject, error) {
	if !h.ateEnabled() {
		return gen.SuspendReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	session, err := h.services.K8sResourcesService.SuspendAteSession(ctx, request.NamespaceName, request.ReleaseBindingName,
		request.SessionId.String())
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.SuspendReleaseBindingAteSession403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.SuspendReleaseBindingAteSession400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.SuspendReleaseBindingAteSession404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.SuspendReleaseBindingAteSession409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.SuspendReleaseBindingAteSession429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.SuspendReleaseBindingAteSession504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.SuspendReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.SuspendReleaseBindingAteSession500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	return gen.SuspendReleaseBindingAteSession200JSONResponse(toGenAteSession(*session)), nil
}

// WakeReleaseBindingAteSession restores a suspended session's sandbox.
func (h *Handler) WakeReleaseBindingAteSession(
	ctx context.Context,
	request gen.WakeReleaseBindingAteSessionRequestObject,
) (gen.WakeReleaseBindingAteSessionResponseObject, error) {
	if !h.ateEnabled() {
		return gen.WakeReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	session, err := h.services.K8sResourcesService.WakeAteSession(ctx, request.NamespaceName, request.ReleaseBindingName,
		request.SessionId.String())
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.WakeReleaseBindingAteSession403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.WakeReleaseBindingAteSession400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.WakeReleaseBindingAteSession404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.WakeReleaseBindingAteSession409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.WakeReleaseBindingAteSession429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.WakeReleaseBindingAteSession504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.WakeReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.WakeReleaseBindingAteSession500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	return gen.WakeReleaseBindingAteSession200JSONResponse(toGenAteSession(*session)), nil
}

// DeleteReleaseBindingAteSession deletes a session and the state saved for it.
func (h *Handler) DeleteReleaseBindingAteSession(
	ctx context.Context,
	request gen.DeleteReleaseBindingAteSessionRequestObject,
) (gen.DeleteReleaseBindingAteSessionResponseObject, error) {
	if !h.ateEnabled() {
		return gen.DeleteReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	err := h.services.K8sResourcesService.DeleteAteSession(ctx, request.NamespaceName, request.ReleaseBindingName,
		request.SessionId.String())
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.DeleteReleaseBindingAteSession403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusBadRequest:
			return gen.DeleteReleaseBindingAteSession400JSONResponse{BadRequestJSONResponse: badRequest(f.message)}, nil
		case http.StatusNotFound:
			return gen.DeleteReleaseBindingAteSession404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusConflict:
			return gen.DeleteReleaseBindingAteSession409JSONResponse{ConflictJSONResponse: conflict(f.message)}, nil
		case http.StatusTooManyRequests:
			return gen.DeleteReleaseBindingAteSession429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.DeleteReleaseBindingAteSession504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.DeleteReleaseBindingAteSession501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.DeleteReleaseBindingAteSession500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	return gen.DeleteReleaseBindingAteSession204Response{}, nil
}

// ListProjectReleaseBindingAteWorkerPools returns the Agent Substrate worker pools of a project in an environment.
func (h *Handler) ListProjectReleaseBindingAteWorkerPools(
	ctx context.Context,
	request gen.ListProjectReleaseBindingAteWorkerPoolsRequestObject,
) (gen.ListProjectReleaseBindingAteWorkerPoolsResponseObject, error) {
	if !h.ateEnabled() {
		return gen.ListProjectReleaseBindingAteWorkerPools501JSONResponse{NotImplementedJSONResponse: notImplemented(ateDisabledMessage)}, nil
	}
	pools, err := h.services.K8sResourcesService.ListAteWorkerPools(ctx, request.NamespaceName, request.ProjectReleaseBindingName)
	if err != nil {
		f := h.ateSessionFailure(err)
		switch f.status {
		case http.StatusForbidden:
			return gen.ListProjectReleaseBindingAteWorkerPools403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		case http.StatusNotFound:
			return gen.ListProjectReleaseBindingAteWorkerPools404JSONResponse{NotFoundJSONResponse: notFound(f.resource)}, nil
		case http.StatusTooManyRequests:
			return gen.ListProjectReleaseBindingAteWorkerPools429JSONResponse{TooManyRequestsJSONResponse: tooManyRequests(f.message, f.retryAfter)}, nil
		case http.StatusGatewayTimeout:
			return gen.ListProjectReleaseBindingAteWorkerPools504JSONResponse{GatewayTimeoutJSONResponse: gatewayTimeout(f.message)}, nil
		case http.StatusNotImplemented:
			return gen.ListProjectReleaseBindingAteWorkerPools501JSONResponse{NotImplementedJSONResponse: notImplemented(f.message)}, nil
		}
		return gen.ListProjectReleaseBindingAteWorkerPools500JSONResponse{InternalErrorJSONResponse: internalError()}, nil
	}
	out := gen.AteWorkerPoolList{Items: make([]gen.AteWorkerPool, 0, len(pools))}
	for _, p := range pools {
		item := gen.AteWorkerPool{Name: p.Name, Namespace: p.Namespace, Replicas: p.Replicas,
			Workers: make([]gen.AteWorker, 0, len(p.Workers))}
		for _, w := range p.Workers {
			item.Workers = append(item.Workers, gen.AteWorker{
				Name: w.Name, State: w.State, Pod: w.Pod, Node: w.Node, CreatedAt: w.CreatedAt,
				Capacity:  toGenAteWorkerResources(w.Capacity),
				Allocated: toGenAteWorkerResources(w.Allocated),
			})
		}
		out.Items = append(out.Items, item)
	}
	return gen.ListProjectReleaseBindingAteWorkerPools200JSONResponse(out), nil
}

func toGenAteWorkerResources(r models.AteWorkerResources) gen.AteWorkerResources {
	return gen.AteWorkerResources{Actors: r.Actors, CpuMillicores: r.CPUMillicores, MemoryBytes: r.MemoryBytes}
}
