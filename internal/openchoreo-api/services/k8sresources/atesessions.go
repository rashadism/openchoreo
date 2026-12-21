// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package k8sresources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	apigen "github.com/openchoreo/openchoreo/internal/ateor/api/gen"
	"github.com/openchoreo/openchoreo/internal/controller/projectreleasebinding"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/models"
)

const (
	workloadTypeAte = "ate"
	ateTemplateKind = "AteTemplate"
	ateAPIGroup     = "ate.openchoreo.dev"
	// ateGatewayTarget is the cluster agent's route to ateor-gateway.
	ateGatewayTarget = "ate"
)

// ateCallTimeout sits just under what the cluster gateway's tunnel and the cluster agent allow.
const ateCallTimeout = 24 * time.Second

// ateTarget is the AteTemplate rendered for a release binding, in its environment's data plane.
type ateTarget struct {
	plane     planeInfo
	namespace string
	name      string
	// The data plane refuses the call unless the AteTemplate is this component's.
	componentUID string
	project      string
}

func (t *ateTarget) query(values url.Values) string {
	if values == nil {
		values = url.Values{}
	}
	values.Set("component", t.componentUID)
	return values.Encode()
}

func (t *ateTarget) path(elem ...string) string {
	return t.templatePath(append([]string{"sessions"}, elem...)...)
}

