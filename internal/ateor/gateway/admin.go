// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"

	"github.com/openchoreo/openchoreo/internal/ateor/store"
	"github.com/openchoreo/openchoreo/internal/ateor/substrate"
)

const (
	// adminTokenTTL is how long a reviewed token is trusted before it is reviewed again.
	adminTokenTTL     = time.Minute
	adminTokenTimeout = 10 * time.Second
	maxAdminTokens    = 64
	// maxTokenReviews keeps junk tokens from using up the gateway's budget with the API server.
	maxTokenReviews = 4

	// maxAdminChanges is for suspend, wake and delete, which hold a session.
	maxAdminRequests = 32
	maxAdminChanges  = 8
	adminListTimeout = 20 * time.Second

	defaultSessionPage = 50
	maxSessionPage     = 200
	actorLookups       = 8

	// podNameExtra is where a TokenReview names the pod a token is bound to.
	podNameExtra = "authentication.kubernetes.io/pod-name"
)

var errTooMany = &apiError{http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "Too many management calls are in progress. Try again."}

// AdminAuth admits only the cluster agent's pods, each with a token issued for the gateway and bound to that pod.
type AdminAuth struct {
	reviews  authenticationclient.TokenReviewInterface
	pods     PodLookup
	audience string
	// username is the one identity admitted, namespace and serviceAccount its parts.
	username       string
	namespace      string
	serviceAccount string
	log            *slog.Logger

	inFlight singleflight.Group
	slots    chan struct{}

	mu     sync.Mutex
	passed map[[sha256.Size]byte]time.Time
}

// NewAdminAuth admits username, as in "system:serviceaccount:<namespace>:<name>".
func NewAdminAuth(reviews authenticationclient.TokenReviewInterface, pods PodLookup, audience, username string,
	log *slog.Logger) (*AdminAuth, error) {
	parts := strings.Split(username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" ||
		len(validation.IsDNS1123Label(parts[2])) != 0 || len(validation.IsDNS1123Subdomain(parts[3])) != 0 {
		return nil, fmt.Errorf("the management user %q must be system:serviceaccount:<namespace>:<name>", username)
	}
	if audience == "" {
		return nil, errors.New("the management audience must not be empty")
	}
	return &AdminAuth{
		reviews: reviews, pods: pods, audience: audience, username: username,
		namespace: parts[2], serviceAccount: parts[3], log: log,
		slots: make(chan struct{}, maxTokenReviews),
	}, nil
}

func (a *AdminAuth) allowed(ctx context.Context, r *http.Request) (bool, error) {
	// The peer check costs no API call, so other pods cannot make the gateway review tokens.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false, nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, nil
	}
	pod, err := a.pods.Lookup(ctx, addr)
	if errors.Is(err, errUnknownCaller) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pod.Namespace != a.namespace || pod.ServiceAccount != a.serviceAccount {
		return false, nil
	}

	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return false, nil
	}
	key := sha256.Sum256([]byte(pod.Name + "\x00" + token))
	a.mu.Lock()
	until, known := a.passed[key]
	a.mu.Unlock()
	if known && time.Now().Before(until) {
		return true, nil
	}

	passed, err, _ := a.inFlight.Do(string(key[:]), func() (any, error) {
		select {
		case a.slots <- struct{}{}:
			defer func() { <-a.slots }()
		default:
			return false, errTooMany
		}
		return a.review(context.WithoutCancel(ctx), token, pod.Name, key)
	})
	if err != nil {
		return false, err
	}
	return passed.(bool), nil
}

func (a *AdminAuth) review(ctx context.Context, token, podName string, key [sha256.Size]byte) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, adminTokenTimeout)
	defer cancel()
	review, err := a.reviews.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{a.audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	status := review.Status
	boundTo := status.User.Extra[podNameExtra]
	if !status.Authenticated || status.User.Username != a.username || !contains(status.Audiences, a.audience) ||
		len(boundTo) != 1 || boundTo[0] != podName {
		// The usual cause is a cluster agent whose token has the wrong audience.
		a.log.Warn("Management caller refused", "authenticated", status.Authenticated,
			"user", status.User.Username, "audiences", status.Audiences, "pod", podName)
		return false, nil
	}

	until := time.Now().Add(adminTokenTTL)
	if expires, ok := tokenExpiry(token); ok && expires.Before(until) {
		until = expires
	}
	a.mu.Lock()
	if a.passed == nil || len(a.passed) >= maxAdminTokens {
		a.passed = map[[sha256.Size]byte]time.Time{}
	}
	a.passed[key] = until
	a.mu.Unlock()
	return true, nil
}

