// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	apigen "github.com/openchoreo/openchoreo/internal/ateor/api/gen"
)

const (
	agentUser = "system:serviceaccount:openchoreo-data-plane:cluster-agent-dataplane"
	agentPeer = "10.0.0.7" // cluster-agent-1 in the harness
	adminBase = "/v1alpha1/namespaces/" + projectNS + "/atetemplates/notes/sessions"
	notesQ    = "?component=component-notes"
)

// adminHarness has a fake API server that knows a few tokens and counts its reviews.
func adminHarness(t *testing.T) (*harness, http.Handler, *int) {
	t.Helper()
	h := newHarness(t)
	reviews := 0
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		reviews++
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		agent := func(pod string, audiences []string) authenticationv1.TokenReviewStatus {
			return authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: audiences,
				User: authenticationv1.UserInfo{Username: agentUser,
					Extra: map[string]authenticationv1.ExtraValue{podNameExtra: {pod}}}}
		}
		switch review.Spec.Token {
		case "agent-token":
			review.Status = agent("cluster-agent-1", review.Spec.Audiences)
		case "agent-token-of-the-other-pod":
			review.Status = agent("cluster-agent-2", review.Spec.Audiences)
		case "agent-token-for-the-api-server":
			review.Status = agent("cluster-agent-1", []string{"https://kubernetes.default.svc"})
		case "agent-token-not-bound-to-a-pod":
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: review.Spec.Audiences,
				User: authenticationv1.UserInfo{Username: agentUser}}
		case "revoked-agent-token":
			review.Status = agent("cluster-agent-1", review.Spec.Audiences)
			review.Status.Authenticated = false
		case "other-pod-token":
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: review.Spec.Audiences,
				User: authenticationv1.UserInfo{Username: "system:serviceaccount:" + projectNS + ":web"}}
		case "api-server-is-down":
			return true, nil, errors.New("connection refused")
		}
		return true, review, nil
	})
	auth, err := NewAdminAuth(client.AuthenticationV1().TokenReviews(), h.pods, "ateor-gateway", agentUser,
		slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return h, h.gw.AdminHandler(auth), &reviews
}

func adminFrom(handler http.Handler, peer, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = peer + ":41000"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func admin(handler http.Handler, method, path, token string) *httptest.ResponseRecorder {
	return adminFrom(handler, agentPeer, method, path, token)
}

func TestAdminAdmitsOnlyTheClusterAgent(t *testing.T) {
	_, handler, reviews := adminHarness(t)
	list := adminBase + notesQ

	t.Run("a pod that is not the cluster agent is refused without asking the API server", func(t *testing.T) {
		before := *reviews
		for _, peer := range []string{"10.0.0.5", "10.0.0.2", "10.9.9.9"} {
			assert.Equal(t, http.StatusUnauthorized, adminFrom(handler, peer, http.MethodGet, list, "agent-token").Code, peer)
		}
		assert.Equal(t, before, *reviews)
	})

	for name, token := range map[string]string{
		"no token":                             "",
		"a token nobody issued":                "made-up",
		"another ServiceAccount's token":       "other-pod-token",
		"the agent's token for another aim":    "agent-token-for-the-api-server",
		"a token that is no longer valid":      "revoked-agent-token",
		"a token not bound to a pod":           "agent-token-not-bound-to-a-pod",
		"a token of another cluster agent pod": "agent-token-of-the-other-pod",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, http.StatusUnauthorized, admin(handler, http.MethodGet, list, token).Code)
		})
	}

	t.Run("the API server being down refuses, it does not admit", func(t *testing.T) {
		assert.Equal(t, http.StatusServiceUnavailable, admin(handler, http.MethodGet, list, "api-server-is-down").Code)
	})

	t.Run("an admitted token is not reviewed again for a while, and only for its own pod", func(t *testing.T) {
		before := *reviews
		assert.Equal(t, http.StatusOK, admin(handler, http.MethodGet, list, "agent-token").Code)
		assert.Equal(t, http.StatusOK, admin(handler, http.MethodGet, list, "agent-token").Code)
		assert.Equal(t, before+1, *reviews)
		// The same token from the other cluster agent pod is a replay.
		assert.Equal(t, http.StatusUnauthorized, adminFrom(handler, "10.0.0.8", http.MethodGet, list, "agent-token").Code)
	})
}

func TestNewAdminAuthValidates(t *testing.T) {
	for _, user := range []string{"", "cluster-agent", "system:serviceaccount:openchoreo-data-plane:",
		"system:serviceaccount::agent", "system:node:x:y"} {
		_, err := NewAdminAuth(nil, nil, "ateor-gateway", user, nil)
		assert.Error(t, err, user)
	}
	_, err := NewAdminAuth(nil, nil, "", agentUser, nil)
	assert.Error(t, err, "an empty audience would accept the agent's ordinary token")
}

func TestTokenExpiry(t *testing.T) {
	exp := time.Now().Add(20 * time.Second).Unix()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp)))
	got, ok := tokenExpiry("header." + payload + ".signature")
	require.True(t, ok)
	assert.Equal(t, exp, got.Unix())
	_, ok = tokenExpiry("not-a-jwt")
	assert.False(t, ok)
}

