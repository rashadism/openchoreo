// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package k8sresources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/models"
)

const (
	workerPoolKind  = "WorkerPool"
	workerPoolGroup = "ate.dev"
)

// ListAteWorkerPools returns the worker pools a project release binding rendered, with the workers of each.
func (s *k8sResourcesService) ListAteWorkerPools(ctx context.Context, namespaceName, projectReleaseBindingName string) ([]models.AteWorkerPool, error) {
	if s.gatewayClient == nil {
		return nil, fmt.Errorf("gateway client is not configured")
	}
	var prb openchoreov1alpha1.ProjectReleaseBinding
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: projectReleaseBindingName}, &prb); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, ErrProjectReleaseBindingNotFound
		}
		return nil, fmt.Errorf("failed to get project release binding: %w", err)
	}
	releaseContexts, dropped, err := s.resolveOwnedReleaseContexts(ctx, namespaceName, &prb, prb.Spec.Environment)
	if err != nil {
		return nil, err
	}
	if len(dropped) > 0 {
		return nil, fmt.Errorf("the data plane of %d rendered release(s) could not be resolved", len(dropped))
	}

	pools := []models.AteWorkerPool{}
	for i := range releaseContexts {
		rc := &releaseContexts[i]
		if rc.plane.planeType != planeTypeDataPlane {
			continue
		}
		for j := range rc.release.Status.Resources {
			rs := &rc.release.Status.Resources[j]
			if rs.Kind != workerPoolKind || rs.Group != workerPoolGroup {
				continue
			}
			var workers struct {
				Items []models.AteWorker `json:"items"`
			}
			path := strings.Join([]string{"v1alpha1", "namespaces", url.PathEscape(rs.Namespace),
				"workerpools", url.PathEscape(rs.Name), "workers"}, "/")
			if err := s.callAteGateway(ctx, &ateTarget{plane: rc.plane}, http.MethodGet, path, "", &workers); err != nil {
				return nil, err
			}
			if workers.Items == nil {
				workers.Items = []models.AteWorker{}
			}
			pools = append(pools, models.AteWorkerPool{
				Name: rs.Name, Namespace: rs.Namespace,
				Replicas: renderedReplicas(rc.release, rs.ID), Workers: workers.Items,
			})
		}
	}
	return pools, nil
}

// renderedReplicas reads spec.replicas from the manifest the release rendered under id.
func renderedReplicas(release *openchoreov1alpha1.RenderedRelease, id string) int {
	for i := range release.Spec.Resources {
		manifest := &release.Spec.Resources[i]
		if manifest.ID != id || manifest.Object == nil {
			continue
		}
		var object struct {
			Spec struct {
				Replicas int `json:"replicas"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(manifest.Object.Raw, &object); err != nil {
			return 0
		}
		return object.Spec.Replicas
	}
	return 0
}