func (t *ateTarget) templatePath(elem ...string) string {
	parts := append([]string{"v1alpha1", "namespaces", t.namespace, "atetemplates", t.name}, elem...)
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// GetAteTemplate returns the revisions and session counts of a release binding's component.
func (s *k8sResourcesService) GetAteTemplate(ctx context.Context, namespaceName, releaseBindingName string) (*models.AteTemplateStatus, error) {
	target, err := s.resolveAteTarget(ctx, namespaceName, releaseBindingName)
	if err != nil {
		return nil, err
	}
	var out models.AteTemplateStatus
	if err := s.callAteGateway(ctx, target, http.MethodGet, target.templatePath(), target.query(nil), &out); err != nil {
		return nil, err
	}
	if out.Revisions == nil {
		out.Revisions = []models.AteTemplateRevision{}
	}
	return &out, nil
}

// ListAteSessions returns one page of the sessions of a release binding's component.
func (s *k8sResourcesService) ListAteSessions(ctx context.Context, namespaceName, releaseBindingName string,
	limit int, cursor string) (*models.AteSessionList, error) {
	target, err := s.resolveAteTarget(ctx, namespaceName, releaseBindingName)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	var list gatewaySessionList
	if err := s.callAteGateway(ctx, target, http.MethodGet, target.path(), target.query(query), &list); err != nil {
		return nil, err
	}
	out := &models.AteSessionList{Items: make([]models.AteSession, 0, len(list.Items)), NextCursor: list.NextCursor}
	for i := range list.Items {
		out.Items = append(out.Items, ateSessionModel(&list.Items[i]))
	}
	if err := s.nameCreators(ctx, namespaceName, target.project, out.Items); err != nil {
		return nil, err
	}
	return out, nil
}

// nameCreators adds the name of each creator that is a component of the sessions' own project.
func (s *k8sResourcesService) nameCreators(ctx context.Context, namespaceName, project string, sessions []models.AteSession) error {
	wanted := false
	for i := range sessions {
		if c := sessions[i].Creator; c != nil && c.Kind == string(apigen.SessionCreatorKindComponent) {
			wanted = true
			break
		}
	}
	if !wanted {
		return nil
	}
	var components openchoreov1alpha1.ComponentList
	if err := s.k8sClient.List(ctx, &components, client.InNamespace(namespaceName)); err != nil {
		return fmt.Errorf("failed to list components: %w", err)
	}
	names := make(map[string]string, len(components.Items))
	for i := range components.Items {
		if c := &components.Items[i]; c.Spec.Owner.ProjectName == project {
			names[string(c.UID)] = c.Name
		}
	}
	for i := range sessions {
		if c := sessions[i].Creator; c != nil && c.Kind == string(apigen.SessionCreatorKindComponent) {
			c.Name = names[c.ID]
		}
	}
	return nil
}

// GetAteSession returns one session.
func (s *k8sResourcesService) GetAteSession(ctx context.Context, namespaceName, releaseBindingName,
	sessionID string) (*models.AteSession, error) {
	return s.ateSessionCall(ctx, namespaceName, releaseBindingName, http.MethodGet, sessionID)
}

// SuspendAteSession saves a session's state and frees its sandbox.
func (s *k8sResourcesService) SuspendAteSession(ctx context.Context, namespaceName, releaseBindingName,
	sessionID string) (*models.AteSession, error) {
	return s.ateSessionCall(ctx, namespaceName, releaseBindingName, http.MethodPost, sessionID, "suspend")
}

// WakeAteSession restores a suspended session's sandbox.
func (s *k8sResourcesService) WakeAteSession(ctx context.Context, namespaceName, releaseBindingName,
	sessionID string) (*models.AteSession, error) {
	return s.ateSessionCall(ctx, namespaceName, releaseBindingName, http.MethodPost, sessionID, "wake")
}

// DeleteAteSession deletes a session and the state saved for it.
func (s *k8sResourcesService) DeleteAteSession(ctx context.Context, namespaceName, releaseBindingName,
	sessionID string) error {
	target, err := s.resolveAteTarget(ctx, namespaceName, releaseBindingName)
	if err != nil {
		return err
	}
	return s.callAteGateway(ctx, target, http.MethodDelete, target.path(sessionID), target.query(nil), nil)
}

func (s *k8sResourcesService) ateSessionCall(ctx context.Context, namespaceName, releaseBindingName, method,
	sessionID string, action ...string) (*models.AteSession, error) {
	target, err := s.resolveAteTarget(ctx, namespaceName, releaseBindingName)
	if err != nil {
		return nil, err
	}
	var session apigen.Session
	path := target.path(append([]string{sessionID}, action...)...)
	if err := s.callAteGateway(ctx, target, method, path, target.query(nil), &session); err != nil {
		return nil, err
	}
	out := []models.AteSession{ateSessionModel(&session)}
	if err := s.nameCreators(ctx, namespaceName, target.project, out); err != nil {
		return nil, err
	}
	return &out[0], nil
}

// The workload type comes from the frozen ComponentRelease, so other types never reach the data plane.
func (s *k8sResourcesService) resolveAteTarget(ctx context.Context, namespaceName, releaseBindingName string) (*ateTarget, error) {
	if s.gatewayClient == nil {
		return nil, fmt.Errorf("gateway client is not configured")
	}
	var rb openchoreov1alpha1.ReleaseBinding
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: releaseBindingName}, &rb); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, ErrReleaseBindingNotFound
		}
		return nil, fmt.Errorf("failed to get release binding: %w", err)
	}
	if rb.Spec.ReleaseName == "" {
		return nil, ErrComponentReleaseNotFound
	}
	var release openchoreov1alpha1.ComponentRelease
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: rb.Spec.ReleaseName}, &release); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, ErrComponentReleaseNotFound
		}
		return nil, fmt.Errorf("failed to get component release: %w", err)
	}
	if !strings.EqualFold(release.Spec.ComponentType.Spec.WorkloadType, workloadTypeAte) {
		return nil, ErrNotAteWorkload
	}

	var component openchoreov1alpha1.Component
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: rb.Spec.Owner.ComponentName}, &component); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, ErrAteTemplateNotFound
		}
		return nil, fmt.Errorf("failed to get component: %w", err)
	}

	// A release's author chooses what it renders, so the target must lie in the binding's own namespace.
	expected, err := s.bindingNamespace(ctx, namespaceName, &rb)
	if err != nil {
		return nil, err
	}
	releaseContexts, dropped, err := s.resolveReleaseContexts(ctx, namespaceName, releaseBindingName)
	if err != nil {
		return nil, err
	}
	if len(dropped) > 0 {
		return nil, fmt.Errorf("the data plane of %d rendered release(s) could not be resolved", len(dropped))
	}
	var target *ateTarget
	for i := range releaseContexts {
		rc := &releaseContexts[i]
		if rc.plane.planeType != planeTypeDataPlane {
			continue
		}
		for j := range rc.release.Status.Resources {
			rs := &rc.release.Status.Resources[j]
			if rs.Kind != ateTemplateKind || rs.Group != ateAPIGroup {
				continue
			}
			if rs.Namespace != expected || target != nil {
				return nil, ErrAteTemplateAmbiguous
			}
			target = &ateTarget{plane: rc.plane, namespace: rs.Namespace, name: rs.Name,
				componentUID: string(component.UID), project: rb.Spec.Owner.ProjectName}
		}
	}
	if target == nil {
		return nil, ErrAteTemplateNotFound
	}
	return target, nil
}

