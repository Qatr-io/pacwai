// pacwai — Platform Agent Control Workspace AI.
//
// Single binary: REST API + embedded console, migrations at startup.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Qatr-io/pacwai/internal/api"
	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/console"
	"github.com/Qatr-io/pacwai/internal/db"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
	"github.com/Qatr-io/pacwai/internal/scheduler"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)

	if err := run(); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	pool, err := db.Open(ctx, cfg.DBURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := migrate.Run(ctx, pool); err != nil {
		return err
	}

	svc := org.New(pool)
	dom, err := domain.New(pool, cfg.SecretKey)
	if err != nil {
		return err
	}
	if err := dom.SetAIProxyConfig(cfg.AIProxyEnabled, cfg.AIProxyURL); err != nil {
		return err
	}
	sessions := auth.NewSessions(cfg.SecretKey, cfg.SessionTTL)
	authenticator := auth.NewAuthenticator(sessions, svc.LookupPAT)
	handler := api.New(pool, svc, dom, authenticator, sessions, cfg)
	if err := handler.ConfigureAIProxy(dom, cfg); err != nil {
		return err
	}

	// S5-a async runner seam (Start/Poll) + per-run deadline.
	// PACWAI_RUNNER_MODE selects the runner (config.Load validated it):
	// "mock" (default — the in-process deterministic CI/smoke/dev mode)
	// or "k8s" (S5-c: one namespace + pod per run behind a run-scoped
	// GSA). The k8s path fails fast here if the cluster is unreachable —
	// a silent mock fallback would mislabel every run's provenance.
	switch cfg.RunnerMode {
	case "k8s":
		clientset, restConfig, err := k8sClientsetWithConfig()
		if err != nil {
			return err
		}
		// Ping before serving: a misconfigured kubeconfig must not
		// surface as runs that never leave 'preparing'.
		if _, err := clientset.Discovery().ServerVersion(); err != nil {
			return fmt.Errorf("PACWAI_RUNNER_MODE=k8s but the cluster is unreachable: %w", err)
		}
		// Egress sanity (review M-3): a config whose API URL is not inside
		// an allowed egress CIDR produces pods that can never report —
		// every run would silently burn its deadline. Warn, never fatal
		// (DNS may be transiently unavailable; the operator may have a
		// reason we cannot see).
		warnAPIEgress(cfg)
		// *domain.Service satisfies runner.RunStore (asserted at compile
		// time in domain/runstore.go) — the run row carries everything
		// the runner needs across restarts.
		dom.SetRunner(runner.NewK8s(clientset, auth.NewGSAMinter(cfg.SecretKey), dom, runner.K8sConfig{
			NamespacePrefix: cfg.K8sNamespacePrefix,
			PrepareImage:    cfg.K8sPrepareImage,
			AgentImage:      cfg.K8sAgentImage,
			EgressCIDRs:     cfg.K8sEgressCIDRs,
			APIURL:          cfg.K8sAPIURL,
			StubEmitSecret:  cfg.K8sStubEmitSecret,
		}))
		// S11a-ii: interactive sessions run as their own workspace pods in
		// the same per-workspace namespace (same prefix + egress policy).
		// B2 (spec s10a-b2 §3) adds the session IDE's ingress boundary: the
		// peer is this release's own server pods, the CIDRs are extra explicit
		// peers for an out-of-cluster control plane. S11b uses the same runner
		// for lifecycle and pods/exec workspace operations.
		sessionRunner := runner.NewK8sSessionWithConfig(clientset, restConfig, runner.SessionConfig{
			NamespacePrefix:     cfg.K8sNamespacePrefix,
			SessionImage:        cfg.K8sSessionImage,
			RunEgressCIDRs:      cfg.K8sEgressCIDRs,
			SessionEgressCIDRs:  cfg.K8sSessionEgressCIDRs,
			SessionPort:         cfg.K8sSessionPort,
			SessionIngressPeer:  sessionIngressPeer(cfg),
			SessionIngressCIDRs: cfg.K8sSessionIngressCIDRs,
		})
		dom.SetSessionRunner(sessionRunner)
		dom.SetSessionWorkspaceRunner(sessionRunner)
	default: // "mock" — unchanged default; smoke/dev need no cluster.
		dom.SetRunner(runner.NewMock())
		sessionRunner := runner.NewMockSession()
		dom.SetSessionRunner(sessionRunner)
		dom.SetSessionWorkspaceRunner(sessionRunner)
	}
	dom.SetRunTimeout(cfg.RunTimeout)

	// RootHandler, not http.ServeMux: ServeMux cleans and redirects a request
	// path before routing it, so an encoded IDE traversal would be rewritten
	// into a different route before the proxy ever saw it. RootHandler
	// dispatches /api on the original path and lets the console take
	// everything else, leaving traversal rejection to the proxy itself.
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.RootHandler(handler.Routes(), console.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.HTTPAddr)
		errCh <- srv.ListenAndServe()
	}()

	// Background scheduler (M2 S3+S4): routines, timeout sweep, engine
	// tick. *domain.Service implements scheduler.Orchestrator via Tick
	// (structural typing; no adapter).
	go scheduler.New(dom, cfg.SchedulerInterval, dom).Start(ctx)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// sessionIngressPeer builds the runner's IDE ingress peer from the three
