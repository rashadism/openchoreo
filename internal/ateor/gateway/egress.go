// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	"github.com/openchoreo/openchoreo/internal/ateor/store"
)

const (
	// ActorTokenHeader is replaced with the actor's token by Substrate's egress gateway.
	ActorTokenHeader = "X-Actor-Token"

	httpsPort           = 443
	gatewayPort         = 80
	tokenLifetimeSecond = 300
)

// egressRules allows the declared hosts, the Services of the agent's project, and the gateway itself.
func (g *Gateway) egressRules(agent *store.Agent, spec store.RevisionSpec) []*ateapi.EgressRule {
	rules := make([]*ateapi.EgressRule, 0, len(spec.Egress)+2)
	for _, e := range spec.Egress {
		rule := &ateapi.HttpsRule{
			Hostnames: []string{e.Host},
			Ports:     &ateapi.Ports{Numbers: []int32{httpsPort}},
		}
		if c := e.Credential; c != nil {
			rule.Effects = &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
				Header: c.Header,
				Prefix: c.Prefix,
				CredentialUri: fmt.Sprintf("ate-secret://%s/%s/%s/%s",
					g.cfg.CredentialProvider, agent.Namespace, c.SecretKeyRef.Name, c.SecretKeyRef.Key),
			}}}
		}
		rules = append(rules, &ateapi.EgressRule{Https: rule})
	}
	return append(rules,
		&ateapi.EgressRule{Http: &ateapi.HttpRule{
			Hostnames: []string{"*." + agent.Namespace + ".svc." + g.cfg.ClusterDomain},
			Ports:     &ateapi.Ports{All: &ateapi.AllPorts{}},
			Effects:   actorToken(g.cfg.CallAudience),
		}},
		&ateapi.EgressRule{Http: &ateapi.HttpRule{
			Hostnames: []string{g.cfg.SelfHost},
			Ports:     &ateapi.Ports{Numbers: []int32{gatewayPort}},
			Effects:   actorToken(g.cfg.SessionAudience),
		}},
	)
}

func actorToken(audience string) *ateapi.HttpRuleEffects {
	return &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
		Header: ActorTokenHeader,
		ActorJwt: &ateapi.ActorJwtSource{
			Audiences:         []string{audience},
			ExpirationSeconds: tokenLifetimeSecond,
		},
	}}}
}
