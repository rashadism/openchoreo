// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	atev1alpha1 "github.com/openchoreo/openchoreo/api/ate/v1alpha1"
)

// Agent is one AteTemplate as the gateway sees it.
type Agent struct {
	UID            string
	Namespace      string
	Name           string
	Atespace       string
	ComponentUID   string
	ProjectUID     string
	EnvironmentUID string
	// Hosts are the "<service>.<namespace>" names callers reach the agent by.
	Hosts []string
	// ReadyRevision is the revision new sessions start on. Empty until one is built.
	ReadyRevision string
	Deleting      bool
}

type RevisionState string

const (
	RevisionBuilding RevisionState = "Building"
	RevisionReady    RevisionState = "Ready"
	RevisionFailed   RevisionState = "Failed"
)

// RevisionSpec is the part of an AteTemplate the gateway applies to each session.
type RevisionSpec struct {
	Egress        []atev1alpha1.EgressRule `json:"egress,omitempty"`
	SleepTrigger  atev1alpha1.SleepTrigger `json:"sleepTrigger"`
	IdleAfter     time.Duration            `json:"idleAfter"`
	MaxBusy       time.Duration            `json:"maxBusy"`
	BusyProbePath string                   `json:"busyProbePath,omitempty"`
}

type Revision struct {
	AgentUID         string
	Revision         string
	ActorTemplate    string
	ActorTemplateUID string
	Spec             RevisionSpec
	State            RevisionState
	Message          string
	Attempts         int
	Deleting         bool
	CreatedAt        time.Time
}

func (s *Store) AtespaceFor(ctx context.Context, namespaceUID string) (string, error) {
	var atespace string
	err := s.pool.QueryRow(ctx,
		"SELECT atespace FROM ateor_atespaces WHERE namespace_uid = $1", namespaceUID).Scan(&atespace)
	return atespace, notFound(err)
}

// RecordAtespace returns the atespace on record, which differs when another writer got there first.
func (s *Store) RecordAtespace(ctx context.Context, namespaceUID, namespace, atespace string) (string, error) {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO ateor_atespaces (namespace_uid, namespace, atespace) VALUES ($1, $2, $3)
		 ON CONFLICT (namespace_uid) DO NOTHING`, namespaceUID, namespace, atespace)
	if err != nil {
		return "", err
	}
	return s.AtespaceFor(ctx, namespaceUID)
}

type Atespace struct {
	NamespaceUID string
	Namespace    string
	Atespace     string
}

// AtespacesOf returns one atespace per incarnation of the namespace.
func (s *Store) AtespacesOf(ctx context.Context, namespace string) ([]Atespace, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT namespace_uid, namespace, atespace FROM ateor_atespaces WHERE namespace = $1", namespace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Atespace])
}

func (s *Store) CountAgentsIn(ctx context.Context, atespace string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM ateor_agents WHERE atespace = $1", atespace).Scan(&n)
	return n, err
}

func (s *Store) DeleteAtespace(ctx context.Context, namespaceUID string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM ateor_atespaces WHERE namespace_uid = $1", namespaceUID)
	return err
}

// UpsertAgent writes everything about an agent except its ready revision.
func (s *Store) UpsertAgent(ctx context.Context, a Agent) error {
	hosts := a.Hosts
	if hosts == nil {
		hosts = []string{}
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO ateor_agents (uid, namespace, name, atespace, component_uid, project_uid, environment_uid, hosts)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT (uid) DO UPDATE SET
			namespace = EXCLUDED.namespace, name = EXCLUDED.name, atespace = EXCLUDED.atespace,
			component_uid = EXCLUDED.component_uid, project_uid = EXCLUDED.project_uid,
			environment_uid = EXCLUDED.environment_uid, hosts = EXCLUDED.hosts, updated_at = now()`,
		a.UID, a.Namespace, a.Name, a.Atespace, a.ComponentUID, a.ProjectUID, a.EnvironmentUID, hosts)
	return err
}

const agentColumns = `uid, namespace, name, atespace, component_uid, project_uid, environment_uid, hosts, ready_revision, deleting`

func scanAgent(row pgx.Row) (*Agent, error) {
	var a Agent
	err := row.Scan(&a.UID, &a.Namespace, &a.Name, &a.Atespace, &a.ComponentUID, &a.ProjectUID,
		&a.EnvironmentUID, &a.Hosts, &a.ReadyRevision, &a.Deleting)
	if err != nil {
		return nil, notFound(err)
	}
	return &a, nil
}