// PACWAI_K8S_SESSION_PEER_* settings — Helm renders the release namespace, the
// chart name and the release name into them (spec s10a-b2 §3). A nil peer means
// "nothing is allowed in": the runner reconciles an ingress-only deny-all for
// the session pods, which is the honest answer for a deployment that has not
// wired the proxy yet.
//
// config.Load already rejects a PARTIALLY set peer in k8s mode (all three or
// none), so this only ever sees a complete peer or none at all. The check stays
// explicit because the peer renders as ONE selector carrying a namespace and a
// pod label set — a half-built peer cannot be expressed, and must not be.
func sessionIngressPeer(cfg *config.Config) *runner.SessionIngressPeer {
	if cfg.K8sSessionPeerNamespace == "" || cfg.K8sSessionPeerName == "" || cfg.K8sSessionPeerInstance == "" {
		return nil
	}
	return &runner.SessionIngressPeer{
		Namespace: cfg.K8sSessionPeerNamespace,
		Name:      cfg.K8sSessionPeerName,
		Instance:  cfg.K8sSessionPeerInstance,
	}
}

// warnAPIEgress best-effort checks that PACWAI_K8S_API_URL is reachable
// through the configured egress CIDRs (the NetworkPolicy gates the pod's
// report path). Warnings only — startup must not die on a DNS hiccup.
func warnAPIEgress(cfg *config.Config) {
	if len(cfg.K8sEgressCIDRs) == 0 {
		slog.Warn("PACWAI_K8S_EGRESS_CIDRS is empty: agent pods can only reach DNS — the API URL is likely unreachable and runs will time out at their deadline",
			"api_url", cfg.K8sAPIURL)
		return
	}
	u, err := url.Parse(cfg.K8sAPIURL)
	if err != nil {
		slog.Warn("PACWAI_K8S_API_URL is not a valid URL — skipping the egress reachability check", "err", err)
		return
	}
	host := u.Hostname()
	ips, err := net.LookupHost(host)
	if err != nil {
		slog.Warn("could not resolve the PACWAI_K8S_API_URL host for the egress check — skipping", "host", host, "err", err)
		return
	}
	for _, raw := range ips {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			continue
		}
		for _, c := range cfg.K8sEgressCIDRs {
			if p, err := netip.ParsePrefix(c); err == nil && p.Contains(ip) {
				return // at least one resolved address is inside an allowed CIDR
			}
		}
	}
	slog.Warn("PACWAI_K8S_API_URL resolves outside every PACWAI_K8S_EGRESS_CIDR — agent pods may be unable to report and runs may time out",
		"api_url", cfg.K8sAPIURL)
}

// k8sClientset builds the Kubernetes clientset for PACWAI_RUNNER_MODE=k8s:
// in-cluster service-account config first, falling back to the user's
// kubeconfig for local development — KUBECONFIG (a list, like kubectl)
// first, then ~/.kube/config.
func k8sClientset() (kubernetes.Interface, error) {
	clientset, _, err := k8sClientsetWithConfig()
	return clientset, err
}

// k8sClientsetWithConfig retains the REST config as well as the clientset:
// S11b workspace operations need it for Kubernetes pods/exec streams. Both
// consumers therefore use exactly the same cluster credentials and endpoint.
func k8sClientsetWithConfig() (kubernetes.Interface, *rest.Config, error) {
	rc, err := rest.InClusterConfig()
	if err != nil {
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules, &clientcmd.ConfigOverrides{})
		rc, err = cc.ClientConfig()
		if err != nil {
			return nil, nil, fmt.Errorf("PACWAI_RUNNER_MODE=k8s: no in-cluster config and no usable kubeconfig: %w", err)
		}
	}
	clientset, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, nil, fmt.Errorf("PACWAI_RUNNER_MODE=k8s: build clientset: %w", err)
	}
	return clientset, rc, nil
}
