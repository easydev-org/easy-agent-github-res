// github-res is the local github-proxy + ARP GitHub resource service.
//
// It exposes:
//   - local GitHub-compatible REST subset under /api/v3 (for lgh)
//   - Git Smart HTTP at /<owner>/<repo>.git
//   - admin API under /admin (accounts/subaccounts/repos/events)
//   - ARP resource service over NATS (github.repo/branch/pr types)
//
// Storage: bare git repositories under <dir>/repos/<owner>/<repo>.git and
// SQLite metadata in <dir>/proxy.db. Workflow runs are NOT executed locally:
// an outbound worker dispatches them to real GitHub Actions when a GitHub
// token is configured, and caches run/job/log state locally. lgh only reads
// the local cache.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-github-res/internal/proxy"
	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
	"github.com/nats-io/nats.go"
)

func main() {
	var (
		dir            = flag.String("dir", ".", "data directory (repos/ + proxy.db + logs/)")
		addr           = flag.String("addr", "127.0.0.1:8095", "proxy HTTP listen address")
		host           = flag.String("host", "http://127.0.0.1:8095", "advertised base URL for clone/html URLs")
		adminToken     = flag.String("admin-token", envOr("GITHUB_PROXY_ADMIN_TOKEN", ""), "admin API token (X-Admin-Token); env GITHUB_PROXY_ADMIN_TOKEN")
		adminTokenFile = flag.String("admin-token-file", "", "read the admin API token from this file (takes precedence over -admin-token)")
		ghTokenFile    = flag.String("github-token-file", "", "read the fallback GitHub token from this file (takes precedence over -github-token)")
		ghToken        = flag.String("github-token", "", "fallback GitHub token for outbound worker (also per account via admin API)")
		ghAPI          = flag.String("github-api", "https://api.github.com", "GitHub REST base for outbound worker")
		ghProxy        = flag.String("github-proxy", "", "HTTP(S) proxy URL for outbound GitHub traffic, e.g. http://mihomo.infra.svc:7890 (default: HTTPS_PROXY/HTTP_PROXY env)")
		natsURL        = flag.String("nats", "nats://127.0.0.1:4222", "NATS URL for ARP resource service (empty = ARP disabled)")
		poll           = flag.Duration("poll", 15*time.Second, "ARP poller interval")
		runPoll        = flag.Duration("run-poll", 800*time.Millisecond, "run_action polling interval")
		syncPoll       = flag.Duration("sync-poll", 5*time.Second, "outbound GitHub sync interval")
		worker         = flag.Bool("worker", true, "enable outbound GitHub worker (no-op without token)")
		seed           = flag.String("seed", "", "dev: seed repos as 'owner/name:default_branch:protected,protected;...'")
		tlsCert        = flag.String("tls-cert", "", "TLS certificate file (enables HTTPS; required by real gh CLI which only speaks https for enterprise hosts)")
		tlsKey         = flag.String("tls-key", "", "TLS private key file")
	)
	flag.Parse()
	arp.WatchParentDeath()
	if *adminTokenFile != "" {
		b, err := os.ReadFile(*adminTokenFile)
		if err != nil {
			slog.Error("read admin token file", "err", err)
			os.Exit(1)
		}
		*adminToken = strings.TrimSpace(string(b))
	}
	if *ghTokenFile != "" {
		b, err := os.ReadFile(*ghTokenFile)
		if err != nil {
			slog.Error("read github token file", "err", err)
			os.Exit(1)
		}
		*ghToken = strings.TrimSpace(string(b))
	}
	if *adminToken == "" {
		slog.Warn("admin API is UNAUTHENTICATED: set -admin-token / GITHUB_PROXY_ADMIN_TOKEN in production")
	}

	st, err := proxy.Open(*dir)
	if err != nil {
		slog.Error("open store", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	for _, spec := range strings.Split(*seed, ";") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		parts := strings.Split(spec, ":")
		if len(parts) < 2 {
			continue
		}
		on := strings.SplitN(parts[0], "/", 2)
		if len(on) != 2 {
			continue
		}
		var prot []string
		if len(parts) >= 3 {
			for _, p := range strings.Split(parts[2], ",") {
				if p = strings.TrimSpace(p); p != "" {
					prot = append(prot, p)
				}
			}
		}
		if err := st.Seed(on[0], on[1], parts[1], "", prot...); err != nil {
			slog.Warn("seed failed", "repo", parts[0], "err", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Graceful shutdown on SIGTERM/SIGINT (Kubernetes sends SIGTERM).
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-sigCh
		slog.Info("shutting down", "signal", sig.String())
		cancel()
	}()

	srv := proxy.NewServer(st, *adminToken, *host)
	httpSrv := &http.Server{Addr: *addr, Handler: srv.Handler()}
	go func() {
		slog.Info("github-proxy listening", "addr", *addr, "host", *host, "dir", *dir)
		var err error
		if *tlsCert != "" && *tlsKey != "" {
			err = httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			err = httpSrv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			slog.Error("http server", "err", err)
			os.Exit(1)
		}
	}()

	// The outbound GitHub client is shared by the worker and read-through
	// mirroring/search. It is always created so mirroring works even when the
	// background worker loop is disabled.
	out := proxy.NewOutbound(proxy.WorkerOptions{Token: *ghToken, APIBase: *ghAPI, Proxy: *ghProxy, Log: slog.Default()})
	srv.SetOutbound(out)
	if *worker {
		w := proxy.NewWorkerWithOutbound(st, out, *syncPoll, slog.Default())
		go w.Run(ctx)
	}

	if *natsURL != "" {
		nc, err := nats.Connect(*natsURL, nats.Name("arp:"+githubres.ServiceID))
		if err != nil {
			slog.Warn("nats connect failed; ARP service disabled", "err", err)
		} else {
			defer nc.Close()
			svc := githubres.New(githubres.Options{Backend: proxy.NewBackend(st), PollEvery: *poll, RunPoll: *runPoll})
			accts := proxy.NewARPAccountStore(st)
			as := arp.NewServer(svc.ARP(), arp.Options{NATSConn: nc, AccountStore: accts})
			svc.SetNotifier(func(c context.Context, rt, rid, evType string, payload any) error {
				return as.NotifyEvent(c, rt, rid, evType, payload)
			})
			// Unified event dispatch: tail the persistent events table and publish
			// each new event to ARP. Every write path (REST/GraphQL/hooks/ARP)
			// records into that table; the poller does too. Exactly one delivery
			// path, no duplicates.
			// Account model: the SDK fills account_ids from the AccountStore
			// (every account holding the target resource); when the event target
			// carries a role filter (repo-level events), restrict delivery to the
			// accounts whose role on that resource is in the event's role set.
			disp := proxy.NewEventDispatcher(st, func(c context.Context, rt, rid, evType string, payload any, roles []string) error {
				targets := accts.AccountsForResourceWithRoles(rt, rid, roles)
				if len(targets) == 0 {
					return nil // nobody holds it with a matching role; keep the audit row only
				}
				return as.NotifyEvent(c, rt, rid, evType, payload, targets...)
			}, 500*time.Millisecond, slog.Default())
			st.EventsWaker = disp.Wake
			disp.Start(ctx)
			defer disp.Stop()
			svc.PollerStart(ctx)
			go func() {
				if err := as.Run(ctx); err != nil {
					slog.Error("arp run", "err", err)
				}
			}()
			slog.Info("github-res ARP registered", "nats", *natsURL)
		}
	}

	<-ctx.Done()
	shutdownCtx, cf := context.WithTimeout(context.Background(), 10*time.Second)
	defer cf()
	_ = httpSrv.Shutdown(shutdownCtx)
	slog.Info("github-proxy stopped")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