// The API server has already vouched for the token, so its claims are read unchecked.
func tokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// AdminHandler serves the management endpoints. They are kept off the listener
// callers use: a caller is checked by where it calls from, and these are not.
//
//	GET    /v1/namespaces/{namespace}/atetemplates/{name}/sessions
//	GET    /v1/namespaces/{namespace}/atetemplates/{name}/sessions/{id}
//	POST   /v1/namespaces/{namespace}/atetemplates/{name}/sessions/{id}/suspend
//	POST   /v1/namespaces/{namespace}/atetemplates/{name}/sessions/{id}/wake
//	DELETE /v1/namespaces/{namespace}/atetemplates/{name}/sessions/{id}
func (g *Gateway) AdminHandler(auth *AdminAuth) http.Handler {
	mux := http.NewServeMux()
	changes := make(chan struct{}, maxAdminChanges)
	change := func(next func(http.ResponseWriter, *http.Request, *store.Session)) http.HandlerFunc {
		return g.adminSession(func(w http.ResponseWriter, r *http.Request, session *store.Session) {
			select {
			case changes <- struct{}{}:
				defer func() { <-changes }()
			default:
				g.tooMany(w, r)
				return
			}
			next(w, r, session)
		})
	}
	const base = "/v1/namespaces/{namespace}/atetemplates/{name}/sessions"
	mux.HandleFunc("GET "+base, g.adminAgent(g.listSessions))
	mux.HandleFunc("GET "+base+"/{id}", g.adminSession(g.getSession))
	mux.HandleFunc("POST "+base+"/{id}/suspend", change(g.suspendSession))
	mux.HandleFunc("POST "+base+"/{id}/wake", change(g.wakeSession))
	mux.HandleFunc("DELETE "+base+"/{id}", change(g.deleteSession))

	requests := make(chan struct{}, maxAdminRequests)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, err := auth.allowed(r.Context(), r)
		if errors.Is(err, errTooMany) {
			g.tooMany(w, r)
			return
		}
		if err != nil {
			g.log.Error("Management caller could not be checked", "error", err)
			g.fail(w, r, errNotReady)
			return
		}
		if !ok {
			g.fail(w, r, &apiError{http.StatusUnauthorized, "UNAUTHORIZED", "A token of the cluster agent is required."})
			return
		}
		select {
		case requests <- struct{}{}:
			defer func() { <-requests }()
		default:
			g.tooMany(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (g *Gateway) tooMany(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "2")
	g.fail(w, r, errTooMany)
}

func (g *Gateway) adminAgent(next func(http.ResponseWriter, *http.Request, *store.Agent)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A name alone could be an AteTemplate another release took over, so the component must match.
		component := r.URL.Query().Get("component")
		if component == "" {
			g.fail(w, r, &apiError{http.StatusBadRequest, "INVALID_REQUEST", "The component query parameter is required."})
			return
		}
		agent, err := g.store.AgentByName(r.Context(), r.PathValue("namespace"), r.PathValue("name"))
		if errors.Is(err, store.ErrNotFound) || (err == nil && agent.ComponentUID != component) {
			g.fail(w, r, &apiError{http.StatusNotFound, "AGENT_NOT_FOUND", "No such agent."})
			return
		}
		if err != nil {
			g.fail(w, r, err)
			return
		}
		next(w, r, agent)
	}
}

func (g *Gateway) adminSession(next func(http.ResponseWriter, *http.Request, *store.Session)) http.HandlerFunc {
	return g.adminAgent(func(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
		session, err := g.store.Session(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) ||
			(err == nil && (session.AgentUID != agent.UID || session.State == store.SessionDeleted)) {
			g.fail(w, r, errNoSession)
			return
		}
		if err != nil {
			g.fail(w, r, err)
			return
		}
		next(w, r, session)
	})
}

// actorMissing is reported for a session whose actor Substrate no longer has.
const actorMissing = "Missing"

type sessionList struct {
	Items []sessionResponse `json:"items"`
	// NextCursor is set when there are more sessions. Send it back as the
	// cursor of the next call.
	NextCursor string `json:"nextCursor,omitempty"`
}

// listSessions returns one page, newest first, with the state Substrate reports for each actor.
func (g *Gateway) listSessions(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	limit := defaultSessionPage
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxSessionPage {
			g.fail(w, r, &apiError{http.StatusBadRequest, "INVALID_REQUEST",
				"limit must be between 1 and " + strconv.Itoa(maxSessionPage) + "."})
			return
		}
		limit = n
	}
	sessions, err := g.store.SessionsPage(r.Context(), agent.UID, limit+1, r.URL.Query().Get("cursor"))
	if errors.Is(err, store.ErrNotFound) {
		g.fail(w, r, &apiError{http.StatusBadRequest, "INVALID_REQUEST", "The cursor is not valid."})
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	out := sessionList{Items: make([]sessionResponse, 0, len(sessions))}
	if len(sessions) > limit {
		sessions = sessions[:limit]
		out.NextCursor = sessions[limit-1].ID
	}

	lookups, cancel := context.WithTimeout(r.Context(), adminListTimeout)
	defer cancel()
	states := make([]string, len(sessions))
	work := make(chan int)
	var wg sync.WaitGroup
	for range actorLookups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				actor, err := g.substrate.GetActor(lookups, sessions[i].Atespace, sessions[i].ID)
				switch {
				case err == nil:
					states[i] = actorState(actor)
				case substrate.IsNotFound(err):
					states[i] = actorMissing
				}
			}
		}()
	}
	for i, s := range sessions {
		if s.State == store.SessionReady {
			work <- i
		}
	}
	close(work)
	wg.Wait()

	for i, s := range sessions {
		item := describe(s, nil)
		item.Actor = states[i]
		out.Items = append(out.Items, item)
	}
	writeJSON(w, http.StatusOK, out)
}
