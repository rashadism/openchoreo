// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package config

// AgentSubstrateConfig configures the endpoints for components that run on Agent Substrate.
type AgentSubstrateConfig struct {
	// Enabled controls whether the session endpoints are served. When false they answer 501.
	Enabled bool `koanf:"enabled"`
}

// AgentSubstrateDefaults returns the default Agent Substrate configuration.
func AgentSubstrateDefaults() AgentSubstrateConfig {
	return AgentSubstrateConfig{Enabled: false}
}
