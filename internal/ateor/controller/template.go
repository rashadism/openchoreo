// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	atev1alpha1 "github.com/openchoreo/openchoreo/api/ate/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/ateor/store"
)

const (
	containerName = "workload"
	workloadPort  = 80

	stateVolume = "state"
	trustVolume = "trust"
	trustMount  = "/run/ate/trust"
	trustFile   = "trust-bundle.pem"

	readyProbeTimeoutSeconds = 30

	// minIdleAfter stays well above how stale a gateway replica lets a session's activity time get.
	minIdleAfter     = 30 * time.Second
	maxSleepDuration = 7 * 24 * time.Hour

	// PoolLabel is on a project environment's WorkerPool, with the environment's namespace as its value.
	PoolLabel = "ate.openchoreo.dev/atespace"
)

// trustEnv points the common TLS stacks at the bundle with the platform's egress CA.
var trustEnv = []string{
	"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "AWS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO",
}

// revisionSpec is the part of an AteTemplate the gateway applies per session.
func revisionSpec(spec *atev1alpha1.AteTemplateSpec) (store.RevisionSpec, error) {
	idleAfter, err := spec.Sleep.IdleAfter.Value()
	if err != nil || idleAfter < minIdleAfter || idleAfter > maxSleepDuration {
		return store.RevisionSpec{}, fmt.Errorf("sleep.idleAfter must be between %s and %s", minIdleAfter, maxSleepDuration)
	}
	maxBusy, err := spec.Sleep.MaxBusy.Value()
	if err != nil || maxBusy < 0 || maxBusy > maxSleepDuration {
		return store.RevisionSpec{}, fmt.Errorf("sleep.maxBusy must be between 0s and %s", maxSleepDuration)
	}
	out := store.RevisionSpec{
		Egress:       spec.Egress,
		SleepTrigger: spec.Sleep.Trigger,
		IdleAfter:    idleAfter,
		MaxBusy:      maxBusy,
	}
	if spec.Sleep.BusyProbe != nil {
		out.BusyProbePath = spec.Sleep.BusyProbe.Path
	}
	return out, nil
}

// buildActorTemplate builds the template's body, without a name.
func buildActorTemplate(obj *atev1alpha1.AteTemplate, atespace string) (*ateapi.ActorTemplate, error) {
	spec := &obj.Spec
	reserved := make(map[string]struct{}, len(trustEnv))
	for _, name := range trustEnv {
		reserved[name] = struct{}{}
	}
	env := make([]*ateapi.EnvVar, 0, len(spec.Env)+len(trustEnv))
	for _, e := range spec.Env {
		if _, ok := reserved[e.Name]; ok {
			return nil, fmt.Errorf("env %q is set by the platform", e.Name)
		}
		env = append(env, &ateapi.EnvVar{Name: e.Name, Value: e.Value})
	}
	for _, name := range trustEnv {
		env = append(env, &ateapi.EnvVar{Name: name, Value: trustMount + "/" + trustFile})
	}

	cpuQuantity, cpuErr := resource.ParseQuantity(spec.Resources.CPU)
	memoryQuantity, memoryErr := resource.ParseQuantity(spec.Resources.Memory)
	if cpuErr != nil || memoryErr != nil {
		return nil, fmt.Errorf("resources.cpu and resources.memory must be quantities")
	}
	cpu, memory := cpuQuantity.MilliValue(), memoryQuantity.Value()
	if cpu <= 0 || memory <= 0 {
		return nil, fmt.Errorf("resources must set a positive cpu and memory")
	}

	fidelity := ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES
	switch spec.State.Level {
	case atev1alpha1.StateLevelRootFS:
		fidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
	case atev1alpha1.StateLevelMemory:
		fidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	}

	container := &ateapi.Container{
		Name:    containerName,
		Image:   spec.Image,
		Command: spec.Command,
		Args:    spec.Args,
		Env:     env,
		VolumeMounts: []*ateapi.VolumeMount{
			{Name: stateVolume, MountPath: spec.State.Path},
			{Name: trustVolume, MountPath: trustMount},
		},
	}
	if spec.ReadyProbe != nil {
		container.WakeupProbe = &ateapi.WakeupProbe{
			HttpGet:        &ateapi.HttpGetAction{Path: spec.ReadyProbe.Path, Port: workloadPort},
			TimeoutSeconds: readyProbeTimeoutSeconds,
		}
	}

	return &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: atespace},
		WorkerSelector: &ateapi.Selector{MatchLabels: map[string]string{PoolLabel: obj.Namespace}},
		Containers:     []*ateapi.Container{container},
		Volumes: []*ateapi.Volume{
			{Name: stateVolume, DurableDir: &ateapi.DurableDirVolumeSource{}},
			{Name: trustVolume, SystemInfo: &ateapi.SystemInfoVolumeSource{DataSources: []*ateapi.SystemInfoDataSource{{
				TrustBundle: &ateapi.TrustBundleDataSource{
					Names: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
					Path:  trustFile,
				},
			}}}},
		},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{CpuMillicores: cpu, MemoryBytes: memory}},
		SnapshotConfig: &ateapi.SnapshotConfig{
			PreferredFidelity: fidelity,
			GoldenSnapshotConfig: &ateapi.GoldenSnapshotConfig{
				Mode: ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
			},
		},
	}, nil
}

// revisionOf includes the AteTemplate's UID, so two AteTemplates never share an actor template.
func revisionOf(uid types.UID, owner string, template *ateapi.ActorTemplate, spec store.RevisionSpec) (string, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(template)
	if err != nil {
		return "", fmt.Errorf("encode actor template: %w", err)
	}
	session, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode revision spec: %w", err)
	}
	sum := sha256.New()
	sum.Write([]byte(uid))
	sum.Write([]byte{0})
	sum.Write([]byte(owner))
	sum.Write([]byte{0})
	sum.Write(body)
	sum.Write([]byte{0})
	sum.Write(session)
	return "r-" + hex.EncodeToString(sum.Sum(nil))[:16], nil
}
