// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openchoreo/openchoreo/internal/ateor/gateway"
	"github.com/openchoreo/openchoreo/internal/ateor/store"
	"github.com/openchoreo/openchoreo/internal/ateor/substrate"
)

// postgresDSNEnv holds the connection string, kept off the command line.
const postgresDSNEnv = "ATEOR_POSTGRES_DSN"

type options struct {
	listen, health    string
	admin             string
	adminAudience     string
	adminUser         string
	componentAudience string
	api               substrate.Config
	router, issuer    string
	egressSelector    string
	cfg               gateway.Config
}

func main() {
	var o options
	flag.StringVar(&o.listen, "listen-address", ":8080", "Address callers are served on.")
	flag.StringVar(&o.health, "health-address", ":8081", "Address the health probes are served on.")
	flag.StringVar(&o.admin, "admin-address", ":8082", "Address the management endpoints are served on.")
	flag.StringVar(&o.adminAudience, "admin-audience", "ateor-gateway",
		"Audience a token must be issued for to use the management endpoints.")
	flag.StringVar(&o.adminUser, "admin-user", "",
		"The one identity admitted to the management endpoints, as in system:serviceaccount:<namespace>:<name>. "+
			"They are not served when empty.")
	flag.StringVar(&o.componentAudience, "component-audience", "ateor-gateway/component",
		"Audience a component's ServiceAccount token must be issued for to start and manage sessions.")
	flag.StringVar(&o.api.Endpoint, "substrate-api", "api.ate-system.svc:443", "Address of Agent Substrate's API.")
	flag.StringVar(&o.api.CAFile, "substrate-ca-file", "", "CA bundle Agent Substrate's certificates are checked against.")
	flag.StringVar(&o.api.ClientCertFile, "substrate-client-cert-file", "",
		"Pod certificate bundle to sign in to Agent Substrate's API and router with.")
	flag.StringVar(&o.router, "substrate-router", "https://atenet-router.ate-system.svc:443", "URL of Agent Substrate's router.")
	flag.StringVar(&o.issuer, "actor-token-issuer", "https://idp.ate-system.svc", "Issuer of actor tokens.")
	flag.StringVar(&o.cfg.CallAudience, "call-audience", "ateor-gateway/call",
		"Audience of the token on an agent's call to another agent.")
	flag.StringVar(&o.cfg.SessionAudience, "session-audience", "ateor-gateway/session",
		"Audience of the token on an agent's call about its own session.")
	flag.StringVar(&o.cfg.Egress.Namespace, "egress-gateway-namespace", "ate-system",
		"Namespace of Agent Substrate's egress gateway.")
	flag.StringVar(&o.egressSelector, "egress-gateway-selector", "app=atenet-egress",
		"Label selector of Agent Substrate's egress gateway pods.")
	flag.StringVar(&o.cfg.SelfHost, "self-host", "", "The gateway's own Service name, as agents reach it.")
	flag.StringVar(&o.cfg.ClusterDomain, "cluster-domain", "cluster.local", "The cluster's DNS domain.")
	flag.StringVar(&o.cfg.CredentialProvider, "credential-provider", "k8s.io/default",
		"Host and class of the credential provider that serves Kubernetes Secrets.")
	flag.StringVar(&o.cfg.ReplicaID, "replica-id", os.Getenv("HOSTNAME"), "Name of this replica.")
	flag.DurationVar(&o.cfg.ClaimTTL, "claim-ttl", 3*time.Minute, "How long one operation may hold a session.")
	flag.DurationVar(&o.cfg.CreateTimeout, "create-timeout", time.Minute, "How long creating or deleting a session may take.")
	flag.DurationVar(&o.cfg.SuspendTimeout, "suspend-timeout", 2*time.Minute, "How long a suspend or a wake may take.")
	flag.DurationVar(&o.cfg.SleepInterval, "sleep-interval", 10*time.Second, "How often idle sessions are looked for.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(o, logger); err != nil {
		logger.Error("ateor-gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(o options, logger *slog.Logger) error {
	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		return errors.New(postgresDSNEnv + " is not set")
	}
	if o.cfg.ReplicaID == "" {
		return errors.New("--replica-id is required")
	}
	if o.cfg.SelfHost != strings.ToLower(o.cfg.SelfHost) || len(validation.IsDNS1123Subdomain(o.cfg.SelfHost)) != 0 {
		return fmt.Errorf("--self-host %q must be a lowercase DNS name with no port", o.cfg.SelfHost)
	}
	if o.cfg.ClaimTTL <= o.cfg.SuspendTimeout || o.cfg.ClaimTTL <= o.cfg.CreateTimeout {
		return errors.New("--claim-ttl must be longer than --suspend-timeout and --create-timeout")
	}
	router, err := url.Parse(o.router)
	if err != nil || router.Scheme != "https" || router.Host == "" {
		return fmt.Errorf("--substrate-router %q must be an https URL", o.router)
	}
	o.cfg.Router = router
	selector, err := k8slabels.Parse(o.egressSelector)
	if err != nil || selector.Empty() {
		return fmt.Errorf("--egress-gateway-selector %q must select the egress gateway's pods", o.egressSelector)
	}
	o.cfg.Egress.Selector = selector

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	ate, err := substrate.Dial(o.api)
	if err != nil {
		return err
	}
	defer ate.Close()

	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	// The client's default of 5 calls a second is too few when many components sign in after a restart.
	kubeConfig.QPS, kubeConfig.Burst = 50, 100
	kube, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return err
	}
	pods, err := gateway.NewPods(kube)
	if err != nil {
		return err
	}
	callerTokens, err := gateway.NewCallerTokens(kube.AuthenticationV1().TokenReviews(), pods, o.componentAudience, logger)
	if err != nil {
		return err
	}
	go pods.Run(ctx)

	routerTLS, err := substrate.TLSConfig(o.api.CAFile, o.api.ClientCertFile, router.Hostname())
	if err != nil {
		return err
	}
	issuer, err := url.Parse(o.issuer)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" {
		return fmt.Errorf("--actor-token-issuer %q must be an https URL", o.issuer)
	}
	issuerTLS, err := substrate.TLSConfig(o.api.CAFile, "", issuer.Hostname())
	if err != nil {
		return err
	}
	tokens := gateway.NewTokenVerifier(o.issuer, &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: issuerTLS},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	})

	gw := gateway.New(o.cfg, db, ate, pods, callerTokens, tokens, routerTransport(routerTLS, true), routerTransport(routerTLS, false), logger)
	go gw.Run(ctx)

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	callers := &http.Server{
		Addr:              o.listen,
		Handler:           gw,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := gw.Ready(r.Context()); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	health := &http.Server{Addr: o.health, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	servers := []*http.Server{callers, health}
	if o.adminUser != "" {
		auth, err := gateway.NewAdminAuth(kube.AuthenticationV1().TokenReviews(), pods, o.adminAudience, o.adminUser, logger)
		if err != nil {
			return err
		}
		servers = append(servers, &http.Server{
			Addr:              o.admin,
			Handler:           gw.AdminHandler(auth),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
		})
	}

	errs := make(chan error, len(servers))
	for _, server := range servers {
		go func() {
			if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	logger.Info("Starting ateor-gateway", "listen", o.listen, "replica", o.cfg.ReplicaID)

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	// Each listener drains by itself, so a slow management call cannot use up the callers' time.
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var draining sync.WaitGroup
	for _, server := range servers {
		draining.Add(1)
		go func() {
			defer draining.Done()
			_ = server.Shutdown(shutdown)
		}()
	}
	draining.Wait()
	return nil
}

// Calls that switch protocols, such as WebSocket, need HTTP/1.1.
func routerTransport(base *tls.Config, http2 bool) *http.Transport {
	t := &http.Transport{
		// Without a dial timeout a router that is down holds every call until its caller gives up.
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     base.Clone(),
		ForceAttemptHTTP2:   http2,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if !http2 {
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return t
}
