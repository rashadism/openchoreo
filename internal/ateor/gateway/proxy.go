// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httputil"
	"time"

	apigen "github.com/openchoreo/openchoreo/internal/ateor/api/gen"
	"github.com/openchoreo/openchoreo/internal/ateor/store"
)

const (
	// claimWait is how long a call waits for an operation on its session to finish.
	claimWait     = 30 * time.Second
	claimPollStep = 500 * time.Millisecond
)

type targetKey struct{}

// Substrate's router wakes the actor if it is suspended.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	id := r.Header.Get(SessionHeader)
	if id == "" {
		g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeSessionRequired,
			"Send the " + SessionHeader + " header. Create a session with POST " + apiPrefix + "sessions."})
		return
	}
	if !store.ValidSessionID(id) {
		g.fail(w, r, errNoSession)
		return
	}
	entry, err := g.admit(r.Context(), id, agent)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	defer g.activity.end(entry)

	r = r.WithContext(context.WithValue(r.Context(), targetKey{}, agent.Atespace+"/"+id))
	if r.Header.Get("Upgrade") != "" {
		g.upgrades.ServeHTTP(w, r)
		return
	}
	g.proxy.ServeHTTP(w, r)
}

// admit checks that the session is the agent's and usable, and counts the call as activity.
func (g *Gateway) admit(ctx context.Context, id string, agent *store.Agent) (*sessionActivity, error) {
	if entry, known := g.activity.begin(id, agent.UID); known {
		if entry == nil {
			return nil, errNoSession
		}
		return entry, nil
	}

	deadline := time.Now().Add(claimWait)
	for {
		session, err := g.store.Session(ctx, id)
		if errors.Is(err, store.ErrNotFound) ||
			(err == nil && (session.AgentUID != agent.UID || session.State == store.SessionDeleted)) {
			return nil, errNoSession
		}
		if err != nil {
			g.log.Error("Session lookup failed", "error", err)
			return nil, errNotReady
		}
		if session.State != store.SessionReady {
			return nil, notReady(session)
		}
		ok, err := g.store.Touch(ctx, id)
		if err != nil {
			g.log.Error("Session activity could not be recorded", "error", err)
			return nil, errNotReady
		}
		if ok {
			return g.activity.admit(id, session.AgentUID), nil
		}
		if time.Now().After(deadline) {
			return nil, errBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(claimPollStep):
		}
	}
}

func (g *Gateway) newProxy(transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(g.cfg.Router)
			pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
			pr.Out.Host = pr.In.Host
			// The gateway alone names the actor, and the actor token is not the agent's to read.
			pr.Out.Header.Del(ActorTokenHeader)
			target, _ := pr.In.Context().Value(targetKey{}).(string)
			pr.Out.Header.Set(targetHeader, target)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			g.log.Warn("Call to an actor failed", "error", err)
			g.fail(w, r, &apiError{http.StatusBadGateway, apigen.ErrorCodeUpstreamError, "The agent could not be reached."})
		},
	}
}