func TestAdminSessions(t *testing.T) {
	h, handler, _ := adminHarness(t)
	id := h.createSession(t, "user-1")

	rec := admin(handler, http.MethodGet, adminBase+notesQ, "agent-token")
	require.Equal(t, http.StatusOK, rec.Code)
	var list sessionList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, id, list.Items[0].Id.String())
	assert.Equal(t, "Suspended", *list.Items[0].Actor)
	assert.Equal(t, "r-1", list.Items[0].Revision)

	one := adminBase + "/" + id
	assert.Equal(t, http.StatusOK, admin(handler, http.MethodGet, one+notesQ, "agent-token").Code)
	assert.Equal(t, http.StatusOK, admin(handler, http.MethodPost, one+"/suspend"+notesQ, "agent-token").Code)
	assert.Equal(t, http.StatusOK, admin(handler, http.MethodPost, one+"/wake"+notesQ, "agent-token").Code)

	t.Run("the agent must be the named component's", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, admin(handler, http.MethodGet, adminBase, "agent-token").Code)
		assert.Equal(t, http.StatusNotFound,
			admin(handler, http.MethodGet, adminBase+"?component=component-vault", "agent-token").Code)
		assert.Equal(t, http.StatusNotFound,
			admin(handler, http.MethodDelete, one+"?component=component-vault", "agent-token").Code)
	})

	other := "/v1alpha1/namespaces/" + otherNS + "/atetemplates/vault/sessions/" + id + "?component=component-vault"
	assert.Equal(t, http.StatusNotFound, admin(handler, http.MethodGet, other, "agent-token").Code,
		"a session is reached only through its own agent")
	missing := "/v1alpha1/namespaces/" + projectNS + "/atetemplates/nothing/sessions" + notesQ
	assert.Equal(t, http.StatusNotFound, admin(handler, http.MethodGet, missing, "agent-token").Code)
	assert.Equal(t, http.StatusBadRequest, admin(handler, http.MethodGet, adminBase+notesQ+"&limit=0", "agent-token").Code)

	t.Run("a session whose actor is gone is listed as lost", func(t *testing.T) {
		delete(h.substrate.actors, projectNS+"-aaaa/"+id)
		rec := admin(handler, http.MethodGet, adminBase+notesQ, "agent-token")
		var list sessionList
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list.Items, 1)
		assert.Equal(t, apigen.SessionStateLost, list.Items[0].State)
		assert.Nil(t, list.Items[0].Actor)
	})

	t.Run("suspending a session whose actor is gone marks it lost", func(t *testing.T) {
		other := h.createSession(t, "user-2")
		delete(h.substrate.actors, projectNS+"-aaaa/"+other)
		path := adminBase + "/" + other
		assert.Equal(t, http.StatusConflict, admin(handler, http.MethodPost, path+"/suspend"+notesQ, "agent-token").Code)
		var session apigen.Session
		rec := admin(handler, http.MethodGet, path+notesQ, "agent-token")
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &session))
		assert.Equal(t, apigen.SessionStateLost, session.State)
		assert.Equal(t, http.StatusNoContent, admin(handler, http.MethodDelete, path+notesQ, "agent-token").Code)
	})

	assert.Equal(t, http.StatusNoContent, admin(handler, http.MethodDelete, one+notesQ, "agent-token").Code)
	assert.Equal(t, http.StatusNotFound, admin(handler, http.MethodGet, one+notesQ, "agent-token").Code)
}

func TestAdminTemplate(t *testing.T) {
	h, handler, _ := adminHarness(t)
	awake := h.createSession(t, "user-1")
	suspended := h.createSession(t, "user-2")
	path := "/v1alpha1/namespaces/" + projectNS + "/atetemplates/notes"
	require.Equal(t, http.StatusOK,
		admin(handler, http.MethodPost, path+"/sessions/"+suspended+"/suspend"+notesQ, "agent-token").Code)
	require.Equal(t, http.StatusOK,
		admin(handler, http.MethodPost, path+"/sessions/"+awake+"/wake"+notesQ, "agent-token").Code)

	rec := admin(handler, http.MethodGet, path+notesQ, "agent-token")
	require.Equal(t, http.StatusOK, rec.Code)
	var got templateStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "notes", got.Name)
	assert.Equal(t, "r-1", got.ReadyRevision)
	require.Len(t, got.Revisions, 2)
	assert.Equal(t, "r-1", got.Revisions[0].Revision, "newest first")
	assert.Equal(t, sessionCounts{Total: 2, Awake: 1, Suspended: 1}, got.Revisions[0].Sessions)
	assert.Equal(t, 600, got.Revisions[0].IdleAfterSeconds)
	assert.Equal(t, "Failed", got.Revisions[1].State)
	assert.Equal(t, "the image could not be pulled", got.Revisions[1].Message)
	assert.Zero(t, got.Revisions[1].Sessions.Total)

	assert.Equal(t, http.StatusBadRequest, admin(handler, http.MethodGet, path, "agent-token").Code)
	assert.Equal(t, http.StatusNotFound,
		admin(handler, http.MethodGet, path+"?component=component-vault", "agent-token").Code,
		"the agent must be the named component's")
	assert.Equal(t, http.StatusUnauthorized, admin(handler, http.MethodGet, path+notesQ, "other-pod-token").Code)
}

func TestManagementEndpointsAreNotOnTheCallersListener(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodGet, agentHost, adminBase+notesQ, "10.0.0.5", map[string]string{"Authorization": "Bearer agent-token"}, "")
	assert.Equal(t, http.StatusBadRequest, rec.Code, "on the callers' side this is an ordinary path that needs a session")
}
