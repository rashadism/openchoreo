// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package k8sresources

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openchoreov1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	dpkubernetes "github.com/openchoreo/openchoreo/internal/dataplane/kubernetes"
	"github.com/openchoreo/openchoreo/internal/openchoreo-api/models"
)

const (
	ateSessionID    = "b4c7157d-edb4-4b88-aa74-90dcbaf4846b"
	ateComponentUID = "comp-1-uid"
	ateSessionJSON  = `{"id":"` + ateSessionID + `","state":"Ready","revision":"r-1","actor":"Suspended",` +
		`"createdAt":"2026-12-03T10:00:00Z","lastActivity":"2026-12-03T10:05:00Z"}`
)

var (
	ateNamespace   = dpkubernetes.DataPlaneNamespace(testNamespace, "proj-1", "dev")
	ateSessionsURL = "/api/proxy/dataplane/default-id/" + testNamespace + "/default/ate/v1alpha1/namespaces/" + ateNamespace +
		"/atetemplates/agent-dev-1234/sessions"
)

func ateFixtures(workloadType string) []client.Object {
	rb := testReleaseBinding()
	rb.Spec.ReleaseName = "comp-1-release"
	release := &openchoreov1alpha1.ComponentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "comp-1-release", Namespace: testNamespace},
		Spec: openchoreov1alpha1.ComponentReleaseSpec{
			ComponentType: openchoreov1alpha1.ComponentReleaseComponentType{
				Spec: openchoreov1alpha1.ComponentTypeSpec{WorkloadType: workloadType},
			},
		},
	}
	rr := testRenderedRelease(rb, planeTypeDataPlane, []openchoreov1alpha1.RenderedManifestStatus{
		{ID: "service", Version: "v1", Kind: "Service", Name: "agent", Namespace: ateNamespace},
		{ID: "ate", Group: ateAPIGroup, Version: "v1alpha1", Kind: ateTemplateKind, Name: "agent-dev-1234", Namespace: ateNamespace},
	})
	component := &openchoreov1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "comp-1", Namespace: testNamespace, UID: ateComponentUID},
	}
	return []client.Object{rb, release, rr, testEnvironment(), testDataPlane("default"), component}
}

func ateService(t *testing.T, workloadType string, handler http.HandlerFunc) Service {
	t.Helper()
	return newTestService(newFakeClient(ateFixtures(workloadType)...), testGatewayServer(t, handler))
}

