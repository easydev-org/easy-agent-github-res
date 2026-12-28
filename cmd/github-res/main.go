// github-res is the GitHub repository resource service (ARP over NATS).
// Dev default uses an in-memory fake GitHub backend (seed via flags or HTTP);
// -github-token mode (not implemented in prototype) would use the real API.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
	"github.com/nats-io/nats.go"
)

func main() {
	var (
		addr     = flag.String("addr", ":8091", "admin/debug HTTP address")
		natsURL  = flag.String("nats", "nats://127.0.0.1:4222", "NATS URL (dev: core's embedded NATS)")
		poll     = flag.Duration("poll", 2*time.Second, "poller interval for protected branches/tags/branches/PRs/actions")
		runPoll  = flag.Duration("run-poll", 400*time.Millisecond, "run_action polling interval")
		fakeRepo = flag.String("seed", "", "dev: seed fake repos, e.g. 'easydev-org/easy-agent:main:main,release/*'")
		runDelay = flag.Duration("run-delay", 1500*time.Millisecond, "dev: fake action run duration")
	)
	flag.Parse()
	// Lifetime: if started by the launcher, die (with the whole process group)
	// when the launcher exits.
	arp.WatchParentDeath()
	fake := githubres.NewFake()
	fake.SetRunDelay(*runDelay)
	// seed repos: "owner/name:default_branch:protected,protected"
	for _, spec := range strings.Split(*fakeRepo, ";") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		parts := strings.Split(spec, ":")
		if len(parts) < 3 {
			continue
		}
		on := strings.SplitN(parts[0], "/", 2)
		if len(on) != 2 {
			continue
		}
		var prot []string
		for _, p := range strings.Split(parts[2], ",") {
			if p = strings.TrimSpace(p); p != "" {
				prot = append(prot, p)
			}
		}
		fake.Seed(on[0], on[1], parts[1], prot...)
	}
	svc := githubres.New(githubres.Options{Backend: fake, PollEvery: *poll, RunPoll: *runPoll})
	// seed helper for dev
	nc, err := nats.Connect(*natsURL, nats.Name("arp:"+githubres.ServiceID))
	if err != nil {
		slog.Error("nats connect", "err", err)
		os.Exit(1)
	}
	accts := arp.NewMemoryAccountStore()
	srv := arp.NewServer(svc.ARP(), arp.Options{NATSConn: nc, AccountStore: accts})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Poller publishes events through the ARP server's event channel.
	// We wire the notifier via a small adapter that uses the SDK server.
	svc.SetNotifier(func(c context.Context, rt, rid, evType string, payload any) error {
		if s := getPublisher(); s != nil {
			return s(c, rt, rid, evType, payload)
		}
		return nil
	})
	// exporter needs server's NotifyEvent -> wrap server in closure below
	pub := func(c context.Context, rt, rid, evType string, payload any) error {
		return srv.NotifyEvent(c, rt, rid, evType, payload)
	}
	setPublisher(pub)
	svc.PollerStart(ctx)
	go gosemover{}.run(ctx, svc, fake, srv)

	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": githubres.ServiceID})
		})
		// dev-only: POST /v1/seed {"owner","name","default_branch","protected":[]}
		mux.HandleFunc("/v1/seed", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Owner         string   `json:"owner"`
				Name          string   `json:"name"`
				DefaultBranch string   `json:"default_branch"`
				Protected     []string `json:"protected"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Owner == "" || req.Name == "" || req.DefaultBranch == "" {
				http.Error(w, "owner/name/default_branch required", 400)
				return
			}
			fake.Seed(req.Owner, req.Name, req.DefaultBranch, req.Protected...)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		})
		// dev-only: POST /v1/mutate {"owner","name","action":"tag","tag":"v1"} or push branch
		mux.HandleFunc("/v1/mutate", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Owner, Name, Action, Branch, Tag, Ref, SHA string
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var err error
			switch req.Action {
			case "tag":
				_, err = fake.CreateTag(req.Owner, req.Name, req.Tag, req.Ref, "")
			case "untag":
				err = fake.DeleteTag(req.Owner, req.Name, req.Tag)
			case "push":
				_, err = fake.PushCommits(req.Owner, req.Name, req.Branch, "external push", nil)
			case "protect":
				fake.Seed(req.Owner, req.Name, "main", req.Branch)
			}
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		})
		slog.Info("github-res admin listening", "addr", *addr)
		_ = http.ListenAndServe(*addr, mux)
	}()

	slog.Info("github-res starting", "nats", *natsURL, "poll", poll.String())
	if err := srv.Run(ctx); err != nil {
		slog.Error("arp run", "err", err)
		os.Exit(1)
	}
}

// simple global publisher indirection for the main wiring
var publisher func(context.Context, string, string, string, any) error

func setPublisher(p func(context.Context, string, string, string, any) error) { publisher = p }
func getPublisher() func(context.Context, string, string, string, any) error  { return publisher }

type gosemover struct{}

func (gosemover) run(ctx context.Context, svc *githubres.Service, fake *githubres.Fake, srv *arp.Server) {
	<-ctx.Done()
	svc.PollerStop()
}