func (s *k8sResourcesService) bindingNamespace(ctx context.Context, namespaceName string, rb *openchoreov1alpha1.ReleaseBinding) (string, error) {
	lookup := projectreleasebinding.ManagedNamespace
	if rb.Spec.IsObserve() {
		lookup = projectreleasebinding.ObservedNamespace
	}
	namespace, _, _, err := lookup(ctx, s.k8sClient, namespaceName, rb.Spec.Owner.ProjectName, rb.Spec.Environment)
	if err != nil {
		return "", fmt.Errorf("failed to resolve the data plane namespace: %w", err)
	}
	if namespace == "" {
		return "", ErrAteTemplateNotFound
	}
	return namespace, nil
}

func ateSessionModel(g *apigen.Session) models.AteSession {
	out := models.AteSession{ID: g.Id.String(), State: string(g.State), Revision: g.Revision,
		CreatedAt: g.CreatedAt, LastActivity: g.LastActivity}
	if g.Actor != nil {
		out.ActorState = *g.Actor
	}
	if g.Message != nil {
		out.Message = *g.Message
	}
	if g.Creator != nil {
		out.Creator = &models.AteSessionCreator{Kind: string(g.Creator.Kind), ID: g.Creator.Id}
	}
	return out
}

type gatewaySessionList struct {
	Items      []apigen.Session `json:"items"`
	NextCursor string           `json:"nextCursor"`
}

func (s *k8sResourcesService) callAteGateway(ctx context.Context, target *ateTarget, method, path, rawQuery string, out any) error {
	pi := target.plane
	ctx, cancel := context.WithTimeout(ctx, ateCallTimeout)
	defer cancel()
	resp, err := s.gatewayClient.ProxyRequest(ctx, method, pi.planeType, pi.planeID, pi.crNamespace, pi.crName,
		ateGatewayTarget, path, rawQuery)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrAteTimeout
		}
		return fmt.Errorf("proxy request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		if out == nil || len(body) == 0 {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("failed to unmarshal response: %w", err)
		}
		return nil
	}

	var failure apigen.Error
	_ = json.Unmarshal(body, &failure)
	switch failure.Error.Code {
	case apigen.ErrorCodeSessionNotFound:
		return ErrAteSessionNotFound
	case apigen.ErrorCodeAgentNotFound:
		return ErrAteTemplateNotFound
	case apigen.ErrorCodeSessionBusy, apigen.ErrorCodeSessionNotReady, apigen.ErrorCodeSessionFailed:
		return &AteSessionConflictError{Message: failure.Error.Message}
	case apigen.ErrorCodeInvalidRequest:
		return ErrAteInvalidQuery
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		wait, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		if err != nil || wait < 1 {
			wait = 1
		}
		busy := &AteBusyError{RetryAfter: wait}
		if resp.StatusCode == http.StatusServiceUnavailable {
			// A 503 without a message is the cluster gateway having no agent for the plane.
			busy.Message = failure.Error.Message
			if busy.Message == "" {
				busy.Message = "The environment's data plane is not connected. Try again shortly"
			}
		}
		return busy
	case http.StatusBadGateway:
		// ateor-gateway's own 502 carries a code, so this one is the cluster gateway failing to reach an agent.
		return &AteBusyError{RetryAfter: 1, Message: "The environment's data plane is not connected. Try again shortly"}
	case http.StatusGatewayTimeout:
		return ErrAteTimeout
	}
	// A bare 404 is the cluster agent having no route to ateor-gateway.
	if resp.StatusCode == http.StatusNotFound && len(strings.TrimSpace(string(body))) == 0 {
		return ErrAteNotInstalled
	}
	return fmt.Errorf("ateor-gateway answered %d", resp.StatusCode)
}