func TestAteSessions(t *testing.T) {
	ctx := context.Background()

	t.Run("list goes to the AteTemplate rendered for the binding", func(t *testing.T) {
		var got *http.Request
		svc := ateService(t, "ate", func(w http.ResponseWriter, r *http.Request) {
			got = r
			_, _ = w.Write([]byte(`{"items":[` + ateSessionJSON + `],"nextCursor":"` + ateSessionID + `"}`))
		})
		list, err := svc.ListAteSessions(ctx, testNamespace, "rb-1", 10, "")
		require.NoError(t, err)
		assert.Equal(t, http.MethodGet, got.Method)
		assert.Equal(t, ateSessionsURL, got.URL.Path)
		assert.Equal(t, "component="+ateComponentUID+"&limit=10", got.URL.RawQuery)
		require.Len(t, list.Items, 1)
		assert.Equal(t, ateSessionID, list.Items[0].ID)
		assert.Equal(t, "Suspended", list.Items[0].ActorState)
		assert.Equal(t, "r-1", list.Items[0].Revision)
		assert.Equal(t, ateSessionID, list.NextCursor)
	})

	t.Run("the template's state comes from the AteTemplate rendered for the binding", func(t *testing.T) {
		var got *http.Request
		svc := ateService(t, "ate", func(w http.ResponseWriter, r *http.Request) {
			got = r
			_, _ = w.Write([]byte(`{"name":"agent-dev-1234","namespace":"` + ateNamespace + `","readyRevision":"r-2",` +
				`"revisions":[{"revision":"r-2","state":"Ready","createdAt":"2026-12-03T10:00:00Z","sleepTrigger":"Idle",` +
				`"idleAfterSeconds":600,"sessions":{"total":3,"awake":1,"suspended":2,"failed":0}}]}`))
		})
		status, err := svc.GetAteTemplate(ctx, testNamespace, "rb-1")
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSuffix(ateSessionsURL, "/sessions"), got.URL.Path)
		assert.Equal(t, "component="+ateComponentUID, got.URL.RawQuery)
		assert.Equal(t, "r-2", status.ReadyRevision)
		require.Len(t, status.Revisions, 1)
		assert.Equal(t, models.AteSessionCounts{Total: 3, Awake: 1, Suspended: 2}, status.Revisions[0].Sessions)
		assert.Equal(t, 600, status.Revisions[0].IdleAfterSeconds)
	})

	t.Run("suspend, wake and delete use their own paths", func(t *testing.T) {
		var calls []string
		svc := ateService(t, "ate", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, ateComponentUID, r.URL.Query().Get("component"))
			calls = append(calls, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte(ateSessionJSON))
		})
		session, err := svc.SuspendAteSession(ctx, testNamespace, "rb-1", ateSessionID)
		require.NoError(t, err)
		assert.Equal(t, "Ready", session.State)
		_, err = svc.WakeAteSession(ctx, testNamespace, "rb-1", ateSessionID)
		require.NoError(t, err)
		_, err = svc.GetAteSession(ctx, testNamespace, "rb-1", ateSessionID)
		require.NoError(t, err)
		require.NoError(t, svc.DeleteAteSession(ctx, testNamespace, "rb-1", ateSessionID))
		base := ateSessionsURL + "/" + ateSessionID
		assert.Equal(t, []string{"POST " + base + "/suspend", "POST " + base + "/wake", "GET " + base, "DELETE " + base}, calls)
	})

	t.Run("a component of another workload type never reaches the data plane", func(t *testing.T) {
		svc := ateService(t, "deployment", func(http.ResponseWriter, *http.Request) {
			t.Error("the data plane was called")
		})
		_, err := svc.ListAteSessions(ctx, testNamespace, "rb-1", 0, "")
		assert.ErrorIs(t, err, ErrNotAteWorkload)
	})

	t.Run("the gateway's answers are told apart", func(t *testing.T) {
		tests := []struct {
			name   string
			status int
			body   string
			check  func(*testing.T, error)
		}{
			{"unknown session", http.StatusNotFound, `{"error":{"code":"SESSION_NOT_FOUND","message":"x"}}`,
				func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrAteSessionNotFound) }},
			{"unknown agent", http.StatusNotFound, `{"error":{"code":"AGENT_NOT_FOUND","message":"x"}}`,
				func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrAteTemplateNotFound) }},
			{"busy session", http.StatusConflict, `{"error":{"code":"SESSION_BUSY","message":"Another operation is in progress."}}`,
				func(t *testing.T, err error) {
					var conflict *AteSessionConflictError
					require.ErrorAs(t, err, &conflict)
					assert.Equal(t, "Another operation is in progress.", conflict.Message)
				}},
			{"too many calls", http.StatusTooManyRequests, `{"error":{"code":"TOO_MANY_REQUESTS","message":"x"}}`,
				func(t *testing.T, err error) {
					var busy *AteBusyError
					require.ErrorAs(t, err, &busy)
					assert.Equal(t, 2, busy.RetryAfter)
				}},
			{"no worker has room", http.StatusServiceUnavailable, `{"error":{"code":"UNAVAILABLE","message":"No worker has room."}}`,
				func(t *testing.T, err error) {
					var busy *AteBusyError
					require.ErrorAs(t, err, &busy)
					assert.Equal(t, "No worker has room.", busy.Message)
					assert.Equal(t, 2, busy.RetryAfter)
				}},
			{"a data plane that is not connected", http.StatusBadGateway, "proxy request failed: no agents found for plane\n",
				func(t *testing.T, err error) {
					var busy *AteBusyError
					require.ErrorAs(t, err, &busy)
					assert.Contains(t, busy.Message, "not connected")
				}},
			{"a sandbox that cannot be woken", http.StatusConflict, `{"error":{"code":"SESSION_FAILED","message":"It crashed."}}`,
				func(t *testing.T, err error) {
					var conflict *AteSessionConflictError
					require.ErrorAs(t, err, &conflict)
					assert.Equal(t, "It crashed.", conflict.Message)
				}},
			{"a tunnel that timed out", http.StatusGatewayTimeout, ``,
				func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrAteTimeout) }},
			{"a data plane without the chart", http.StatusNotFound, ``,
				func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrAteNotInstalled) }},
			{"a 404 that is not the gateway's", http.StatusNotFound, "404 page not found\n",
				func(t *testing.T, err error) { assert.ErrorContains(t, err, "404") }},
			{"a refused cluster agent", http.StatusUnauthorized, `{"error":{"code":"UNAUTHORIZED","message":"x"}}`,
				func(t *testing.T, err error) { assert.ErrorContains(t, err, "401") }},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				svc := ateService(t, "ate", func(w http.ResponseWriter, _ *http.Request) {
					if tt.status == http.StatusTooManyRequests || tt.name == "no worker has room" {
						w.Header().Set("Retry-After", "2")
					}
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				})
				_, err := svc.SuspendAteSession(ctx, testNamespace, "rb-1", ateSessionID)
				require.Error(t, err)
				tt.check(t, err)
			})
		}
	})

	t.Run("no AteTemplate rendered yet", func(t *testing.T) {
		objects := ateFixtures("ate")
		rr := objects[2].(*openchoreov1alpha1.RenderedRelease)
		rr.Status.Resources = rr.Status.Resources[:1]
		svc := newTestService(newFakeClient(objects...), testGatewayServer(t, func(http.ResponseWriter, *http.Request) {}))
		_, err := svc.ListAteSessions(ctx, testNamespace, "rb-1", 0, "")
		assert.ErrorIs(t, err, ErrAteTemplateNotFound)
	})

	// A release's author chooses what it renders, so its name and namespace do not say whose sessions these are.
	t.Run("an AteTemplate outside the binding's own namespace is refused", func(t *testing.T) {
		objects := ateFixtures("ate")
		rr := objects[2].(*openchoreov1alpha1.RenderedRelease)
		rr.Status.Resources[1].Namespace = dpkubernetes.DataPlaneNamespace(testNamespace, "another-project", "dev")
		svc := newTestService(newFakeClient(objects...), testGatewayServer(t, func(http.ResponseWriter, *http.Request) {
			t.Error("the data plane was called")
		}))
		require.ErrorIs(t, svc.DeleteAteSession(ctx, testNamespace, "rb-1", ateSessionID), ErrAteTemplateAmbiguous)
	})

	t.Run("more than one AteTemplate is refused", func(t *testing.T) {
		objects := ateFixtures("ate")
		rr := objects[2].(*openchoreov1alpha1.RenderedRelease)
		second := rr.Status.Resources[1]
		second.ID, second.Name = "ate-2", "another-agent-dev-5678"
		rr.Status.Resources = append(rr.Status.Resources, second)
		svc := newTestService(newFakeClient(objects...), testGatewayServer(t, func(http.ResponseWriter, *http.Request) {
			t.Error("the data plane was called")
		}))
		_, err := svc.ListAteSessions(ctx, testNamespace, "rb-1", 0, "")
		assert.ErrorIs(t, err, ErrAteTemplateAmbiguous)
	})

	t.Run("the project's ProjectReleaseBinding names the namespace", func(t *testing.T) {
		objects := ateFixtures("ate")
		rr := objects[2].(*openchoreov1alpha1.RenderedRelease)
		rr.Status.Resources[1].Namespace = "project-namespace"
		prb := &openchoreov1alpha1.ProjectReleaseBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-1-dev", Namespace: testNamespace},
			Spec: openchoreov1alpha1.ProjectReleaseBindingSpec{
				Owner: openchoreov1alpha1.ProjectReleaseBindingOwner{ProjectName: "proj-1"}, Environment: "dev",
			},
			Status: openchoreov1alpha1.ProjectReleaseBindingStatus{Namespace: "project-namespace"},
		}
		var path string
		svc := newTestService(newFakeClient(append(objects, prb)...), testGatewayServer(t, func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_, _ = w.Write([]byte(`{"items":[]}`))
		}))
		_, err := svc.ListAteSessions(ctx, testNamespace, "rb-1", 0, "")
		require.NoError(t, err)
		assert.Contains(t, path, "/namespaces/project-namespace/atetemplates/agent-dev-1234/")
	})
}
