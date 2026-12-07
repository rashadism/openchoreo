// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/openchoreo/openchoreo/internal/openchoreo-api/api/gen"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/config"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/models"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/services"
	handlerservices "github.com/openchoreo/openchoreo/internal/openchoreo-api/services/handlerservices"
	k8sresourcessvc "github.com/openchoreo/openchoreo/internal/openchoreo-api/services/k8sresources"
	k8sresourcesmocks "github.com/openchoreo/openchoreo/internal/openchoreo-api/services/k8sresources/mocks"
)

func ateHandler(t *testing.T, enabled bool) (*Handler, *k8sresourcesmocks.MockService) {
	t.Helper()
	svc := k8sresourcesmocks.NewMockService(t)
	cfg := &config.Config{AgentSubstrate: config.AgentSubstrateConfig{Enabled: enabled}}
	return &Handler{
		services: &handlerservices.Services{K8sResourcesService: svc},
		logger:   slog.Default(),
		Config:   cfg,
	}, svc
}

func TestAteSessionsAreOffByDefault(t *testing.T) {
	assert.False(t, config.AgentSubstrateDefaults().Enabled)

	h, _ := ateHandler(t, false)
	id := uuid.New()
	ctx := context.Background()

	list, err := h.ListReleaseBindingAteSessions(ctx, gen.ListReleaseBindingAteSessionsRequestObject{})
	require.NoError(t, err)
	assert.IsType(t, gen.ListReleaseBindingAteSessions501JSONResponse{}, list)
	template, _ := h.GetReleaseBindingAteTemplate(ctx, gen.GetReleaseBindingAteTemplateRequestObject{})
	assert.IsType(t, gen.GetReleaseBindingAteTemplate501JSONResponse{}, template)
	get, _ := h.GetReleaseBindingAteSession(ctx, gen.GetReleaseBindingAteSessionRequestObject{SessionId: id})
	assert.IsType(t, gen.GetReleaseBindingAteSession501JSONResponse{}, get)
	suspend, _ := h.SuspendReleaseBindingAteSession(ctx, gen.SuspendReleaseBindingAteSessionRequestObject{SessionId: id})
	assert.IsType(t, gen.SuspendReleaseBindingAteSession501JSONResponse{}, suspend)
	wake, _ := h.WakeReleaseBindingAteSession(ctx, gen.WakeReleaseBindingAteSessionRequestObject{SessionId: id})
	assert.IsType(t, gen.WakeReleaseBindingAteSession501JSONResponse{}, wake)
	del, _ := h.DeleteReleaseBindingAteSession(ctx, gen.DeleteReleaseBindingAteSessionRequestObject{SessionId: id})
	assert.IsType(t, gen.DeleteReleaseBindingAteSession501JSONResponse{}, del)
}