// AgentByHost matches none when more than one agent claims the host.
func (s *Store) AgentByHost(ctx context.Context, host string) (*Agent, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+agentColumns+" FROM ateor_agents WHERE hosts @> ARRAY[$1]::text[] LIMIT 2", host)
	if err != nil {
		return nil, err
	}
	agents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Agent, error) { return scanAgent(row) })
	if err != nil {
		return nil, err
	}
	if len(agents) != 1 {
		return nil, ErrNotFound
	}
	return agents[0], nil
}

// AgentByName matches none when two rows share the name, which only a broken cleanup leaves.
func (s *Store) AgentByName(ctx context.Context, namespace, name string) (*Agent, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+agentColumns+" FROM ateor_agents WHERE namespace = $1 AND name = $2 LIMIT 2", namespace, name)
	if err != nil {
		return nil, err
	}
	agents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Agent, error) { return scanAgent(row) })
	if err != nil {
		return nil, err
	}
	if len(agents) != 1 {
		return nil, ErrNotFound
	}
	return agents[0], nil
}

func (s *Store) Agent(ctx context.Context, uid string) (*Agent, error) {
	return scanAgent(s.pool.QueryRow(ctx, "SELECT "+agentColumns+" FROM ateor_agents WHERE uid = $1", uid))
}

// MarkAgentDeleting stops new sessions on an agent.
func (s *Store) MarkAgentDeleting(ctx context.Context, uid string) error {
	_, err := s.pool.Exec(ctx, "UPDATE ateor_agents SET deleting = true, updated_at = now() WHERE uid = $1", uid)
	return err
}

func (s *Store) DeleteAgent(ctx context.Context, uid string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM ateor_agents WHERE uid = $1", uid)
	return err
}

func (s *Store) SetReadyRevision(ctx context.Context, agentUID, revision string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE ateor_agents SET ready_revision = $2, updated_at = now() WHERE uid = $1", agentUID, revision)
	return err
}

const revisionColumns = `agent_uid, revision, actor_template, actor_template_uid, spec, state, message, attempts,
	deleting, created_at`

func scanRevision(row pgx.Row) (*Revision, error) {
	var (
		r    Revision
		spec []byte
	)
	err := row.Scan(&r.AgentUID, &r.Revision, &r.ActorTemplate, &r.ActorTemplateUID, &spec, &r.State,
		&r.Message, &r.Attempts, &r.Deleting, &r.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	if err := json.Unmarshal(spec, &r.Spec); err != nil {
		return nil, fmt.Errorf("decode revision spec: %w", err)
	}
	return &r, nil
}

func (s *Store) Revision(ctx context.Context, agentUID, revision string) (*Revision, error) {
	return scanRevision(s.pool.QueryRow(ctx,
		"SELECT "+revisionColumns+" FROM ateor_revisions WHERE agent_uid = $1 AND revision = $2", agentUID, revision))
}

func (s *Store) Revisions(ctx context.Context, agentUID string) ([]*Revision, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+revisionColumns+" FROM ateor_revisions WHERE agent_uid = $1 ORDER BY created_at", agentUID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Revision, error) { return scanRevision(row) })
}

// EnsureRevision inserts a revision as Building if it is missing and returns the row on record.
func (s *Store) EnsureRevision(ctx context.Context, r Revision) (*Revision, error) {
	spec, err := json.Marshal(r.Spec)
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO ateor_revisions (agent_uid, revision, actor_template, spec, sleep_trigger, idle_seconds, state)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (agent_uid, revision) DO NOTHING`,
		r.AgentUID, r.Revision, r.ActorTemplate, spec, string(r.Spec.SleepTrigger),
		int(r.Spec.IdleAfter.Seconds()), RevisionBuilding)
	if err != nil {
		return nil, err
	}
	return s.Revision(ctx, r.AgentUID, r.Revision)
}

func (s *Store) UpdateRevision(ctx context.Context, agentUID, revision string, state RevisionState,
	actorTemplateUID, message string, attempts int) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE ateor_revisions SET state = $3, actor_template_uid = $4, message = $5, attempts = $6
		 WHERE agent_uid = $1 AND revision = $2`, agentUID, revision, state, actorTemplateUID, message, attempts)
	return err
}

// MarkRevisionsDeleting waits for session creations that already hold a revision.
func (s *Store) MarkRevisionsDeleting(ctx context.Context, agentUID string) error {
	_, err := s.pool.Exec(ctx, "UPDATE ateor_revisions SET deleting = true WHERE agent_uid = $1", agentUID)
	return err
}
