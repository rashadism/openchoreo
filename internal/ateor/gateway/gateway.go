// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package gateway is ateor-gateway, the front door of every agent.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	apigen "github.com/openchoreo/openchoreo/internal/ateor/api/gen"
	"github.com/openchoreo/openchoreo/internal/ateor/store"
)

const (
	// SessionHeader carries the session a call is for.
	SessionHeader = "X-Session-Id"
	// targetHeader tells Substrate's router which actor a call is for.
	targetHeader = "Ate-Target-Actor"

	// apiPrefix is the part of an agent's address the gateway answers itself.
	apiPrefix = "/_ate/v1alpha1/"
)

type Config struct {
	// ReplicaID names this replica as the holder of a session claim.
	ReplicaID     string
	ClusterDomain string
	// SelfHost is the gateway's own Service name, where an agent manages its own session.
	SelfHost string
	Router   *url.URL
	// CallAudience is for an agent's call to another agent, SessionAudience for its call to the gateway.
	CallAudience    string
	SessionAudience string
	// CredentialProvider is the host and class of Substrate's credential provider, as in "k8s.io/default".
	CredentialProvider string
	Egress             EgressGateway

	ClaimTTL       time.Duration
	CreateTimeout  time.Duration
	SuspendTimeout time.Duration
	SleepInterval  time.Duration
}

type Substrate interface {
	GetActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	CreateActor(ctx context.Context, atespace, name, template string) (*ateapi.Actor, error)
	DeleteActor(ctx context.Context, atespace, name string) error
	SuspendActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	ResumeActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	SetEgressPolicy(ctx context.Context, atespace, name string, rules []*ateapi.EgressRule) error
	PoolWorkers(ctx context.Context, namespace, pool string) ([]*ateapi.Worker, error)
}

type Store interface {
	AgentByHost(ctx context.Context, host string) (*store.Agent, error)
	AgentByName(ctx context.Context, namespace, name string) (*store.Agent, error)
	SessionsPage(ctx context.Context, agentUID string, limit int, after string) ([]*store.Session, error)
	SessionCounts(ctx context.Context, agentUID string) (map[string]store.SessionCounts, error)
	Revisions(ctx context.Context, agentUID string) ([]*store.Revision, error)
	Revision(ctx context.Context, agentUID, revision string) (*store.Revision, error)
	CreateSession(ctx context.Context, agentUID, creator, requestID, owner string,
		claim time.Duration) (*store.Session, bool, error)
	Session(ctx context.Context, id string) (*store.Session, error)
	Claim(ctx context.Context, id, owner string, claim time.Duration) (bool, error)
	ClaimIdle(ctx context.Context, id, owner string, claim time.Duration, before time.Time) (bool, error)
	Release(ctx context.Context, id, owner string) error
	SetReady(ctx context.Context, id, owner, actorUID string) error
	SetState(ctx context.Context, id string, state store.SessionState, message string) error
	Touch(ctx context.Context, id string) (bool, error)
	Refresh(ctx context.Context, ids []string) ([]string, error)
	Postpone(ctx context.Context, id string) error
	SetAwake(ctx context.Context, id string, awake bool) error
	MarkBusy(ctx context.Context, id string) (time.Time, error)
	IdleSessions(ctx context.Context, limit int) ([]*store.IdleSession, error)
	Ping(ctx context.Context) error
}

type PodLookup interface {
	Lookup(ctx context.Context, addr netip.Addr) (*Pod, error)
	Synced() bool
}

type CallerAuth interface {
	Identify(ctx context.Context, token string) (*Pod, error)
}

type Gateway struct {
	cfg       Config
	store     Store
	substrate Substrate
	pods      PodLookup
	callers   CallerAuth
	tokens    *TokenVerifier
	agents    agentCache
	activity  *activity
	proxy     *httputil.ReverseProxy
	upgrades  *httputil.ReverseProxy
	router    *http.Client
	// selfSuspends bounds the suspends that run after their request has ended.
	selfSuspends chan struct{}
	log          *slog.Logger
}

const maxSelfSuspends = 64