func TestAteSessionHandlers(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	t.Run("list", func(t *testing.T) {
		h, svc := ateHandler(t, true)
		svc.On("ListAteSessions", mock.Anything, "ns-1", "rb-1", 20, "abc").Return(&models.AteSessionList{
			Items:      []models.AteSession{{ID: id.String(), State: "Ready", ActorState: "Running", Revision: "r-1", CreatedAt: now, LastActivity: now}},
			NextCursor: "next",
		}, nil)
		limit, cursor := 20, "abc"
		resp, err := h.ListReleaseBindingAteSessions(ctx, gen.ListReleaseBindingAteSessionsRequestObject{
			NamespaceName: "ns-1", ReleaseBindingName: "rb-1",
			Params: gen.ListReleaseBindingAteSessionsParams{Limit: &limit, Cursor: &cursor},
		})
		require.NoError(t, err)
		list, ok := resp.(gen.ListReleaseBindingAteSessions200JSONResponse)
		require.True(t, ok)
		require.Len(t, list.Items, 1)
		assert.Equal(t, id.String(), list.Items[0].Id)
		assert.Equal(t, "Running", *list.Items[0].ActorState)
		assert.Nil(t, list.Items[0].Message)
		assert.Equal(t, "next", *list.Pagination.NextCursor)
	})

	t.Run("template", func(t *testing.T) {
		h, svc := ateHandler(t, true)
		svc.On("GetAteTemplate", mock.Anything, "ns-1", "rb-1").Return(&models.AteTemplateStatus{
			Name: "agent-dev-1234", Namespace: "dp-ns", ReadyRevision: "r-2",
			Revisions: []models.AteTemplateRevision{
				{Revision: "r-2", State: "Ready", CreatedAt: now, SleepTrigger: "Idle", IdleAfterSeconds: 600,
					Sessions: models.AteSessionCounts{Total: 3, Awake: 1, Suspended: 2}},
				{Revision: "r-1", State: "Failed", Message: "the image could not be pulled", CreatedAt: now, SleepTrigger: "Never"},
			},
		}, nil)
		resp, err := h.GetReleaseBindingAteTemplate(ctx, gen.GetReleaseBindingAteTemplateRequestObject{
			NamespaceName: "ns-1", ReleaseBindingName: "rb-1"})
		require.NoError(t, err)
		status, ok := resp.(gen.GetReleaseBindingAteTemplate200JSONResponse)
		require.True(t, ok)
		assert.Equal(t, "r-2", *status.ReadyRevision)
		require.Len(t, status.Revisions, 2)
		assert.Equal(t, 600, *status.Revisions[0].IdleAfterSeconds)
		assert.Equal(t, 2, status.Revisions[0].Sessions.Suspended)
		assert.Nil(t, status.Revisions[0].Message)
		assert.Equal(t, "the image could not be pulled", *status.Revisions[1].Message)
		assert.Nil(t, status.Revisions[1].IdleAfterSeconds)
	})

	t.Run("a template that is not rendered yet answers 409", func(t *testing.T) {
		h, svc := ateHandler(t, true)
		svc.On("GetAteTemplate", mock.Anything, "ns-1", "rb-1").Return(nil, k8sresourcessvc.ErrAteTemplateNotFound)
		resp, err := h.GetReleaseBindingAteTemplate(ctx, gen.GetReleaseBindingAteTemplateRequestObject{
			NamespaceName: "ns-1", ReleaseBindingName: "rb-1"})
		require.NoError(t, err)
		assert.IsType(t, gen.GetReleaseBindingAteTemplate409JSONResponse{}, resp)
	})

	t.Run("a page size out of range never reaches the data plane", func(t *testing.T) {
		h, _ := ateHandler(t, true)
		for _, limit := range []int{0, -1, 101} {
			resp, err := h.ListReleaseBindingAteSessions(ctx, gen.ListReleaseBindingAteSessionsRequestObject{
				NamespaceName: "ns-1", ReleaseBindingName: "rb-1",
				Params: gen.ListReleaseBindingAteSessionsParams{Limit: &limit},
			})
			require.NoError(t, err)
			assert.IsType(t, gen.ListReleaseBindingAteSessions400JSONResponse{}, resp)
		}
	})

	failures := []struct {
		name string
		err  error
		want any
	}{
		{"forbidden", services.ErrForbidden, gen.SuspendReleaseBindingAteSession403JSONResponse{}},
		{"another workload type", k8sresourcessvc.ErrNotAteWorkload, gen.SuspendReleaseBindingAteSession400JSONResponse{}},
		{"no such session", k8sresourcessvc.ErrAteSessionNotFound, gen.SuspendReleaseBindingAteSession404JSONResponse{}},
		{"no such binding", k8sresourcessvc.ErrReleaseBindingNotFound, gen.SuspendReleaseBindingAteSession404JSONResponse{}},
		{"busy", &k8sresourcessvc.AteSessionConflictError{Message: "busy"}, gen.SuspendReleaseBindingAteSession409JSONResponse{}},
		{"nothing rendered yet", k8sresourcessvc.ErrAteTemplateNotFound, gen.SuspendReleaseBindingAteSession409JSONResponse{}},
		{"a release that names another AteTemplate", k8sresourcessvc.ErrAteTemplateAmbiguous, gen.SuspendReleaseBindingAteSession409JSONResponse{}},
		{"no answer in time", k8sresourcessvc.ErrAteTimeout, gen.SuspendReleaseBindingAteSession504JSONResponse{}},
		{"a busy data plane", &k8sresourcessvc.AteBusyError{RetryAfter: 2}, gen.SuspendReleaseBindingAteSession429JSONResponse{}},
		{"not installed in the data plane", k8sresourcessvc.ErrAteNotInstalled, gen.SuspendReleaseBindingAteSession501JSONResponse{}},
		{"anything else", assert.AnError, gen.SuspendReleaseBindingAteSession500JSONResponse{}},
	}
	for _, tt := range failures {
		t.Run("suspend: "+tt.name, func(t *testing.T) {
			h, svc := ateHandler(t, true)
			svc.On("SuspendAteSession", mock.Anything, "ns-1", "rb-1", id.String()).Return(nil, tt.err)
			resp, err := h.SuspendReleaseBindingAteSession(ctx, gen.SuspendReleaseBindingAteSessionRequestObject{
				NamespaceName: "ns-1", ReleaseBindingName: "rb-1", SessionId: id})
			require.NoError(t, err)
			assert.IsType(t, tt.want, resp)
		})
	}

	t.Run("delete", func(t *testing.T) {
		h, svc := ateHandler(t, true)
		svc.On("DeleteAteSession", mock.Anything, "ns-1", "rb-1", id.String()).Return(nil)
		resp, err := h.DeleteReleaseBindingAteSession(ctx, gen.DeleteReleaseBindingAteSessionRequestObject{
			NamespaceName: "ns-1", ReleaseBindingName: "rb-1", SessionId: id})
		require.NoError(t, err)
		assert.IsType(t, gen.DeleteReleaseBindingAteSession204Response{}, resp)
	})
}
