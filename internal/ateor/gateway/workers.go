// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/http"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	apigen "github.com/openchoreo/openchoreo/internal/ateor/api/gen"
)

type workerList struct {
	Items []worker `json:"items"`
}

type worker struct {
	Name      string          `json:"name"`
	State     string          `json:"state"`
	Pod       string          `json:"pod"`
	Node      string          `json:"node"`
	CreatedAt time.Time       `json:"createdAt"`
	Capacity  workerResources `json:"capacity"`
	Allocated workerResources `json:"allocated"`
}

type workerResources struct {
	Actors        int32 `json:"actors"`
	CPUMillicores int64 `json:"cpuMillicores"`
	MemoryBytes   int64 `json:"memoryBytes"`
}

func resources(r *ateapi.WorkerResources) workerResources {
	return workerResources{Actors: r.GetActors(), CPUMillicores: r.GetCpuMillicores(), MemoryBytes: r.GetMemoryBytes()}
}

// listWorkers returns the workers of one WorkerPool, as Substrate reports them.
func (g *Gateway) listWorkers(w http.ResponseWriter, r *http.Request) {
	namespace, pool := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(pool)) != 0 {
		g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeInvalidRequest, "The worker pool's namespace or name is not valid."})
		return
	}
	workers, err := g.substrate.PoolWorkers(r.Context(), namespace, pool)
	if err != nil {
		g.fail(w, r, actorError(err))
		return
	}
	out := workerList{Items: make([]worker, 0, len(workers))}
	for _, item := range workers {
		status := item.GetStatus()
		out.Items = append(out.Items, worker{
			Name:      item.GetMetadata().GetName(),
			State:     strings.ToLower(strings.TrimPrefix(status.GetState().String(), "WORKER_STATE_")),
			Pod:       item.GetWorkerPod(),
			Node:      item.GetNodeName(),
			CreatedAt: item.GetMetadata().GetCreateTime().AsTime(),
			Capacity:  resources(status.GetCapacity()),
			Allocated: resources(status.GetAllocated()),
		})
	}
	writeJSON(w, http.StatusOK, out)
}
