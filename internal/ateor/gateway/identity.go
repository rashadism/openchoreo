// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/openchoreo/openchoreo/internal/labels"
)

const (
	podIPIndex = "podIP"
	// missTTL bounds how often an address that matches no pod is looked up live.
	missTTL = 2 * time.Second
	// Live lookups list pods across the cluster, so all callers share a budget.
	liveLookupsPerSecond = 5
	liveLookupBurst      = 10
	liveLookupTimeout    = 5 * time.Second
)

var (
	// errNotSynced is returned until the pod cache has its first full list.
	errNotSynced     = errors.New("pod cache has not synced")
	errUnknownCaller = errors.New("caller address does not match exactly one running pod")
)

// Pod is what the gateway knows about a caller's pod.
type Pod struct {
	Namespace      string
	Name           string
	UID            string
	ServiceAccount string
	Labels         map[string]string
}

// component reads either label, since a release line's pods carry their own.
func (p *Pod) component() string {
	if uid := p.Labels[labels.LabelKeyComponentUID]; uid != "" {
		return uid
	}
	return p.Labels[labels.LabelKeyReleaseLineComponentUID]
}

// Pods resolves a peer address to its pod. An address proves only the caller's network position.
type Pods struct {
	client   kubernetes.Interface
	informer cache.SharedIndexInformer

	mu     sync.Mutex
	misses map[netip.Addr]time.Time

	live    singleflight.Group
	limiter *rate.Limiter
}

func NewPods(client kubernetes.Interface) (*Pods, error) {
	factory := informers.NewSharedInformerFactory(client, 0)
	informer := factory.Core().V1().Pods().Informer()
	if err := informer.SetTransform(stripPod); err != nil {
		return nil, err
	}
	if err := informer.AddIndexers(cache.Indexers{podIPIndex: indexPodIPs}); err != nil {
		return nil, err
	}
	return &Pods{
		client:   client,
		informer: informer,
		misses:   map[netip.Addr]time.Time{},
		limiter:  rate.NewLimiter(liveLookupsPerSecond, liveLookupBurst),
	}, nil
}

func (p *Pods) Run(ctx context.Context) {
	p.informer.RunWithContext(ctx)
}

func (p *Pods) Synced() bool {
	return p.informer.HasSynced()
}

// stripPod keeps only what identity needs, since the cache holds every pod.
func stripPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         pod.Namespace,
			Name:              pod.Name,
			UID:               pod.UID,
			Labels:            pod.Labels,
			DeletionTimestamp: pod.DeletionTimestamp,
			ResourceVersion:   pod.ResourceVersion,
		},
		Spec:   corev1.PodSpec{HostNetwork: pod.Spec.HostNetwork, ServiceAccountName: pod.Spec.ServiceAccountName},
		Status: corev1.PodStatus{Phase: pod.Status.Phase, PodIP: pod.Status.PodIP, PodIPs: pod.Status.PodIPs},
	}, nil
}

func indexPodIPs(obj any) ([]string, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok || !usable(pod) {
		return nil, nil
	}
	ips := make([]string, 0, len(pod.Status.PodIPs))
	for _, ip := range pod.Status.PodIPs {
		if addr, err := netip.ParseAddr(ip.IP); err == nil {
			ips = append(ips, addr.Unmap().String())
		}
	}
	return ips, nil
}

// A finished pod keeps its address after another pod got it, and a host-network pod shares its node's.
func usable(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil && !pod.Spec.HostNetwork
}

// Lookup returns the one running pod with the address.
func (p *Pods) Lookup(ctx context.Context, addr netip.Addr) (*Pod, error) {
	if !p.Synced() {
		return nil, errNotSynced
	}
	addr = addr.Unmap()
	objs, err := p.informer.GetIndexer().ByIndex(podIPIndex, addr.String())
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		// A pod that just started may not be in the cache yet.
		return p.lookupLive(ctx, addr)
	}
	if len(objs) > 1 {
		return nil, errUnknownCaller
	}
	return podOf(objs[0].(*corev1.Pod)), nil
}

func (p *Pods) lookupLive(ctx context.Context, addr netip.Addr) (*Pod, error) {
	p.mu.Lock()
	now := time.Now()
	for a, at := range p.misses {
		if now.Sub(at) > missTTL {
			delete(p.misses, a)
		}
	}
	_, recent := p.misses[addr]
	if !recent {
		// Recorded before the lookup, so calls that arrive during it do not start their own.
		p.misses[addr] = now
	}
	p.mu.Unlock()
	if recent || !p.limiter.Allow() {
		return nil, errUnknownCaller
	}

	found, err, _ := p.live.Do(addr.String(), func() (any, error) {
		// The call that started the lookup may go away while others wait on it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveLookupTimeout)
		defer cancel()
		list, err := p.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
			FieldSelector: "status.podIP=" + addr.String(),
		})
		if err != nil {
			return nil, fmt.Errorf("look up caller pod: %w", err)
		}
		var match *corev1.Pod
		for i := range list.Items {
			if !usable(&list.Items[i]) {
				continue
			}
			if match != nil {
				return nil, errUnknownCaller
			}
			match = &list.Items[i]
		}
		if match == nil {
			return nil, errUnknownCaller
		}
		return podOf(match), nil
	})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	delete(p.misses, addr)
	p.mu.Unlock()
	return found.(*Pod), nil
}

func (p *Pods) ByName(ctx context.Context, namespace, name, uid string) (*Pod, error) {
	if obj, ok, err := p.informer.GetIndexer().GetByKey(namespace + "/" + name); err == nil && ok {
		if pod := obj.(*corev1.Pod); string(pod.UID) == uid {
			return podOf(pod), nil
		}
	}
	if !p.limiter.Allow() {
		return nil, errors.New("too many pod lookups are in progress")
	}
	ctx, cancel := context.WithTimeout(ctx, liveLookupTimeout)
	defer cancel()
	pod, err := p.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && string(pod.UID) != uid) {
		return nil, errUnknownCaller
	}
	if err != nil {
		return nil, fmt.Errorf("look up caller pod: %w", err)
	}
	return podOf(pod), nil
}

func podOf(pod *corev1.Pod) *Pod {
	return &Pod{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID),
		ServiceAccount: pod.Spec.ServiceAccountName, Labels: pod.Labels}
}

// EgressGateway says which pods are Substrate's egress gateway, whose calls come from actors.
type EgressGateway struct {
	Namespace string
	Selector  k8slabels.Selector
}

func (e EgressGateway) matches(pod *Pod) bool {
	return pod.Namespace == e.Namespace && e.Selector.Matches(k8slabels.Set(pod.Labels))
}