// noRedirects makes a client hand back a redirect instead of following it.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// New takes transport for HTTP/2 to Substrate's router and upgradeTransport for HTTP/1.1.
func New(cfg Config, st Store, ate Substrate, pods PodLookup, callers CallerAuth, tokens *TokenVerifier,
	transport, upgradeTransport http.RoundTripper, logger *slog.Logger) *Gateway {
	g := &Gateway{
		cfg:          cfg,
		store:        st,
		substrate:    ate,
		pods:         pods,
		callers:      callers,
		tokens:       tokens,
		activity:     newActivity(),
		router:       &http.Client{Transport: transport, CheckRedirect: noRedirects},
		selfSuspends: make(chan struct{}, maxSelfSuspends),
		log:          logger,
	}
	g.agents.lookup = st.AgentByHost
	g.proxy = g.newProxy(transport)
	g.upgrades = g.newProxy(upgradeTransport)
	return g
}

// caller is who a request comes from: a component's pod, or an actor.
type caller struct {
	namespace string
	pod       string
	component string
	actor     *Actor
}

func (c *caller) String() string {
	switch {
	case c.actor != nil:
		return "actor:" + c.actor.Atespace + "/" + c.actor.Name
	case c.component != "":
		return "component:" + c.component
	}
	return "pod:" + c.namespace + "/" + c.pod
}

type requesterKey struct{}

// managementCaller is the requester on the management listener, where openchoreo-api has checked the user.
const managementCaller = "management"

func asRequester(ctx context.Context, who string) context.Context {
	return context.WithValue(ctx, requesterKey{}, who)
}

func requester(ctx context.Context) string {
	who, _ := ctx.Value(requesterKey{}).(string)
	return who
}

// audit is the record of who changed a session and how it ended.
func (g *Gateway) audit(ctx context.Context, action string, session *store.Session, outcome ...any) {
	args := append([]any{"action", action, "session", session.ID, "namespace", session.Namespace,
		"by", requester(ctx)}, outcome...)
	g.log.Info("Session change", args...)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

func (g *Gateway) audited(w http.ResponseWriter, r *http.Request, action string,
	session *store.Session) (http.ResponseWriter, func()) {
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	return rec, func() { g.audit(r.Context(), action, session, "status", rec.status) }
}

// retryAfter is the wait, in seconds, asked of a caller that is told to try again.
const retryAfter = "2"

type apiError struct {
	status  int
	code    apigen.ErrorCode
	message string
}

func (e *apiError) Error() string { return e.message }

var (
	errNotReady = &apiError{http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, "The gateway is not ready."}
	// errNoAgent also answers an agent of another project, so a caller cannot probe for agents.
	errNoAgent   = &apiError{http.StatusNotFound, apigen.ErrorCodeAgentNotFound, "No agent at this address for this caller."}
	errNoCaller  = &apiError{http.StatusForbidden, apigen.ErrorCodeCallerUnknown, "The caller could not be identified."}
	errNoToken   = &apiError{http.StatusUnauthorized, apigen.ErrorCodeActorTokenRequired, "Send the " + ActorTokenHeader + " header on calls from an agent."}
	errNoSession = &apiError{http.StatusNotFound, apigen.ErrorCodeSessionNotFound, "No such session for this agent."}
	errNoBearer  = &apiError{http.StatusUnauthorized, apigen.ErrorCodeUnauthorized,
		"Send a ServiceAccount token issued for this gateway as a Bearer token. An agent sends the " + ActorTokenHeader + " header instead."}
	errNotCreator = &apiError{http.StatusForbidden, apigen.ErrorCodeForbidden, "Only the caller that started the session can suspend or delete it."}
)

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace || r.URL.Path == "*" {
		g.fail(w, r, &apiError{http.StatusMethodNotAllowed, apigen.ErrorCodeMethodNotAllowed, "Method not allowed."})
		return
	}
	from, selfCall, err := g.identify(r)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	r = r.WithContext(asRequester(r.Context(), from.String()))
	if selfCall {
		g.serveSelf(w, r, from)
		return
	}
	agent, err := g.agentFor(r, from)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, apiPrefix); ok {
		g.serveAPI(w, r, agent, from, rest)
		return
	}
	g.forward(w, r, agent)
}

