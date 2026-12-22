package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/jorisdejosselin/fork-keeper/internal/keeper"
	"github.com/jorisdejosselin/fork-keeper/templates"
)

var version = "dev"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	pem, err := os.ReadFile(env("GITHUB_APP_KEY_FILE", "/etc/fork-keeper/github/GITHUB_APP_PRIVATE_KEY"))
	if err != nil {
		return err
	}
	key, err := keeper.ParseKey(pem)
	if err != nil {
		return err
	}
	appID := strings.TrimSpace(os.Getenv("GITHUB_APP_ID"))
	if appID == "" {
		return errors.New("GITHUB_APP_ID is not set")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	s := &keeper.Service{
		GH:               &keeper.GitHub{AppID: appID, Key: key, Org: env("ORG", "joict-forks"), API: env("GITHUB_API", "https://api.github.com"), HTTP: client},
		Log:              log,
		WorkflowRef:      env("WORKFLOW_REF", version),
		WorkflowTemplate: templates.Workflow,
	}
	if tok := os.Getenv("NTFY_TOKEN"); tok != "" {
		s.Ntfy = &keeper.Ntfy{URL: env("NTFY_URL", "https://ntfy.joict.nl"), Topic: env("NTFY_TOPIC", "forks"), Token: tok, HTTP: client}
	}
	if img := os.Getenv("BOT_IMAGE"); img != "" {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return err
		}
		kube, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return err
		}
		s.Pods = kube
		s.Bot = &keeper.Bot{Kube: kube, Namespace: env("BOT_NAMESPACE", "fork-keeper-bots"), Image: img, AgentConfig: env("BOT_CONFIG", "fork-fixer-agent"), LLMSecret: env("BOT_LLM_SECRET", "fork-fixer-litellm"), LLMBase: env("LITELLM_BASE_URL", "http://litellm.ai-stack.svc:4000/v1")}
	}
	tokens, err := keeper.LoadTokens(env("TOKENS_DIR", "/etc/fork-keeper/tokens"))
	if err != nil {
		return err
	}
	every, err := time.ParseDuration(env("WATCH_INTERVAL", "10m"))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			tctx, cancel := context.WithTimeout(ctx, every)
			s.Tick(tctx)
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	srv := &http.Server{Addr: env("LISTEN", ":8080"), Handler: keeper.Handler(s, tokens, version), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("listening", "addr", srv.Addr, "version", version, "bot", s.Bot != nil, "ntfy", s.Ntfy != nil)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
