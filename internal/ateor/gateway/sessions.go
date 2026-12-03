// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	"github.com/openchoreo/openchoreo/internal/ateor/store"
	"github.com/openchoreo/openchoreo/internal/ateor/substrate"
)

const maxRequestBytes = 4 << 10

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type createSessionRequest struct {
	// RequestID is chosen by the caller. Sending it again returns the session
	// the first call made, so a create can be retried.
	RequestID string `json:"requestId"`
}

type sessionResponse struct {
	ID    string             `json:"id"`
	State store.SessionState `json:"state"`
	// Revision is the revision of the agent the session runs on.
	Revision string `json:"revision"`
	// Actor is the state Substrate reports for the session's actor.
	Actor        string    `json:"actor,omitempty"`
	Message      string    `json:"message,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	LastActivity time.Time `json:"lastActivity"`
}

func describe(s *store.Session, actor *ateapi.Actor) sessionResponse {
	out := sessionResponse{ID: s.ID, State: s.State, Revision: s.Revision, Message: s.Message,
		CreatedAt: s.CreatedAt, LastActivity: s.LastActivity}
	if actor != nil {
		out.Actor = actorState(actor)
	}
	return out
}

func actorState(actor *ateapi.Actor) string {
	name := actor.GetStatus().GetState().String()
	name = strings.TrimPrefix(name, "ACTOR_STATE_")
	return strings.ToUpper(name[:1]) + strings.ToLower(name[1:])
}

func (g *Gateway) serveAPI(w http.ResponseWriter, r *http.Request, agent *store.Agent, from *caller, rest string) {
	parts := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if parts[0] != "sessions" || len(parts) > 3 {
		g.fail(w, r, &apiError{http.StatusNotFound, "NOT_FOUND", "No such endpoint."})
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodPost {
			g.methodNotAllowed(w, r, http.MethodPost)
			return
		}
		g.createSession(w, r, agent, from)
		return
	}

	session, err := g.store.Session(r.Context(), parts[1])
	if errors.Is(err, store.ErrNotFound) || (err == nil && (session.AgentUID != agent.UID || session.State == store.SessionDeleted)) {
		g.fail(w, r, errNoSession)
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	action := ""
	if len(parts) == 3 {
		action = parts[2]
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		g.getSession(w, r, session)
	case action == "" && r.Method == http.MethodDelete:
		g.deleteSession(w, r, session)
	case action == "":
		g.methodNotAllowed(w, r, http.MethodGet, http.MethodDelete)
	case (action == "suspend" || action == "wake") && r.Method != http.MethodPost:
		g.methodNotAllowed(w, r, http.MethodPost)
	case action == "suspend":
		g.suspendSession(w, r, session)
	case action == "wake":
		g.wakeSession(w, r, session)
	default:
		g.fail(w, r, &apiError{http.StatusNotFound, "NOT_FOUND", "No such endpoint."})
	}
}

func (g *Gateway) methodNotAllowed(w http.ResponseWriter, r *http.Request, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	g.fail(w, r, &apiError{http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed."})
}

func (g *Gateway) createSession(w http.ResponseWriter, r *http.Request, agent *store.Agent, from *caller) {
	var req createSessionRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err == nil {
		err = json.Unmarshal(body, &req)
	}
	if err != nil || !requestIDPattern.MatchString(req.RequestID) {
		g.fail(w, r, &apiError{http.StatusBadRequest, "INVALID_REQUEST",
			"Send a JSON body with a requestId of 1 to 128 letters, digits, '.', '_', ':' or '-'."})
		return
	}

	owner := g.claimOwner()
	session, created, err := g.store.CreateSession(r.Context(), agent.UID, from.String(), req.RequestID,
		owner, g.cfg.ClaimTTL)
	if errors.Is(err, store.ErrNoRevision) {
		g.fail(w, r, &apiError{http.StatusServiceUnavailable, "AGENT_NOT_READY", "The agent has no revision ready for sessions."})
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !created {
		// A create left half done by a replica that died is finished here.
		if session.State != store.SessionCreating || session.Claimed {
			writeJSON(w, http.StatusOK, describe(session, nil))
			return
		}
		if ok, err := g.store.Claim(r.Context(), session.ID, owner, g.cfg.ClaimTTL); err != nil || !ok {
			writeJSON(w, http.StatusOK, describe(session, nil))
			return
		}
	}

	// The caller going away must not leave an actor without its egress policy.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), g.cfg.CreateTimeout)
	defer cancel()
	if err := g.provision(ctx, agent, session, owner); err != nil {
		g.log.Error("Session could not be created", "session", session.ID, "agent", agent.Name, "error", err)
		// The create may have run out of time, so the cleanup gets time of its own.
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), g.cfg.CreateTimeout)
		defer cancelCleanup()
		if err := g.substrate.DeleteActor(cleanup, session.Atespace, session.ID); err != nil {
			g.log.Error("Actor of a failed session could not be deleted", "session", session.ID, "error", err)
		}
		if err := g.store.SetState(cleanup, session.ID, store.SessionFailed, "The session's actor could not be set up."); err != nil {
			g.log.Error("Session state could not be saved", "session", session.ID, "error", err)
		}
		g.fail(w, r, &apiError{http.StatusBadGateway, "SESSION_FAILED", "The session could not be created."})
		return
	}
	session.State = store.SessionReady
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, describe(session, nil))
}

// The session is marked usable only after its egress policy is written.
func (g *Gateway) provision(ctx context.Context, agent *store.Agent, session *store.Session, owner string) error {
	revision, err := g.store.Revision(ctx, session.AgentUID, session.Revision)
	if err != nil {
		return err
	}
	actor, err := g.substrate.CreateActor(ctx, session.Atespace, session.ID, revision.ActorTemplate)
	if substrate.IsAlreadyExists(err) {
		actor, err = g.substrate.GetActor(ctx, session.Atespace, session.ID)
		if err == nil && (actor.GetActorTemplate().GetName() != revision.ActorTemplate ||
			actor.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_DELETING) {
			err = errors.New("an actor with the session's name exists and is not the session's")
		}
	}
	if err != nil {
		return err
	}
	if err := g.substrate.SetEgressPolicy(ctx, session.Atespace, session.ID, g.egressRules(agent, revision.Spec)); err != nil {
		return err
	}
	return g.store.SetReady(ctx, session.ID, owner, actor.GetMetadata().GetUid())
}

func (g *Gateway) getSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	var actor *ateapi.Actor
	if session.State == store.SessionReady {
		var err error
		actor, err = g.substrate.GetActor(r.Context(), session.Atespace, session.ID)
		if substrate.IsNotFound(err) {
			g.lost(r.Context(), session)
		} else if err != nil {
			g.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, describe(session, actor))
}

// lost records that a session's actor is gone. It is never made again.
func (g *Gateway) lost(ctx context.Context, session *store.Session) {
	session.State, session.Message = store.SessionLost, "The session's actor no longer exists."
	if err := g.store.SetState(ctx, session.ID, session.State, session.Message); err != nil {
		g.log.Error("Session state could not be saved", "session", session.ID, "error", err)
	}
	g.activity.forget(session.ID)
}

// claimOwner is new per operation, so one that overruns cannot release its successor's claim.
func (g *Gateway) claimOwner() string {
	return g.cfg.ReplicaID + "/" + uuid.NewString()[:8]
}

var errBusy = &apiError{http.StatusConflict, "SESSION_BUSY", "Another operation is in progress on the session. Try again."}

func notReady(session *store.Session) *apiError {
	return &apiError{http.StatusConflict, "SESSION_NOT_READY", "The session is " + string(session.State) + "."}
}

func (g *Gateway) suspendSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	actor, err := g.suspend(context.WithoutCancel(r.Context()), session.ID, session.Atespace, nil)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, describe(session, actor))
}

// With idleSince set, suspend goes ahead only if the session saw no activity since then.
func (g *Gateway) suspend(ctx context.Context, id, atespace string, idleSince *time.Time) (*ateapi.Actor, error) {
	var (
		ok    bool
		err   error
		owner = g.claimOwner()
	)
	if idleSince != nil {
		ok, err = g.store.ClaimIdle(ctx, id, owner, g.cfg.ClaimTTL, *idleSince)
	} else {
		ok, err = g.store.Claim(ctx, id, owner, g.cfg.ClaimTTL)
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errBusy
	}
	defer func() {
		if err := g.store.Release(context.WithoutCancel(ctx), id, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", id, "error", err)
		}
	}()
	// From here a call on this replica finds the claim and waits.
	g.activity.forget(id)

	suspendCtx, cancel := context.WithTimeout(ctx, g.cfg.SuspendTimeout)
	defer cancel()
	actor, err := g.substrate.SuspendActor(suspendCtx, atespace, id)
	if err != nil {
		return nil, err
	}
	g.activity.forget(id)
	return actor, g.store.SetAwake(ctx, id, false)
}

func (g *Gateway) wakeSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	ctx := context.WithoutCancel(r.Context())
	owner := g.claimOwner()
	ok, err := g.store.Claim(ctx, session.ID, owner, g.cfg.ClaimTTL)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !ok {
		g.fail(w, r, errBusy)
		return
	}
	defer func() {
		if err := g.store.Release(ctx, session.ID, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", session.ID, "error", err)
		}
	}()
	resumeCtx, cancel := context.WithTimeout(ctx, g.cfg.SuspendTimeout)
	defer cancel()
	actor, err := g.substrate.ResumeActor(resumeCtx, session.Atespace, session.ID)
	if substrate.IsNotFound(err) {
		g.lost(ctx, session)
		g.fail(w, r, notReady(session))
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if err := g.store.SetAwake(ctx, session.ID, true); err != nil {
		g.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, describe(session, actor))
}

func (g *Gateway) deleteSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), g.cfg.CreateTimeout)
	defer cancel()
	// A delete that overtook a create would leave the create's actor behind, so it waits its turn.
	owner := g.claimOwner()
	ok, err := g.store.Claim(ctx, session.ID, owner, g.cfg.ClaimTTL)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !ok {
		g.fail(w, r, errBusy)
		return
	}
	defer func() {
		if err := g.store.Release(context.WithoutCancel(ctx), session.ID, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", session.ID, "error", err)
		}
	}()
	if err := g.store.SetState(ctx, session.ID, store.SessionDeleting, ""); err != nil {
		g.fail(w, r, err)
		return
	}
	g.activity.forget(session.ID)
	if err := g.substrate.DeleteActor(ctx, session.Atespace, session.ID); err != nil {
		g.fail(w, r, err)
		return
	}
	if err := g.store.SetState(ctx, session.ID, store.SessionDeleted, "Deleted on request."); err != nil {
		g.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveSelf answers an agent's calls about its own session, made to the gateway's own address.
func (g *Gateway) serveSelf(w http.ResponseWriter, r *http.Request, from *caller) {
	if r.URL.Path != apiPrefix+"session/suspend" {
		g.fail(w, r, &apiError{http.StatusNotFound, "NOT_FOUND", "No such endpoint."})
		return
	}
	if r.Method != http.MethodPost {
		g.methodNotAllowed(w, r, http.MethodPost)
		return
	}
	session, err := g.store.Session(r.Context(), from.actor.Name)
	if errors.Is(err, store.ErrNotFound) ||
		(err == nil && (session.Atespace != from.actor.Atespace || session.ActorUID != from.actor.UID)) {
		g.fail(w, r, errNoSession)
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	select {
	case g.selfSuspends <- struct{}{}:
	default:
		g.fail(w, r, &apiError{http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "Too many suspends are in progress. Try again."})
		return
	}
	// The answer has to leave before the actor is frozen.
	writeJSON(w, http.StatusAccepted, describe(session, nil))
	go func() {
		defer func() { <-g.selfSuspends }()
		if _, err := g.suspend(context.Background(), session.ID, session.Atespace, nil); err != nil && !errors.Is(err, errBusy) {
			g.log.Error("Session could not suspend itself", "session", session.ID, "error", err)
		}
	}()
}