// identify takes a component's token on the session API and its pod's address on calls to a session.
func (g *Gateway) identify(r *http.Request) (from *caller, selfCall bool, err error) {
	selfCall = hostOnly(r.Host) == g.cfg.SelfHost
	sessionAPI := !selfCall && strings.HasPrefix(r.URL.Path, apiPrefix)
	pod, err := g.peer(r)
	// An address nobody knows yet is no obstacle on the session API, where the token names the caller.
	if err != nil && !(sessionAPI && errors.Is(err, errNoCaller)) {
		return nil, false, err
	}
	if pod == nil || !g.cfg.Egress.matches(pod) {
		switch {
		case selfCall:
			return nil, false, errNoAgent
		case sessionAPI:
			from, err = g.component(r)
			return from, false, err
		}
		return &caller{namespace: pod.Namespace, pod: pod.Name, component: pod.component()}, false, nil
	}

	token := r.Header.Get(ActorTokenHeader)
	if token == "" {
		return nil, false, errNoToken
	}
	audience := g.cfg.CallAudience
	if selfCall {
		audience = g.cfg.SessionAudience
	}
	actor, err := g.tokens.Verify(r.Context(), token, audience)
	if err != nil {
		g.log.Info("Rejected an actor token", "error", err)
		return nil, false, errNoToken
	}
	return &caller{actor: actor}, selfCall, nil
}

func (g *Gateway) peer(r *http.Request) (*Pod, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil, errNoCaller
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil, errNoCaller
	}
	pod, err := g.pods.Lookup(r.Context(), addr)
	switch {
	case errors.Is(err, errUnknownCaller):
		return nil, errNoCaller
	case err != nil:
		g.log.Warn("Caller lookup failed", "error", err)
		return nil, errNotReady
	}
	return pod, nil
}

func (g *Gateway) component(r *http.Request) (*caller, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, errNoBearer
	}
	pod, err := g.callers.Identify(r.Context(), token)
	var refused *apiError
	switch {
	case errors.As(err, &refused):
		return nil, refused
	case err != nil:
		g.log.Warn("Caller token could not be checked", "error", err)
		return nil, errNotReady
	}
	return &caller{namespace: pod.Namespace, pod: pod.Name, component: pod.component()}, nil
}

func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// agentFor refuses an agent outside the caller's project environment.
func (g *Gateway) agentFor(r *http.Request, from *caller) (*store.Agent, error) {
	host, ok := serviceHost(r.Host, from.namespace, g.cfg.ClusterDomain)
	if !ok {
		return nil, errNoAgent
	}
	// A pod can only use agents of its own namespace, so other hosts are refused before any lookup.
	if from.actor == nil && !strings.HasSuffix(host, "."+from.namespace) {
		return nil, errNoAgent
	}
	agent, err := g.agents.get(r.Context(), host)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoAgent
	}
	if err != nil {
		g.log.Error("Agent lookup failed", "error", err)
		return nil, errNotReady
	}
	if from.actor != nil {
		if from.actor.Atespace != agent.Atespace {
			return nil, errNoAgent
		}
	} else if from.namespace != agent.Namespace {
		return nil, errNoAgent
	}
	return agent, nil
}

func (g *Gateway) fail(w http.ResponseWriter, r *http.Request, err error) {
	var api *apiError
	if !errors.As(err, &api) {
		if errors.Is(err, context.Canceled) {
			return
		}
		g.log.Error("Request failed", "error", err, "path", r.URL.Path)
		api = &apiError{http.StatusInternalServerError, apigen.ErrorCodeInternal, "The gateway could not handle the request."}
	}
	if api.status == http.StatusServiceUnavailable || api.status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", retryAfter)
	}
	var body apigen.Error
	body.Error.Code, body.Error.Message = api.code, api.message
	writeJSON(w, api.status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Ready reports whether the pod cache is full and the database answers.
func (g *Gateway) Ready(ctx context.Context) error {
	if !g.pods.Synced() {
		return errNotSynced
	}
	return g.store.Ping(ctx)
}
