// Command nudgebee-agent is the in-cluster Kubernetes agent — a Go binary
// that runs inside a customer's K8s cluster and exposes a primitive
// surface (kube reads, observability proxies, mutations, scanners,
// discovery) over a WebSocket connection to the Nudgebee backend.
package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/nudgebee/nudgebee-agent/internal/k8sclient"
	"github.com/nudgebee/nudgebee-agent/pkg/alerts"
	"github.com/nudgebee/nudgebee-agent/pkg/auth"
	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/clickhousedisk"
	"github.com/nudgebee/nudgebee-agent/pkg/config"
	"github.com/nudgebee/nudgebee-agent/pkg/control"
	"github.com/nudgebee/nudgebee-agent/pkg/discovery"
	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
	"github.com/nudgebee/nudgebee-agent/pkg/enrichers"
	"github.com/nudgebee/nudgebee-agent/pkg/grafana"
	"github.com/nudgebee/nudgebee-agent/pkg/k8swatch"
	"github.com/nudgebee/nudgebee-agent/pkg/kube"
	"github.com/nudgebee/nudgebee-agent/pkg/kubestate"
	"github.com/nudgebee/nudgebee-agent/pkg/metrics"
	"github.com/nudgebee/nudgebee-agent/pkg/mutate"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/chronosphere"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/elasticsearch"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/gcp"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/httpproxy"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/jaeger"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/loki"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/pinot"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/prometheus"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/signoz"
	"github.com/nudgebee/nudgebee-agent/pkg/podexec"
	"github.com/nudgebee/nudgebee-agent/pkg/podrunner"
	"github.com/nudgebee/nudgebee-agent/pkg/podshell"
	"github.com/nudgebee/nudgebee-agent/pkg/redact"
	"github.com/nudgebee/nudgebee-agent/pkg/relay"
	"github.com/nudgebee/nudgebee-agent/pkg/relaysig"
	"github.com/nudgebee/nudgebee-agent/pkg/rightsize"
	"github.com/nudgebee/nudgebee-agent/pkg/scanners"
	"github.com/nudgebee/nudgebee-agent/pkg/servicemap"
	"github.com/nudgebee/nudgebee-agent/pkg/svcdiscover"
	"github.com/nudgebee/nudgebee-agent/pkg/tasks"
	"github.com/nudgebee/nudgebee-agent/pkg/telemetry"
	"github.com/nudgebee/nudgebee-agent/pkg/triggers"
	"github.com/nudgebee/nudgebee-agent/pkg/version"
	"github.com/nudgebee/nudgebee-agent/pkg/vmalerthealth"
)

// triggerAdapter bridges pkg/triggers.Engine to alerts.TriggerEngine
// so pkg/alerts doesn't have to import pkg/triggers (which would couple
// two layers that should stay independent — alerts owns wire-shape,
// triggers owns matcher logic).
type triggerAdapter struct{ e *triggers.Engine }

func (a *triggerAdapter) MatchK8sEvent(operation, kind string, obj, oldObj map[string]any) []alerts.MatchedTrigger {
	matches := a.e.Match(triggers.IncomingK8sEvent{
		Operation: operation, Kind: kind, Obj: obj, OldObj: oldObj,
	})
	out := make([]alerts.MatchedTrigger, 0, len(matches))
	for _, m := range matches {
		// Copy ExtraBlocks across the layer boundary. The two slices have
		// the same element shape (open map[string]any) but different
		// declared types, so we re-wrap rather than alias.
		extras := make([]map[string]any, 0, len(m.ExtraBlocks))
		for _, b := range m.ExtraBlocks {
			extras = append(extras, map[string]any(b))
		}
		out = append(out, alerts.MatchedTrigger{
			AggregationKey:     m.Spec.AggregationKey,
			Priority:           m.Spec.Priority,
			FindingType:        m.Spec.FindingType,
			Fingerprint:        m.Fingerprint,
			OccurrenceKey:      m.OccurrenceKey,
			Owner:              alerts.OwnerRef{Name: m.Owner.Name, Kind: m.Owner.Kind},
			SubjectName:        m.SubjectName,
			SubjectNamespace:   m.SubjectNamespace,
			SubjectKind:        m.SubjectKind,
			SubjectNode:        m.SubjectNode,
			SubjectDisplayKind: m.SubjectDisplayKind,
			Unattributed:       m.Unattributed,
			MatcherName:        m.Spec.Name,
			ExtraBlocks:        extras,
		})
	}
	return out
}

func (a *triggerAdapter) HandlesKind(kind string) bool { return a.e.HandlesKind(kind) }

// promDiscoveryInterval is how often the agent re-looks for a Prometheus
// Service when it started without one. Five minutes keeps a freshly installed
// Prometheus usable within a scrape interval or two, at the cost of one
// label-filtered Service LIST per interval until it is found.
const promDiscoveryInterval = 5 * time.Minute

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	logger.Info("nudgebee-agent starting",
		"version", version.Version,
		"commit", version.Commit,
		"build_time", version.BuildTime,
	)

	cfg, err := config.FromEnv()
	if err != nil {
		logger.Error("config error", "err", err)
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	if err := run(ctx, logger, cfg); err != nil && err != context.Canceled {
		logger.Error("agent exited with error", "err", err)
		cancel()
		os.Exit(1)
	}
	cancel()
	logger.Info("nudgebee-agent stopped")
}

func run(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	// When this process started: the runner's own watch sends a create only
	// for objects created after it, as kubewatch did.
	processStart := time.Now()
	handlers := map[string]dispatch.Handler{
		"ping":   dispatch.SimpleHandler(handlePing),
		"echo":   dispatch.SimpleHandler(handleEcho),
		"health": dispatch.SimpleHandler(handleHealth),
	}
	lightActions := map[string]struct{}{
		"ping":   {},
		"echo":   {},
		"health": {},
	}
	// writeLightActions are the light actions that change the cluster. When the
	// agent can verify relay signatures they need a valid one (the validator's
	// SignedOnly); without the key they stay unsigned so the agent keeps
	// working. Add an action here where it is registered as a light action.
	// A rule narrows that to some requests; nil = every request.
	writeLightActions := map[string]auth.SignedRule{}
	// relayOnlyActions run only for a request the relay signed: never a light
	// action, never from the task queue.
	relayOnlyActions := map[string]struct{}{}

	// registerProxy wires a read-only proxy datasource so the backend never
	// gets a 401 "not in light-action allowlist" or 404 "action not
	// registered" for it — even when the datasource isn't configured on THIS
	// agent. The backend selects these actions from per-account integration
	// config (e.g. traces=jaeger-via-agent), independent of the agent's env,
	// so the action names must always be in the allowlist. When the datasource
	// is enabled the real handlers are wired; when it's not, a stub returns a
	// clear "not configured" error instead of failing auth. Same precedent as
	// query_data / api_traces_enricher_v2 below, which register unconditionally
	// so callers see a handled response rather than an auth rejection.
	//
	// `real` is the datasource's own Handlers() map — constructed even when
	// disabled (the constructors are cheap and make no network calls), so the
	// action NAMES always come straight from the package and can't drift.
	// Only read-only proxies go through here; mutations / pod-exec stay out of
	// lightActions and require a valid relay signature. http_proxy_request is
	// the exception: it forwards any method, so non-GET calls are marked as
	// writes below.
	registerProxy := func(datasource string, enabled bool, real map[string]dispatch.Handler) {
		for action, h := range real {
			lightActions[action] = struct{}{}
			if enabled {
				handlers[action] = h
				continue
			}
			// Don't clobber a real handler another subsystem already wired.
			if _, exists := handlers[action]; !exists {
				name := action
				handlers[action] = func(context.Context, map[string]any) (any, error) {
					return nil, fmt.Errorf("%s datasource not configured on this agent (action %q)", datasource, name)
				}
			}
		}
	}

	// Build the K8s client up-front so service-discovery can run before any
	// observability subsystem is wired. If construction fails, we fall back
	// to env-only configuration — the agent still serves whatever URLs are
	// explicitly set. Discovery is opportunistic.
	var (
		typedKube   kubernetes.Interface
		dynamicKube dynamic.Interface
		kubeRestCfg *rest.Config
	)
	if cs, restCfg, err := k8sclient.New(""); err == nil {
		typedKube = cs
		kubeRestCfg = restCfg
		if dyn, derr := dynamic.NewForConfig(restCfg); derr == nil {
			dynamicKube = dyn
		} else {
			logger.Warn("dynamic client build failed — mutate alert-rule CRUD disabled", "err", derr)
		}
	} else {
		logger.Warn("k8s client unavailable — discovery / kube / podexec / scanners / mutate disabled, autodiscovery off", "err", err)
		cfg.DiscoveryEnabled = false
		cfg.KubeEnabled = false
		cfg.PodExecEnabled = false
		cfg.ScannersEnabled = false
		cfg.MutateEnabled = false
		cfg.K8sWatchEnabled = false
	}

	// Identities: in split mode each Kubernetes call runs as the account that
	// matches it (pkg/identity) — reads as the reader, exec as exec, changes as
	// the writer — with tokens the runner mints for them. Legacy mode (a chart
	// that predates split identities) uses the runner's own client everywhere.
	ids, readerReady, err := setupIdentities(ctx, cfg, typedKube, dynamicKube, kubeRestCfg, logger)
	if err != nil {
		return err
	}
	rd := ids.Reader
	ex := identityOrReader(ids, ids.Exec)
	wr := identityOrReader(ids, ids.Writer)
	if !readerReady {
		// Informers that cannot list never sync; do not start them. The
		// identity watcher restarts the agent once the reader passes.
		cfg.DiscoveryEnabled = false
		cfg.K8sWatchEnabled = false
	}

	// Service-discovery: only fills blank URLs, never overrides env. Mirrors
	// the legacy PrometheusDiscovery / AlertManagerDiscovery / GrafanaLokiDiscovery.
	// A 1h cache avoids hammering the API server.
	disc := svcdiscover.New(rd.Typed, "")
	if cfg.PrometheusURL == "" {
		if !cfg.PrometheusDiscoveryEnabled {
			logger.Info("prometheus discovery disabled (PROMETHEUS_DISCOVERY_ENABLED=false); only PROMETHEUS_URL is used")
		} else if u := disc.FindFirst(ctx, svcdiscover.PrometheusSelectors); u != "" {
			cfg.PrometheusURL = u
			logger.Info("prometheus auto-discovered", "url", redact.URL(u))
		}
	}
	if cfg.LokiURL == "" {
		if !cfg.LokiDiscoveryEnabled {
			logger.Info("loki discovery disabled (LOKI_DISCOVERY_ENABLED=false); only LOKI_URL is used")
		} else if u := disc.FindFirst(ctx, svcdiscover.LokiSelectors); u != "" {
			cfg.LokiURL = u
			logger.Info("loki auto-discovered", "url", redact.URL(u))
		}
	}
	if cfg.AlertManagerURL == "" {
		if u := disc.FindFirst(ctx, svcdiscover.AlertManagerSelectors); u != "" {
			cfg.AlertManagerURL = u
			logger.Info("alertmanager auto-discovered", "url", redact.URL(u))
		}
	}
	warnMisparsedCredentials(logger, map[string]string{
		"PROMETHEUS_URL":    cfg.PrometheusURL,
		"LOKI_URL":          cfg.LokiURL,
		"LOKI_RULES_URL":    cfg.LokiRulesURL,
		"ALERTMANAGER_URL":  cfg.AlertManagerURL,
		"ELASTICSEARCH_URL": cfg.ElasticsearchURL,
		"SIGNOZ_URL":        cfg.SignozURL,
		"JAEGER_URL":        cfg.JaegerURL,
		"CHRONOSPHERE_URL":  cfg.ChronosphereURL,
		"PINOT_URL":         cfg.PinotURL,
		"CLICKHOUSE_HOST":   cfg.ClickHouseHost,
	})

	// The client is built whether or not we have a URL yet. Its actions stay
	// registered either way and begin working the moment one is discovered
	// (see the watcher below); until then calls fail with a clear
	// "prometheus: base URL not configured". Gating registration on a URL
	// known at boot is what made a late-installed Prometheus invisible for the
	// life of the process.
	promClient := prometheus.New(cfg.PrometheusURL, nil)
	promClient.ExtraHeaders = config.ParseHeaders(cfg.PrometheusHeaders)
	// Managed-provider auth, same precedence as the legacy
	// generate_prometheus_config: AWS SigV4 → Coralogix token → Azure AD.
	// Plain header/basic auth stays in PROMETHEUS_HEADERS above.
	switch {
	case cfg.AWSAccessKey != "":
		promClient.Auth = prometheus.NewAWSAuth(cfg.AWSAccessKey, cfg.AWSSecretAccessKey, cfg.AWSRegion, cfg.AWSServiceName)
		logger.Info("prometheus auth: AWS SigV4", "service", cfg.AWSServiceName, "region", cfg.AWSRegion)
	case cfg.CoralogixPrometheusToken != "":
		promClient.Auth = prometheus.NewCoralogixAuth(cfg.CoralogixPrometheusToken)
		logger.Info("prometheus auth: Coralogix token")
	case cfg.AzureUseManagedID != "" || cfg.AzureClientSecret != "":
		if a := prometheus.NewAzureAuth(prometheus.AzureAuthConfig{
			UseManagedID:     cfg.AzureUseManagedID,
			ClientID:         cfg.AzureClientID,
			ClientSecret:     cfg.AzureClientSecret,
			TenantID:         cfg.AzureTenantID,
			Resource:         cfg.AzureResource,
			MetadataEndpoint: cfg.AzureMetadataEndpoint,
			TokenEndpoint:    cfg.AzureTokenEndpoint,
		}, nil); a != nil {
			promClient.Auth = a
			logger.Info("prometheus auth: Azure AD")
		} else {
			logger.Warn("prometheus Azure auth requested but AZURE_CLIENT_ID/AZURE_TENANT_ID incomplete — ignoring")
		}
	}
	// With no Prometheus, PromQL can fall back to ClickHouse's Prometheus
	// query API once a probe finds node-agent data there (see the watcher
	// below); ForURL keeps each backend's auth.
	chPromQL := clickhousePromQLURL(cfg)
	// While PromQL goes to ClickHouse, label lookups are answered from the
	// TimeSeries table with SQL (clickhouse_labels.go), and the
	// /prometheus-v2 proxy goes to ClickHouse as the ClickHouse user.
	var chLabels *clickhouseLabels
	var chProxy *clickhouseProxy
	if chPromQL != "" {
		// ClickHouse's PromQL is slower than a Prometheus, so the client
		// waits longer; clickhousePromQLRequests turns the same timeout into
		// each query's max_execution_time. It is set only here, where no
		// Prometheus is configured; one discovered later shares the client.
		promClient.HTTP.Timeout = cfg.ClickHousePromQLTimeout
		chAuth := clickhousePromQLRequests(promClient, chPromQL, cfg.ClickHouseUser, cfg.ClickHousePassword, cfg.ClickHousePromQLMaxMemory)
		chLabels = &clickhouseLabels{
			ch: chclient.New(chclient.Config{
				Host:       cfg.ClickHouseHost,
				Port:       cfg.ClickHousePort,
				User:       cfg.ClickHouseUser,
				Password:   cfg.ClickHousePassword,
				Database:   cfg.ClickHouseDB,
				SSLEnabled: cfg.ClickHouseSSL,
			}),
			cluster:   cfg.TimeSeriesCluster,
			active:    func() bool { return promBackend(promClient, chPromQL) == promBackendClickHouse },
			maxMemory: cfg.ClickHousePromQLMaxMemory,
		}
		chProxy = &clickhouseProxy{labels: chLabels, url: chPromQL, auth: chAuth, http: promClient.HTTP}
	}
	ph := prometheus.Handlers(promClient)
	if chLabels != nil {
		ph["prometheus_label_names"] = chLabels.rawLabelNamesHandler(ph["prometheus_label_names"])
		ph["prometheus_label_values"] = chLabels.rawLabelValuesHandler(ph["prometheus_label_values"])
	}
	maps.Copy(handlers, ph)
	for name := range ph {
		lightActions[name] = struct{}{}
	}
	logger.Info("prometheus actions registered", "url", redact.URL(promClient.URL()), "actions", len(ph))

	// Enrichers: prometheus_enricher / prometheus_queries_enricher
	// produce Finding-shaped responses; api-server's relay.ExecuteAndExtractResponse
	// walks findings[].evidence[].data.
	promQuerier := enrichers.PromClientQuerier(promClient)
	if chLabels != nil {
		promQuerier = clickhouseLabelsQuerier{PromQuerier: promQuerier, labels: chLabels}
	}
	promEnr := enrichers.NewPrometheusEnricherWithQuerier(promQuerier, cfg.AccountID)
	handlers["prometheus_enricher"] = func(ctx context.Context, p map[string]any) (any, error) {
		return promEnr.HandleEnricher(ctx, p)
	}
	handlers["prometheus_queries_enricher"] = func(ctx context.Context, p map[string]any) (any, error) {
		return promEnr.HandleQueriesEnricher(ctx, p)
	}
	// `prometheus_labels` returns label *values* for one
	// label_name in a Finding-wrapped JsonBlock. Overrides the raw passthrough
	// merged in via Handlers(c) above (now exposed under `prometheus_label_names`
	// since /api/v1/labels lists names, not values). All production callers —
	// api-server services/observability/{prometheus,chronosphere}.go and
	// llm/rag-server — send {label_name} and unwrap result_type/data/error.
	handlers["prometheus_labels"] = func(ctx context.Context, p map[string]any) (any, error) {
		return promEnr.HandleLabels(ctx, p)
	}
	lightActions["prometheus_enricher"] = struct{}{}
	lightActions["prometheus_queries_enricher"] = struct{}{}
	lightActions["prometheus_labels"] = struct{}{}

	// application_stats: thin {success,data} shape. Same Prometheus client.
	appStats := enrichers.NewAppStatsEnricher(promClient)
	handlers["application_stats"] = appStats.Handler()
	lightActions["application_stats"] = struct{}{}

	// slo_generator: thin {success,data} shape. Same client.
	sloGen := enrichers.NewSLOEnricher(promClient)
	handlers["slo_generator"] = sloGen.Handler()
	lightActions["slo_generator"] = struct{}{}

	logger.Info("prometheus compat enrichers enabled", "actions", 4)

	// No URL yet: say so loudly rather than leaving it to be inferred from the
	// absence of a "prometheus actions registered" url, and keep looking. Common
	// causes are a Prometheus installed alongside or after the agent (the Service
	// does not exist yet when we look at boot), and migrating from the legacy
	// agent — which read prometheus_url from the Robusta global_config ConfigMap
	// — by bumping only the image tag on the old chart, which never sets the
	// PROMETHEUS_URL env the Go agent reads.
	watchForPrometheus := cfg.PrometheusURL == "" && cfg.PrometheusDiscoveryEnabled
	if promClient.URL() == "" {
		if watchForPrometheus {
			logger.Warn("prometheus not configured: PROMETHEUS_URL is unset and none was autodiscovered at startup; prometheus_* actions, rightsizing, service-map and the Prometheus health badge stay unavailable until one is found",
				"retry_interval", promDiscoveryInterval)
		} else {
			logger.Warn("prometheus not configured: PROMETHEUS_URL is unset and discovery is disabled (PROMETHEUS_DISCOVERY_ENABLED=false); prometheus_* actions, rightsizing, service-map and the Prometheus health badge stay unavailable unless the ClickHouse PromQL fallback takes over")
		}
	}

	// Service map needs the same Prometheus client (queries Coroot eBPF
	// metrics in-cluster). Registered unconditionally; the handlers report
	// the missing URL themselves until one is found.
	smSvc := servicemap.New(promClient, cfg.ClusterName)
	// On the ClickHouse fallback there are no kube_* series: past windows keep
	// taking their inventory from the cache until a Prometheus is discovered.
	smSvc.HasPrometheus = func() bool { return promBackend(promClient, chPromQL) == promBackendPrometheus }
	smSvc.TimeSeriesCluster = cfg.TimeSeriesCluster
	smHandlers := servicemap.Handlers(smSvc, cfg.AccountID)
	maps.Copy(handlers, smHandlers)
	for name := range smHandlers {
		lightActions[name] = struct{}{}
	}
	logger.Info("service_map actions registered", "actions", len(smHandlers))

	if cfg.LokiURL != "" {
		lc := loki.New(cfg.LokiURL, nil)
		lc.ExtraHeaders = config.ParseHeaders(cfg.LokiHeaders)
		lc.Username = cfg.LokiUsername
		lc.Password = cfg.LokiPassword
		lh := loki.Handlers(lc)
		maps.Copy(handlers, lh)
		for name := range lh {
			lightActions[name] = struct{}{}
		}

		// Compat handlers for the same Loki backend. Action names
		// are the ones api-server / playbooks dispatch today; the parameter
		// shape is `query` = raw URL query string.
		compat := enrichers.NewLokiCompat(lc)
		ch := compat.Handlers()
		maps.Copy(handlers, ch)
		for name := range ch {
			lightActions[name] = struct{}{}
		}
		logger.Info("loki enabled", "url", redact.URL(cfg.LokiURL), "actions", len(lh)+len(ch))
	}

	esEnabled := cfg.ElasticsearchEnabled && cfg.ElasticsearchURL != ""
	// Legacy ES client defaults verify_certs=False; skip TLS verification
	// unless ELASTICSEARCH_SSL_VERIFY is set. Only affects https URLs.
	ec := elasticsearch.New(cfg.ElasticsearchURL, esHTTPClient(cfg.ElasticsearchSSLVerify))
	ec.Username = cfg.ElasticsearchUser
	ec.Password = cfg.ElasticsearchPassword
	ec.APIKey = cfg.ElasticsearchAPIKey
	// Custom auth headers (e.g. Logz.io's X-API-TOKEN). Applied on top of
	// APIKey/basic auth, which the client sets first.
	ec.ExtraHeaders = config.ParseHeaders(cfg.ElasticsearchHeaders)
	registerProxy("elasticsearch", esEnabled, elasticsearch.Handlers(ec))
	if esEnabled {
		logger.Info("elasticsearch enabled", "url", redact.URL(cfg.ElasticsearchURL))
	}

	sc := signoz.New(cfg.SignozURL, nil)
	sc.APIKey = cfg.SignozAPIKey
	sc.User = cfg.SignozUser
	sc.Password = cfg.SignozPassword
	registerProxy("signoz", cfg.SignozURL != "", signoz.Handlers(sc))
	if cfg.SignozURL != "" {
		logger.Info("signoz enabled", "url", redact.URL(cfg.SignozURL))
	}

	// Log which single logs provider will be reported to the UI and why —
	// selection is priority-ordered (pinot → es → signoz → loki), so a
	// configured provider can be masked by a higher-priority one (e.g. a stray
	// ELASTICSEARCH_URL hiding SigNoz). Making the winner explicit turns that
	// class of "I configured X but see Y" into a one-line grep.
	if provider, url := selectedLogsProvider(cfg); provider != "" {
		logger.Info("logs provider selected", "provider", provider, "url", redact.URL(url))
	} else {
		logger.Info("logs provider: none configured")
	}

	jc := jaeger.New(cfg.JaegerURL, nil)
	jc.Token = cfg.JaegerToken
	registerProxy("jaeger", cfg.JaegerURL != "", jaeger.Handlers(jc))
	if cfg.JaegerURL != "" {
		logger.Info("jaeger enabled", "url", redact.URL(cfg.JaegerURL))
	}

	cc := chronosphere.New(cfg.ChronosphereURL, nil)
	cc.APIKey = cfg.ChronosphereAPIKey
	registerProxy("chronosphere", cfg.ChronosphereURL != "", chronosphere.Handlers(cc))
	if cfg.ChronosphereURL != "" {
		logger.Info("chronosphere enabled", "url", redact.URL(cfg.ChronosphereURL))
	}

	pc := pinot.New(cfg.PinotURL, nil)
	pc.AuthToken = cfg.PinotAuthToken
	pc.Username = cfg.PinotUsername
	pc.Password = cfg.PinotPassword
	registerProxy("pinot", cfg.PinotURL != "", pinot.Handlers(pc))
	if cfg.PinotURL != "" {
		logger.Info("pinot enabled", "url", redact.URL(cfg.PinotURL))
	}

	targets := config.ParseTargets(cfg.HTTPProxyTargets)
	registerProxy("http_proxy", len(targets) > 0, httpproxy.Handlers(httpproxy.New(targets, nil)))
	writeLightActions["http_proxy_request"] = isWriteHTTPMethod
	if len(targets) > 0 {
		logger.Info("http proxy enabled", "targets", len(targets))
	}

	// GCP needs ADC, so we can't build a live client when disabled; a throwaway
	// HTTP client gives registerProxy the action names (gke_logs / gke_traces)
	// for the stub path without touching credentials.
	gcpEnabled := false
	var gcpClient *gcp.Client
	if cfg.GCPEnabled {
		c, err := gcp.New(ctx)
		if err != nil {
			// Don't fail the whole agent — GCP creds might be missing on this
			// cluster. Log and fall through to the not-configured stubs.
			logger.Warn("gcp disabled: ADC unavailable", "err", err)
		} else {
			gcpClient, gcpEnabled = c, true
		}
	}
	if gcpClient == nil {
		gcpClient = gcp.NewWithHTTP(nil)
	}
	registerProxy("gcp", gcpEnabled, gcp.Handlers(gcpClient, cfg.GCPProjectID))
	if gcpEnabled {
		logger.Info("gcp enabled", "default_project", cfg.GCPProjectID)
	}

	// logs_enricher (Finding-shape) reads pod logs through
	// the typed client. Light-action — log read is non-mutating; no signature
	// required for log reads.
	if typedKube != nil {
		logsEnr := enrichers.NewLogsEnricher(rd.Typed, cfg.AccountID)
		handlers["logs_enricher"] = logsEnr.Handle
		lightActions["logs_enricher"] = struct{}{}
		logger.Info("logs_enricher enabled")
	}

	// query_data: ClickHouse SQL through the legacy wire shape ({success,data}).
	// Registered unconditionally — `query_data` returns an empty
	// QueryResult when CLICKHOUSE_ENABLED=False, it doesn't fail-auth.
	// With clickhouse.enabled=false in the chart the host env is empty;
	// we hand a nil client to QueryData and the handler returns the same
	// empty-result shape. api-server callers see an empty response instead
	// of an "auth rejected" warning.
	var ch *chclient.Client
	if cfg.ClickHouseEnabled && cfg.ClickHouseHost != "" {
		ch = chclient.New(chclient.Config{
			Host:       cfg.ClickHouseHost,
			Port:       cfg.ClickHousePort,
			User:       cfg.ClickHouseUser,
			Password:   cfg.ClickHousePassword,
			Database:   cfg.ClickHouseDB,
			SSLEnabled: cfg.ClickHouseSSL,
		})
		logger.Info("query_data enabled", "host", redact.URL(cfg.ClickHouseHost), "port", cfg.ClickHousePort, "db", cfg.ClickHouseDB)
	} else {
		logger.Info("query_data registered without ClickHouse — returns empty result")
	}
	// query_data runs SQL the backend sends, LLM-written log queries included, so
	// it goes through the read-only user with query limits when the chart
	// provides one. Schema changes, the trace enricher and the service map keep
	// the admin client. The reader's queries past its concurrency cap wait here
	// for a free slot rather than being refused by ClickHouse. A query that has
	// waited readerQueueWait gives up, so a queue that isn't moving doesn't hold
	// its action's dispatcher slot for the whole task timeout.
	queryCh := ch
	if ch != nil && cfg.ClickHouseReaderUser != "" {
		queryCh = chclient.New(chclient.Config{
			Host:          cfg.ClickHouseHost,
			Port:          cfg.ClickHousePort,
			User:          cfg.ClickHouseReaderUser,
			Password:      cfg.ClickHousePassword,
			Database:      cfg.ClickHouseDB,
			SSLEnabled:    cfg.ClickHouseSSL,
			MaxConcurrent: cfg.ClickHouseReaderMaxConcurrentQueries,
			MaxQueueWait:  readerQueueWait,
		})
		logger.Info("query_data uses the read-only ClickHouse user", "user", cfg.ClickHouseReaderUser,
			"max_concurrent_queries", cfg.ClickHouseReaderMaxConcurrentQueries)
	}
	handlers["query_data"] = enrichers.QueryData(queryCh)
	lightActions["query_data"] = struct{}{}

	// The service map can read its eBPF metrics from the same ClickHouse; the
	// source stays prometheus unless SERVICE_MAP_SOURCE says otherwise.
	smSource, ok := servicemap.ParseSource(cfg.ServiceMapSource)
	if !ok {
		logger.Warn("unknown SERVICE_MAP_SOURCE; using prometheus", "value", cfg.ServiceMapSource)
	}
	if smSource != servicemap.SourcePrometheus && ch == nil {
		logger.Warn("SERVICE_MAP_SOURCE needs ClickHouse, which is not configured; using prometheus", "value", cfg.ServiceMapSource)
	}
	if typedKube != nil {
		smSvc.NodeAgentCount = nodeAgentCounter(rd.Typed, installNamespace(cfg))
	}
	smSvc.UseClickHouse(ch, smSource, logger)
	smSvc.StartSummary(ctx)
	logger.Info("service map source", "source", string(smSource), "clickhouse", ch != nil)

	// api_traces_enricher_v2: OTel traces query against the same ClickHouse.
	// Same registration semantics as query_data — register unconditionally so
	// callers see an empty result instead of "auth rejected" when CH is off.
	tracesEnr := enrichers.NewAPITracesEnricher(ch, cfg.AccountID)
	handlers["api_traces_enricher_v2"] = tracesEnr.Handler()
	lightActions["api_traces_enricher_v2"] = struct{}{}

	if cfg.KubeEnabled {
		kc := kube.NewClient(rd.Dynamic, rd.Typed)
		kc.MaxResultBytes = cfg.GetResourceMaxBytes
		kc.SetUnscopedListLimit(cfg.GetResourceUnscopedConcurrency)
		// AllowWrite lifts the read-only verb allowlist; gated by the chart's
		// runner.enableWritePermissions, which also grants the write RBAC.
		kx := &kube.KubectlExecutor{AllowWrite: cfg.KubectlAllowWrite} // uses kubectl on PATH
		if ids.Split {
			// Each kubectl command runs with its own short-lived kubeconfig
			// for the reader or the writer, never the runner's credential.
			kx.Credentials = kubectlCredentials(ids, kubeRestCfg, installNamespace(cfg))
		}
		kh := kube.Handlers(kc, kx, cfg.AccountID)
		maps.Copy(handlers, kh)
		for name := range kh {
			// get_resource / get_resource_yaml / list_resource_names are
			// read-only and OK as light-action. kubectl_command_executor is
			// restricted to read verbs by pkg/kube/exec.go UNLESS
			// runner.enableWritePermissions (KUBECTL_ALLOW_WRITE) is set — in
			// which case it accepts mutating verbs over the same unsigned,
			// relay-secret-gated path (same posture as pod_script_run_enricher).
			// The operator enabling write RBAC explicitly opts into that.
			lightActions[name] = struct{}{}
		}
		if cfg.KubectlAllowWrite {
			// Only commands the read-only executor would refuse are writes, so
			// reads through it keep the light-action path.
			writeLightActions["kubectl_command_executor"] = isWriteKubectlCommand
		}
		// Scoped kubectl (runner.scopedIdentities): never a light action and
		// never from the task queue, so only a relay-signed request runs it;
		// registered everywhere so an undeclared name gets a clear refusal.
		handlers[kube.ScopedActionName] = kube.ScopedHandler(scopedKubectl(ids, kubeRestCfg, installNamespace(cfg), cfg.ScopedKubectlDir), cfg.AccountID)
		relayOnlyActions[kube.ScopedActionName] = struct{}{}
		logger.Info("kube primitives enabled", "actions", len(kh), "kubectl_allow_write", cfg.KubectlAllowWrite)

		// list_helm_releases decodes Helm release Secrets here and returns chart
		// metadata only — the release values and manifests stay in the cluster.
		// Needs the cluster-wide secrets list that runner.helmReleaseDiscovery
		// grants; without it the call returns ErrHelmReleaseDiscoveryDisabled,
		// unless the caller passes labels_fallback=true, in which case the
		// releases are derived from object labels instead (source "labels").
		if typedKube != nil {
			handlers["list_helm_releases"] = func(ctx context.Context, p map[string]any) (any, error) {
				ns, _ := p["namespace"].(string)
				rels, err := discovery.ListHelmReleases(ctx, rd.Typed, ns)
				if errors.Is(err, discovery.ErrHelmReleaseDiscoveryDisabled) && truthy(p["labels_fallback"]) {
					rels, err = discovery.ListHelmReleasesFromLabels(ctx, rd.Typed, ns)
				}
				if err != nil {
					return nil, err
				}
				block, err := enrichers.JSONBlock(rels)
				if err != nil {
					return nil, err
				}
				return enrichers.FindingResponse(cfg.AccountID, uuid.Nil, block)
			}
			lightActions["list_helm_releases"] = struct{}{}
		}
	}

	if cfg.ScannersEnabled {
		if cfg.ScriptServiceAccount == "" {
			// A chart older than this image: its SCANNER_SERVICE_ACCOUNT is the
			// runner's own account, so scan Jobs keep the runner's rights.
			logger.Warn("SCRIPT_SERVICE_ACCOUNT is not set (chart older than the image): scan Jobs run as SCANNER_SERVICE_ACCOUNT, which older charts set to the runner's own account; upgrade the chart to run them as the read-only <release>-scanner account",
				"service_account", cfg.ScannerServiceAccount)
		}
		runner := scanners.NewRunner(typedKube, cfg.ScannerNamespace, cfg.ScannerServiceAccount)
		runner.AutoCopyPullSecrets = cfg.ScannerAutoCopyPullSecrets
		if cfg.ScannerNodeAccessImagesSet {
			runner.NodeAccessImages = cfg.ScannerNodeAccessImages
		}
		sh := scanners.Handlers(runner)
		maps.Copy(handlers, sh)
		// The scanner actions are light actions; schedule_k8s_job and
		// delete_k8s_job create and delete Jobs, so they are writes. The
		// agent's hygiene clamps (namespace, BackoffLimit=0, concurrency cap=5,
		// TTL=600s, 5 MiB log cap) apply regardless of caller.
		for name := range sh {
			lightActions[name] = struct{}{}
		}
		writeLightActions["schedule_k8s_job"] = nil
		writeLightActions["delete_k8s_job"] = nil
		// Background cleanup of finished Jobs/pods, independent of the cluster's
		// TTLAfterFinished controller (which may be disabled in customer envs).
		runner.StartReaper(ctx, logger)
		logger.Info("scanners enabled", "namespace", cfg.ScannerNamespace, "actions", len(sh))
	}

	if cfg.PodExecEnabled {
		execer := podexec.New(ex.Typed, ex.Rest)
		// pod_profiler reuses the same gating: it spawns a privileged
		// debugger pod + runs SPDY exec, both of which need the same
		// signing posture as pod_bash_enricher. ProfilerHandler is
		// constructed only when restCfg is available (file-copy needs
		// SPDY); HandlersWithProfiler omits the action otherwise.
		var profiler *podexec.ProfilerHandler
		if kubeRestCfg != nil {
			// The profiler starts a privileged pod: a change.
			profiler = podexec.NewProfilerHandler(wr.Typed, wr.Rest)
			// Lets a request that carries no language resolve one from the
			// node-agent's container_application_type metric — the signal
			// the pod-details UI already uses. The pod_profiler playbook
			// action has no language field at all, so without this every
			// playbook run has to be told what it is profiling.
			if promClient != nil {
				profiler.SetLanguageDetector(promClient)
			}
		}
		ph := podexec.HandlersWithProfiler(execer, profiler)
		maps.Copy(handlers, ph)
		// pod_bash_enricher / pod_profiler run arbitrary commands or spawn
		// privileged pods. NOT light-action — they need a valid relay
		// signature.
		logger.Info("pod-exec enabled", "actions", len(ph))

		// pod_script_run_enricher is gated on the same PodExecEnabled flag
		// but lives in pkg/podrunner (it spawns a fresh pod from an
		// image + sources env vars from a k8s Secret + returns logs as a
		// JsonBlock-wrapped Finding — the wire shape api-server's
		// relay.CommandExecutor, runbook-server, and llm-server all expect).
		// Service account: the chart's <release>-script (cluster reads, no writes),
		// never the runner's own. A request may opt down to no token
		// (cluster_access=none) or, when the chart created one, up to the
		// <release>-script-write (cluster_access=write, signed requests only — see the
		// validator's SignedOnly below).
		scriptSA := cfg.ScriptServiceAccount
		if scriptSA == "" {
			// A chart older than this image sets no SCRIPT_SERVICE_ACCOUNT;
			// keep its behaviour rather than fall to the namespace default.
			scriptSA = cfg.ScannerServiceAccount
			logger.Warn("SCRIPT_SERVICE_ACCOUNT is not set: script pods run as the scanner service account; upgrade the chart to run them as the read-only <release>-script account",
				"service_account", scriptSA)
		}
		runner := podrunner.New(typedKube, cfg.ScannerNamespace, scriptSA, cfg.AccountID)
		runner.WriteServiceAccount = cfg.ScriptWriteServiceAccount
		if ids != nil && ids.Split {
			runner.Scoped = &podrunner.Scoped{
				ServiceAccount: ids.ScopedServiceAccount,
				AllowScripts:   cfg.ScopedScriptIdentities,
				Mint: func(ctx context.Context, name string) error {
					_, err := ids.ScopedToken(ctx, name)
					return err
				},
			}
		}
		rh := podrunner.Handlers(runner)
		maps.Copy(handlers, rh)
		// Script pods as a scoped identity with allowScripts: never a light
		// action and never from the task queue, so only a relay-signed request
		// runs one; registered everywhere so an undeclared name or an identity
		// without allowScripts gets a clear refusal.
		handlers[podrunner.ScopedActionName] = podrunner.ScopedHandler(runner)
		relayOnlyActions[podrunner.ScopedActionName] = struct{}{}
		// By trust posture pod_script_run_enricher belongs with pod_bash_enricher
		// (arbitrary command execution). It is a light action so agents without
		// the relay's public key keep running database connection tests and
		// scripted runbook steps; it is also a write light action, so an agent
		// with the key requires a valid relay signature for it.
		// POD_SCRIPT_RUN_REQUIRE_SIGNATURE requires one even without the key
		// (see the validator's SignedOnly below).
		if !cfg.PodScriptRunRequireSignature {
			lightActions["pod_script_run_enricher"] = struct{}{}
			writeLightActions["pod_script_run_enricher"] = nil
		}
		logger.Info("pod-runner enabled",
			"default_namespace", cfg.ScannerNamespace,
			"service_account", scriptSA,
			"write_service_account", cfg.ScriptWriteServiceAccount,
			"actions", len(rh))
	}

	if cfg.MutateEnabled {
		amHeaders := map[string]string{}
		// AlertManagerHeaders use the same comma-separated env format as Loki/Prom.
		for k, v := range config.ParseHeaders(os.Getenv("ALERTMANAGER_HEADERS")) {
			if len(v) > 0 {
				amHeaders[k] = v[0]
			}
		}
		mut := mutate.New(wr.Typed, cfg.AlertManagerURL, amHeaders)
		mut.SetDynamic(wr.Dynamic) // unlocks PrometheusRule CRUD actions
		if ids.Split {
			// Rules in the agent's own namespace are housekeeping (runner);
			// the Prometheus selector lookup is a read.
			mut.SetIdentityDynamics(dynamicKube, rd.Dynamic)
			mut.SetOwnClient(typedKube)
		}
		// With vmalert the rule actions write rule ConfigMaps, not
		// PrometheusRules.
		mut.SetAlertRulesInConfigMap(cfg.VMAlertEnabled)
		// SPDY exec capability for the rightsize_pvc downsize migration's
		// data-mover pod. Without a REST config the downsize path errors at
		// request time; expansion / replica / volume_delete still work.
		if kubeRestCfg != nil {
			mut.SetExec(podexec.New(wr.Typed, wr.Rest))
		}
		// Required by the legacy alert-rule path.
		installNs := installNamespace(cfg)
		if installNs == "" {
			logger.Warn("install namespace is empty (neither INSTALLATION_NAMESPACE nor SCANNER_NAMESPACE set) — legacy alert-rule actions will error at request time")
		}
		mut.SetNamespace(installNs)
		if cfg.LokiRulesURL != "" {
			lokiRulesHeaders := map[string]string{}
			for k, v := range config.ParseHeaders(os.Getenv("LOKI_RULES_HEADERS")) {
				if len(v) > 0 {
					lokiRulesHeaders[k] = v[0]
				}
			}
			mut.SetLokiRules(cfg.LokiRulesURL, lokiRulesHeaders)
		}
		mh := mutate.Handlers(mut)
		maps.Copy(handlers, mh)
		// Group-D mutations need a valid relay signature and stay out of
		// lightActions. The two PrometheusRule legacy actions are light actions
		// so agents without the relay's public key can still manage alert
		// rules; with the key they need a signature like any write.
		lightActions["create_or_replace_alert_rule"] = struct{}{}
		lightActions["delete_alert_rule"] = struct{}{}
		writeLightActions["create_or_replace_alert_rule"] = nil
		writeLightActions["delete_alert_rule"] = nil
		logger.Info("mutate enabled",
			"alertmanager_url", cfg.AlertManagerURL,
			"alert_rules_in_configmap", cfg.VMAlertEnabled,
			"loki_rules_url", cfg.LokiRulesURL,
			"install_namespace", installNs,
			"actions", len(mh))
	}

	// continuous_rightsizing: samples Prometheus usage and patches workload
	// resource requests/limits (recommend_only skips the patch). Needs both
	// Prometheus (usage) and the dynamic client (read + Update across
	// Deployment/StatefulSet/DaemonSet/ReplicaSet/Rollout). Driven by
	// runbook-server's optimizer over the relay's /request path; a light action
	// like the alert-rule mutations above, and a write when it patches.
	// Skipped when either client is unavailable
	// rather than registered as a fail-auth stub.
	if dynamicKube != nil {
		// typedKube (may be nil) enables zero-downtime in-place pod resize; the
		// rightsizer falls back to the template rollout when it's unavailable or
		// the cluster is < 1.33.
		rs := rightsize.New(promClient, wr.Dynamic, wr.Typed)
		rs.SetReaders(rd.Dynamic, rd.Typed)
		maps.Copy(handlers, rightsize.Handlers(rs))
		lightActions["continuous_rightsizing"] = struct{}{}
		// recommend_only runs read usage and patch nothing.
		writeLightActions["continuous_rightsizing"] = isRightsizingApply
		logger.Info("continuous_rightsizing enabled")
	} else {
		logger.Warn("continuous_rightsizing disabled — needs a dynamic K8s client")
	}

	// rightsizing_resource: applies a backend-computed recommendation (explicit
	// per-container cpu/mem request+limit + correlation annotations) to a
	// workload. Needs only the dynamic client (read + Update across
	// Deployment/StatefulSet/DaemonSet/Rollout/Pod). Delivered via the
	// agent_task poller (pkg/tasks) — a trusted path — so it is a plain handler
	// and is NOT a lightAction (an unsigned WS delivery of a mutation is
	// correctly rejected). Skipped when the dynamic client is unavailable.
	if dynamicKube != nil {
		handlers["rightsizing_resource"] = rightsize.NewApplier(wr.Dynamic).Handle
		logger.Info("rightsizing_resource enabled")
	} else {
		logger.Warn("rightsizing_resource disabled — needs a dynamic K8s client")
	}

	// Read primitives are light actions (no signature needed). Every other
	// action needs a valid relay signature, and so do the write light actions
	// when this agent has the relay's public key.
	validator := &auth.Validator{
		LightActions: lightActions,
	}
	// Relay-signature verification: when the relay's public key is provisioned,
	// a valid relay signature authorizes any action (this is how UI mutations
	// reach native k8s agents). Absent key = relay signatures ignored.
	relayVerifier, err := relaysig.NewVerifier(cfg.RelaySigningPublicKey, logger)
	if err != nil {
		return fmt.Errorf("init relay signature verifier: %w", err)
	}
	validator.RelayVerifier = relayVerifier
	signedOnly := map[string]auth.SignedRule{}
	writesNeedSignature := relayVerifier.Enabled() && cfg.WriteActionsRequireSignature
	switch {
	case writesNeedSignature:
		maps.Copy(signedOnly, writeLightActions)
		logger.Info("write actions require a relay signature", "actions", sortedNames(writeLightActions), "pod_shell_and_http_proxy_writes", true)
	case relayVerifier.Enabled():
		logger.Warn("WRITE_ACTIONS_REQUIRE_SIGNATURE is off: these actions run without a relay signature", "actions", sortedNames(writeLightActions))
	default:
		logger.Warn("RELAY_SIGNING_PUBLIC_KEY is not set: these actions run without a relay signature; set runner.nudgebee.relay_signing_public_key to require one", "actions", sortedNames(writeLightActions))
	}
	// A script that asks for <release>-script-write (cluster_access=write) needs a
	// valid relay signature whatever the switches above say: it runs
	// caller-chosen code with the runner's write rights.
	if cfg.PodExecEnabled && cfg.ScriptWriteServiceAccount != "" {
		// Already present means nil: every request is signed-only already.
		if _, ok := signedOnly["pod_script_run_enricher"]; !ok {
			signedOnly["pod_script_run_enricher"] = podrunner.IsWriteRequest
		}
		if !relayVerifier.Enabled() {
			logger.Warn("SCRIPT_WRITE_SERVICE_ACCOUNT is set but RELAY_SIGNING_PUBLIC_KEY is not; every cluster_access=write script request will be refused")
		}
	}
	if cfg.PodScriptRunRequireSignature {
		signedOnly["pod_script_run_enricher"] = nil
		if !relayVerifier.Enabled() {
			// The backend reaches this action through the relay, so without the
			// relay's key no request gets through.
			logger.Warn("POD_SCRIPT_RUN_REQUIRE_SIGNATURE is on but RELAY_SIGNING_PUBLIC_KEY is not set; every pod_script_run_enricher request will be refused")
		} else {
			logger.Info("pod_script_run_enricher requires a signed request")
		}
	}
	for name := range relayOnlyActions {
		// Whatever refresh_playbook later puts on the light-action list.
		signedOnly[name] = nil
	}
	validator.SignedOnly = signedOnly
	// Pod-shell start/exec, every API-proxy call and Grafana / Prometheus
	// writes follow the same switch.
	validator.SignedMessageWrites = writesNeedSignature

	// refresh_playbook hot-reloads the allowlist from the backend so we can
	// add new actions to a running agent without a customer Helm upgrade.
	// Pre-load the validator's atomic allowlist with the startup-built set so
	// concurrent refresh + Validate calls share one source of truth.
	staticActions := []string{"ping", "echo", "health", "refresh_playbook"}
	refresher := control.New(cfg.BackendEndpoint, cfg.AuthSecretKey, cfg.AccountID, cfg.ClusterName, validator)
	refresher.StaticActions = staticActions
	maps.Copy(handlers, control.Handlers(refresher))
	lightActions["refresh_playbook"] = struct{}{}
	validator.SetLightActions(lightActions)

	// longActions run far past the 180s default when invoked through the
	// trusted agent_task poller — currently only the rightsize_pvc downsize
	// migration (copies volume data via a mover pod). The ceiling stays under
	// the server's 60-min PROCESSING→TIMEOUT reap so a task isn't force-failed
	// mid-flight. Override with LONG_TASK_TIMEOUT_SECONDS.
	// pod_profiler is here because the caller picks the duration (the UI
	// allows up to 600s) and the profiler fans out over every PID in the
	// target's process tree, staggered — a postgres pod with 11 backends
	// blew the 180s default on a 20s profile. The handler bounds itself to
	// the requested duration plus a fixed slack, so this ceiling is only the
	// outer guard rail.
	longActions := map[string]struct{}{"rightsize_pvc": {}, "pod_profiler": {}}
	longTaskTimeout := 50 * time.Minute
	if v := os.Getenv("LONG_TASK_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			longTaskTimeout = time.Duration(n) * time.Second
		} else {
			logger.Warn("invalid LONG_TASK_TIMEOUT_SECONDS, using default", "value", v)
		}
	}

	mreg := metrics.New()
	guardIdentityActions(handlers, ids)
	disp := dispatch.New(dispatch.Config{
		Logger:           logger,
		LongTaskTimeout:  longTaskTimeout,
		LongActions:      longActions,
		RelayOnlyActions: relayOnlyActions,
	}, validator, handlers)
	disp.SetMetrics(mreg)

	// Pod-shell session manager (TerminalRequest WS shape, output_type=Terminal).
	// The relay's interactive-shell handler unmarshals AgentResponse.Data as
	// a string — without this wired up, every shell session 500s on the relay
	// (handlers/ws.go:96). Disabled when the K8s client failed to build.
	// The cleanup goroutine is launched below alongside other long-running
	// loops (after errgroup is built).
	var shellMgr *podshell.Manager
	if typedKube != nil && kubeRestCfg != nil {
		shellMgr = podshell.NewManager(ex.Typed, ex.Rest)
		disp.SetTerminal(&shellTerminalAdapter{m: shellMgr})
		logger.Info("pod_shell enabled")
	}

	// Grafana / API proxy (GrafanaRequest WS shape, output_type=Grafana).
	// Same wire-shape concern as terminal: data must be JSON-stringified.
	grafanaURL := os.Getenv("GRAFANA_URL")
	{
		grafanaUser := os.Getenv("GRAFANA_USERNAME")
		grafanaPass := os.Getenv("GRAFANA_PASSWORD")
		var extraHeaders []string
		if h := os.Getenv("GRAFANA_EXTRA_HEADER"); h != "" {
			extraHeaders = strings.Split(h, ";")
		}
		// Even without GRAFANA_URL, the agent still needs an APIProxy adapter
		// so requests with X-API-Base-URL go through.
		// PROMETHEUS_URL + PROMETHEUS_HEADERS wire the X-NB-Request-Type=
		// Prometheus path the collector's `/prometheus-v2/*` route forwards
		// through (relay-server/pkg/utils/utils.go:77).
		gp := grafana.New(grafanaURL, grafanaUser, grafanaPass, extraHeaders,
			prometheusProxyURL(promClient, chPromQL)(), config.ParseHeaders(cfg.PrometheusHeaders), nil)
		// Read the URL per request rather than pinning the one we had at
		// startup, so the /prometheus-v2/* route works on a Prometheus that
		// only shows up later. Not the ClickHouse fallback: the proxy does not
		// carry the client's authorizer.
		gp.PrometheusURLFn = prometheusProxyURL(promClient, chPromQL)
		disp.SetGrafana(&grafanaAdapter{p: gp, ch: chProxy})
		if grafanaURL != "" {
			logger.Info("grafana proxy enabled", "url", redact.URL(grafanaURL))
		} else {
			logger.Info("api proxy enabled (grafana unset; APIProxy still routed via X-API-Base-URL)")
		}
	}

	agentVersion := version.CurrentVersion()
	client := relay.NewClient(relay.Config{
		URL:           cfg.RelayURL,
		AuthSecretKey: cfg.AuthSecretKey,
		Greeting: relay.Greeting{
			Action:          "auth",
			Version:         agentVersion,
			AgentVersion:    agentVersion,
			AgentCommit:     version.Commit,
			AgentBuildTime:  version.BuildTime,
			ProtocolVersion: version.ProtocolVersion,
		},
		Logger:          logger,
		HandlerPoolSize: cfg.RelayHandlerPoolSize,
		OnShed:          func() { mreg.ForwardShed.WithLabelValues("relay").Inc() },
		OnConnect:       func() { mreg.OnRelayConnected(true) },
		OnDisconnect:    func() { mreg.OnRelayConnected(false) },
		OnReconnect:     mreg.OnRelayReconnect,
	}, disp.Handle)

	logger.Info("starting relay client",
		"url", cfg.RelayURL,
		"account_id", cfg.AccountID,
		"cluster", cfg.ClusterName,
	)

	g, gctx := errgroup.WithContext(ctx)

	// One informer factory for discovery and the runner's own watch (when
	// on), so the objects both read are cached once. With the watch on, the
	// transform keeps the pod template fields the matchers diff.
	// The watch feeds the trigger engine, which runs only with the HTTP
	// listener and a backend to send Findings to. Without them the watch never
	// starts, so the shared cache must not keep whole objects for it.
	if cfg.K8sWatchEnabled && (cfg.HTTPListenAddr == "" || cfg.BackendEndpoint == "") {
		logger.Warn("K8S_WATCH_ENABLED ignored: the trigger engine needs HTTP_LISTEN_ADDR and NUDGEBEE_ENDPOINT")
		cfg.K8sWatchEnabled = false
	}
	var sharedFactory informers.SharedInformerFactory
	if typedKube != nil && (cfg.DiscoveryEnabled || cfg.K8sWatchEnabled) {
		sharedFactory = discovery.NewFactory(rd.Typed, cfg.DiscoveryResync, cfg.K8sWatchEnabled)
	}
	smInventory, ok := servicemap.ParseInventory(cfg.ServiceMapInventory)
	if !ok {
		logger.Warn("unknown SERVICE_MAP_INVENTORY; using prometheus", "value", cfg.ServiceMapInventory)
	}
	if smInventory == servicemap.InventoryKubernetes {
		if sharedFactory == nil {
			logger.Warn("SERVICE_MAP_INVENTORY=kubernetes needs DISCOVERY_ENABLED or K8S_WATCH_ENABLED; using prometheus")
			smInventory = servicemap.InventoryPrometheus
		} else {
			// Asked for before discovery or the k8s watch starts the factory,
			// which then starts these informers too. Not started here:
			// discovery sets watch error handlers, which fail once started.
			smSvc.Kube = servicemap.NewKubeCache(sharedFactory)
		}
	}
	smSvc.Inventory = smInventory
	logger.Info("service map inventory", "inventory", string(smInventory))

	// kube-state-metrics series from the same informers, for the collector to
	// write to ClickHouse's TimeSeries table. Asked for here, before the
	// factory starts, like the service map's cache.
	var kubeStateHandler http.Handler
	if cfg.KubeStateMetricsEnabled {
		if sharedFactory == nil {
			logger.Warn("KUBE_STATE_METRICS_ENABLED needs DISCOVERY_ENABLED or K8S_WATCH_ENABLED; not serving /metrics/kube-state")
		} else {
			ksReg := promclient.NewRegistry()
			ksReg.MustRegister(kubestate.New(sharedFactory, logger))
			kubeStateHandler = promhttp.HandlerFor(ksReg, promhttp.HandlerOpts{})
			logger.Info("serving kube-state-metrics from the informer cache", "path", "/metrics/kube-state")
		}
	}

	// Keep looking for a Prometheus we could not find at boot, and point the
	// client at the first one that appears. Everything downstream reads the URL
	// per request, so no restart and no re-registration is needed.
	if watchForPrometheus && typedKube != nil {
		g.Go(func() error {
			svcdiscover.WatchUntilFound(gctx, rd.Typed, "", svcdiscover.PrometheusSelectors, promDiscoveryInterval, func(u string) {
				promClient.SetURL(u)
				logger.Info("prometheus discovered after startup; prometheus_* actions, rightsizing and service-map now use it", "url", redact.URL(u))
			})
			return nil
		})
	}

	// Probe ClickHouse's Prometheus query API until it holds node-agent data
	// or a Prometheus is discovered, whichever comes first.
	if chPromQL != "" {
		g.Go(func() error {
			watchClickHousePromQL(gctx, promClient, chPromQL, cfg.TimeSeriesCluster, promDiscoveryInterval, logger)
			return nil
		})
	}

	// Pod-shell idle-session reaper. Closes sessions that haven't been touched
	// in IdleTimeout.
	if shellMgr != nil {
		g.Go(func() error {
			shellMgr.Run(gctx)
			return nil
		})
	}

	// Relay WS client.
	g.Go(func() error {
		if err := client.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("relay: %w", err)
		}
		return nil
	})

	// HTTP server: AlertManager + kubewatch intake + /healthz. Always on so
	// K8s probes work even if the backend forward URL is empty. The forwarder
	// posts to the existing collector `/v1/k8s/events` endpoint with a top-
	// level `event_type` discriminator (`raw_alert` / `raw_k8s_event`); the
	// consumer at the backend routes those into the default-Finding
	// builder and falls through to the existing storage path.
	if cfg.HTTPListenAddr != "" {
		var fwdURL string
		if cfg.BackendEndpoint != "" {
			fwdURL = cfg.BackendEndpoint + "/v1/k8s/events"
		}
		fwd := alerts.NewForwarder(fwdURL, cfg.AuthSecretKey, cfg.AccountID, cfg.ClusterName, logger)
		fwd.SetForwardPoolSize(cfg.ForwardPoolSize)
		fwd.SetKubewatchQueue(cfg.KubewatchWorkers, cfg.KubewatchQueueSize, cfg.KubewatchQueueMaxBytes)
		fwd.KubewatchMetrics = mreg
		mreg.RegisterKubewatchQueueDepth(func() float64 { return float64(fwd.KubewatchQueueDepth()) })
		// Lets the forwarder report a node-exporter alert against the node it
		// describes rather than the exporter pod that emitted it. Opportunistic:
		// without a typed client the correction falls back to the alert's own
		// labels, and the backend corrects what reaches it either way.
		if typedKube != nil {
			fwd.SetNodeLocator(newNodeLocator(rd.Typed))
		}
		fwd.OnShed = func(source string) { mreg.ForwardShed.WithLabelValues(source).Inc() }
		fwd.OnForward = mreg.OnAlertForwarded
		fwd.OnDrop = func(string) { mreg.OnAlertDropped() }
		// Wire the trigger engine. Without this, every kubewatch event is
		// dropped (safe default — see plan stage 2.1). With it, only
		// events matching a registered predicate produce a Finding.
		// When a typed K8s client is available, also pass an events-lister
		// so the engine appends a "Recent <Kind> events" table to every
		// matched Finding (kubelet BackOff / Killing / OOMKilling /
		// FailedScheduling / image-pull errors etc.) for free.
		// A cluster that keeps its platform config in kube-system needs the
		// default namespace exclusions off; one with more system namespaces
		// than we listed needs them extended. Either way it is their call.
		if raw := os.Getenv("CONFIGMAP_CHANGE_EXCLUDED_NAMESPACES"); raw != "" {
			var namespaces []string
			for _, ns := range strings.Split(raw, ",") {
				if ns = strings.TrimSpace(ns); ns != "" {
					namespaces = append(namespaces, ns)
				}
			}
			triggers.ConfigMapExcludedNamespaces = namespaces
			logger.Info("configmap change namespace exclusions overridden",
				"namespaces", triggers.ConfigMapExcludedNamespaces)
		}
		specs := triggers.Builtins()
		// Custom resources an operator listed get a change matcher each. They
		// are resolved now, before the engine is built, because a matcher
		// needs the Kind discovery reports and the engine's matchers are
		// fixed once it is built.
		var customResources []k8swatch.ResolvedCustomResource
		if cfg.K8sWatchCustomResourcesErr != nil {
			logger.Warn("K8S_WATCH_CUSTOM_RESOURCES ignored", "err", cfg.K8sWatchCustomResourcesErr)
		}
		if len(cfg.K8sWatchCustomResources) > 0 {
			switch {
			case !cfg.K8sWatchEnabled:
				logger.Warn("K8S_WATCH_CUSTOM_RESOURCES ignored: it needs K8S_WATCH_ENABLED")
			case typedKube == nil || dynamicKube == nil:
				logger.Warn("K8S_WATCH_CUSTOM_RESOURCES ignored: no Kubernetes client")
			default:
				entries := make([]k8swatch.CustomResourceEntry, 0, len(cfg.K8sWatchCustomResources))
				for _, e := range cfg.K8sWatchCustomResources {
					entries = append(entries, k8swatch.CustomResourceEntry{
						Group: e.Group, Resource: e.Resource, Version: e.Version, DiffPaths: e.DiffPaths,
					})
				}
				customResources = k8swatch.ResolveCustomResources(gctx, rd.Typed.Discovery(), rd.Dynamic,
					cfg.K8sWatchNamespace, entries, mreg, logger)
				for _, r := range customResources {
					specs = append(specs, triggers.CustomResourceChangeMatcher(r.Kind, r.GVR.Group, r.DiffPaths))
					logger.Info("k8s watch: watching custom resource changes",
						"kind", r.QualifiedKind(), "version", r.GVR.Version, "diff_paths", r.DiffPaths)
				}
			}
		}
		// TRIGGER_RATE_LIMITS lets an operator shorten a matcher's suppression
		// window without a new image. Applied before NewEngine so the engine
		// never sees the compiled-in default for an overridden matcher.
		if applied, unknown := triggers.ApplyRateLimits(specs, cfg.TriggerRateLimits); len(applied)+len(unknown) > 0 {
			if len(applied) > 0 {
				logger.Info("trigger rate-limit overrides applied", "matchers", applied)
			}
			// Loud on purpose: a typo here changes nothing, and without this
			// the agent starts clean and the operator believes it took.
			if len(unknown) > 0 {
				logger.Warn("trigger rate-limit override ignored: no such matcher",
					"names", unknown, "known_matchers", triggers.MatcherNames(specs))
			}
		}
		eng := triggers.NewEngine(specs, time.Now()).WithLogger(logger)
		if typedKube != nil {
			eventsLister := newK8sEventsLister(rd.Typed)
			if cfg.TriggerEventsCache {
				cached, err := newCachedEventsLister(rd.Typed, eventsLister)
				if err != nil {
					logger.Warn("events cache unavailable; evidence tables use live List calls", "err", err)
				} else {
					g.Go(func() error {
						cached.Run(gctx)
						return nil
					})
					eventsLister = cached
				}
			}
			eng = eng.WithEventsLister(eventsLister)
			// Service-backends lister lets service_no_endpoints resolve a
			// Service's selector against live pods + workload templates.
			// Without it (no K8s client) that matcher never fires. The
			// dynamic client (nilable) adds the Argo Rollouts template sweep.
			eng = eng.WithServiceBackendsLister(newServiceBackendsLister(rd.Typed, rd.Dynamic))
		}
		fwd.Engine = &triggerAdapter{e: eng}
		logger.Info("trigger engine enabled", "matcher_count", len(specs))
		if cfg.K8sWatchEnabled {
			// The runner watches Kubernetes itself and kubewatch's posts are
			// ignored; see pkg/k8swatch.
			fwd.KubewatchSuperseded = true
			kw := k8swatch.New(k8swatch.Config{
				Workers:    cfg.K8sWatchWorkers,
				MaxPending: cfg.K8sWatchMaxPending,
				StartTime:  processStart,
				Namespace:  cfg.K8sWatchNamespace,
				Kinds:      kindSet(cfg.K8sWatchKinds),
				// Re-check unschedulable Pods once pod_unschedulable could fire.
				RecheckMinAge: triggers.PodUnschedulableMinDuration,
				Skip: func(kind, namespace, name string) bool {
					return kind == "ConfigMap" && triggers.ConfigMapIgnored(namespace, name)
				},
			}, fwd, eng.Handles, mreg, logger)
			kw.RegisterShared(sharedFactory)
			kw.RegisterOwn(rd.Typed)
			kw.RegisterRollouts(gctx, rd.Typed, rd.Dynamic)
			kw.RegisterCustomResources(rd.Dynamic, customResources)
			g.Go(func() error {
				logger.Info("starting k8s watch (kubewatch posts are ignored)")
				if err := kw.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
					return fmt.Errorf("k8s watch: %w", err)
				}
				return nil
			})
		}
		// Without a Prometheus nothing evaluates the chart's ClickHouseDisk rules;
		// the chart then has the runner raise them (pkg/clickhousedisk).
		if cfg.ClickHouseDiskAlertsEnabled {
			if ch == nil {
				logger.Warn("clickhouse disk alerts enabled but ClickHouse is not configured; not checking the disk")
			} else {
				chk := &clickhousedisk.Checker{
					CH:          ch,
					Namespace:   installNamespace(cfg),
					StatefulSet: cfg.ClickHouseStatefulSet,
					Send: func(body []byte, now time.Time) {
						fwd.ForwardRuleAlerts("clickhouse_disk", body, now)
					},
					Logger: logger,
				}
				g.Go(func() error {
					logger.Info("checking the ClickHouse disk", "interval", clickhousedisk.DefaultInterval)
					chk.Run(gctx)
					return nil
				})
			}
		}
		// Raises an event when vmalert stops evaluating rules; without it a
		// broken rule looks like a quiet cluster.
		if cfg.VMAlertURL != "" {
			vmHealth := &vmalerthealth.Watcher{
				URL:       cfg.VMAlertURL,
				Send:      fwd.ForwardAlertManager,
				Namespace: installNamespace(cfg),
				Name:      vmalertName(cfg.VMAlertURL),
				Logger:    logger.With("component", "vmalert_health"),
			}
			g.Go(func() error {
				vmHealth.Run(gctx, time.Minute)
				return nil
			})
		}
		mux := http.NewServeMux()
		mux.Handle("/", fwd.Mux())
		mux.Handle("/metrics", mreg.Handler())
		if kubeStateHandler != nil {
			mux.Handle("/metrics/kube-state", kubeStateHandler)
		}
		mux.HandleFunc("/readyz", readyzHandler(ids))
		// pprof: the runner exhibits transient heap bursts (live heap stays
		// small, heap_sys spikes to >1.5GB then releases). Expose the
		// standard profiles so `go tool pprof` can attribute allocations —
		// /debug/pprof/allocs is cumulative and survives the burst, which a
		// point-in-time heap snapshot does not. Gated off by default: the
		// endpoints are unauthenticated and abusable for DoS/info-disclosure,
		// so enable via PPROF_ENABLED only for active debugging.
		if cfg.PprofEnabled {
			logger.Info("pprof endpoints enabled", "path", "/debug/pprof/")
			mux.HandleFunc("/debug/pprof/", pprof.Index)
			mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
			mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
			mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
			mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		}
		mux.HandleFunc("/api/actions", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // cap request body at 1 MiB
			var body relay.ActionRequestBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
				return
			}
			msg, _ := json.Marshal(relay.ExternalActionRequest{Body: body, RequestID: "http-direct"})
			var resp *relay.Response
			disp.Handle(r.Context(), msg, func(res *relay.Response) error { resp = res; return nil })
			if resp == nil {
				http.Error(w, "no response", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_ = json.NewEncoder(w).Encode(resp)
		})
		srv := &http.Server{
			Addr:              cfg.HTTPListenAddr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		g.Go(func() error {
			logger.Info("http server listening", "addr", cfg.HTTPListenAddr, "event_forward_url", fwdURL)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("http: %w", err)
			}
			return nil
		})
		g.Go(func() error {
			<-gctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return srv.Shutdown(shutdownCtx)
		})
	}

	// Telemetry: periodic ClusterStatus → /v1/k8s/telemetry. The collector
	// stores activity_stats as the agent's `connection_status`, which the UI
	// reads to show "Prometheus / Loki / AlertManager / Traces /
	// NodeAgent connected".
	//
	// We mirror the legacy IntegrationHealthChecker probe set —
	// Prometheus and AlertManager get HTTP probes inside the
	// telemetry package; node-agent count is a Prometheus query we run
	// here so we don't wedge a Prom client into the telemetry package.
	if cfg.BackendEndpoint != "" {
		// Trace-related env vars. We snapshot them once at boot — the
		// operator restarts the pod to change JAEGER_ENABLED etc.
		jaegerEnabled := os.Getenv("JAEGER_ENABLED") == "true"
		jaegerQueryURL := os.Getenv("JAEGER_QUERY_URL")
		if jaegerQueryURL == "" {
			jaegerQueryURL = cfg.JaegerURL // fall back to JAEGER_URL the agent uses for the jaeger handlers
		}
		chronosphereEnabled := os.Getenv("CHRONOSPHERE_TRACES_ENABLED") == "true"
		chronosphereURL := os.Getenv("CHRONOSPHERE_TRACES_URL")
		traceTable := os.Getenv("TRACE_TABLE")
		// ClickHouse status for the otel_clickhouse trace provider. Mirrors
		// the legacy _check_clickhouse → db.health() probe: the Helm chart
		// only sets CLICKHOUSE_HOST when clickhouse/otel-collector is wired,
		// so an empty host means traces are off (skip the probe entirely
		// — there's nothing to reach). When set, do an HTTP /ping against
		// CLICKHOUSE_PORT (chart default 8123, the HTTP port) and reflect
		// the probe result. TRACES_ENABLED is honored as an explicit
		// override only if set ("true"/"false") — otherwise probe wins.
		clickhouseHost := os.Getenv("CLICKHOUSE_HOST")
		clickhousePort := os.Getenv("CLICKHOUSE_PORT")
		if clickhousePort == "" {
			clickhousePort = "8123"
		}
		agentURL := os.Getenv("AGENT_HTTP_URL")
		// Static heartbeat inputs decoded once at startup. PROMETHEUS_ADDITIONAL_LABELS
		// is the legacy wire format: comma-separated `key=value` pairs the
		// backend stamps onto every PromQL the cluster runs (multi-cluster Prom).
		promExtraLabels := parseLabelMap(os.Getenv("PROMETHEUS_ADDITIONAL_LABELS"))
		grafanaURL := os.Getenv("GRAFANA_URL")

		// One-shot cluster-provider detection. Provider type, region, zone,
		// and account/project/resource-group are stable per cluster lifetime;
		// cached for the agent's process lifetime and re-emitted on every tick.
		// Drives the backend's cloud_account_attrs auto-populate.
		var providerInfo telemetry.ProviderInfo
		var k8sServerVersion string
		if typedKube != nil {
			detectCtx, detectCancel := context.WithTimeout(gctx, 10*time.Second)
			providerInfo = telemetry.DetectProvider(detectCtx, rd.Typed, logger)
			detectCancel()
			logger.Info("cluster provider detected",
				"provider", providerInfo.Provider,
				"region", providerInfo.Region,
				"zone", providerInfo.Zone,
				"account_number_present", providerInfo.AccountNumber != "")

			// K8s server version → telemetry_handler's `stats.k8s_version`.
			// The UI's Agent Health card surfaces this as the "K8s
			// (Provider/Version)" cell; stays "GKE /" without it. Stable
			// per cluster lifetime; cached on the Service struct and
			// emitted on every tick.
			if serverVersion, err := rd.Typed.Discovery().ServerVersion(); err != nil {
				logger.Warn("k8s server version fetch failed", "err", err)
			} else {
				k8sServerVersion = serverVersion.GitVersion
				logger.Info("k8s server version detected", "version", k8sServerVersion)
			}
		}

		// Alert-rule write capabilities for api-server: the locator-aware
		// PrometheusRule writes exist only when the mutate handlers do, and
		// cluster-wide write depends on the install's RBAC (checked once — an
		// RBAC change comes with a helm upgrade, which restarts the pod).
		alertRuleLocatorWrites := cfg.MutateEnabled && dynamicKube != nil
		promRuleClusterWrite := false
		if alertRuleLocatorWrites {
			rbacCtx, rbacCancel := context.WithTimeout(gctx, 10*time.Second)
			promRuleClusterWrite = telemetry.CanUpdatePrometheusRulesClusterWide(rbacCtx, wr.Typed, logger)
			rbacCancel()
			logger.Info("prometheusrule write capability", "cluster_wide", promRuleClusterWrite)
		}

		ts := &telemetry.Service{
			Endpoint:     cfg.BackendEndpoint,
			AuthSecret:   cfg.AuthSecretKey,
			AccountID:    cfg.AccountID,
			ClusterName:  cfg.ClusterName,
			AgentVersion: agentVersion,
			Namespace:    os.Getenv("INSTALLATION_NAMESPACE"),
			Period:       parseTelemetryPeriod(),
			Logger:       logger,
			Provider:     providerInfo,
			K8sVersion:   k8sServerVersion,
			Datasources: func() telemetry.Datasources {
				// Per-tick probes so the UI flips back when a datasource
				// goes down. 5s budget each (httpProbe), bounded by the
				// surrounding postOnce timeout.
				probeCtx, probeCancel := context.WithTimeout(gctx, 30*time.Second)
				defer probeCancel()
				probeClient := &http.Client{Timeout: 5 * time.Second}
				logsProvider, logsURL, logsOK, logsErr, logCfg := probeLogsProvider(probeCtx, cfg)
				as := telemetry.DetectAutoScaler(probeCtx, rd.Typed, providerInfo.Provider, logger)
				clickhouseStatus, clickhouseErr := probeClickhouse(probeCtx, probeClient, clickhouseHost, clickhousePort)
				// The admin client, not query_data's: see clickhouseLogsStatus.
				chLogsPresent, chLogsErr, chLogsTable := clickhouseLogsStatus(probeCtx, ch, cfg.ClickHouseLogsDatabase, cfg.ClickHouseLogsTable)
				promConnected, promErr := prometheusConnected(probeCtx, promClient, logger)
				return telemetry.Datasources{
					PrometheusURL:              promClient.URL(),
					PrometheusBackend:          promBackend(promClient, chPromQL),
					AlertManagerURL:            cfg.AlertManagerURL,
					LokiURL:                    cfg.LokiURL,
					LogsProvider:               logsProvider,
					LogsProviderURL:            logsURL,
					LogsProviderStatus:         logsOK,
					LogsProviderError:          logsErr,
					LogProviderConfig:          logCfg,
					PrometheusConnected:        promConnected,
					PrometheusConnectedError:   promErr,
					NodeAgentCount:             queryNodeAgentCount(probeCtx, promClient, nodeAgentCountQuery(promBackend(promClient, chPromQL), cfg.TimeSeriesCluster), logger),
					PrometheusRetentionTime:    prometheusRetention(probeCtx, promClient, chPromQL, logger),
					PrometheusAdditionalLabels: promExtraLabels,
					TraceTable:                 traceTable,
					JaegerEnabled:              jaegerEnabled,
					JaegerQueryURL:             jaegerQueryURL,
					ChronosphereTracesEnabled:  chronosphereEnabled,
					ChronosphereTracesURL:      chronosphereURL,
					ChronosphereURL:            cfg.ChronosphereURL,
					ClickHouseStatus:           clickhouseStatus,
					ClickHouseURL:              clickhouseHost,
					ClickHouseError:            clickhouseErr,
					ClickHouseLogsTablePresent: chLogsPresent,
					ClickHouseLogsTableError:   chLogsErr,
					ClickHouseLogsTable:        chLogsTable,
					ClickHouseLogsCollected:    cfg.ClickHouseLogsCollected,
					HasMaterializedColumns:     ensureTraceColumns(probeCtx, ch, logger),
					AgentURL:                   agentURL,
					GrafanaEnabled:             grafanaURL != "" && httpProbe(probeCtx, probeClient, grafanaURL+"/api/health"),
					AutoScalerEnabled:          as.Enabled,
					AutoScalerType:             as.Type,
					AutoScalerVersion:          as.Version,
					AutoScalerNamespace:        as.Namespace,
					AlertRuleLocatorWrites:     alertRuleLocatorWrites,
					PrometheusRuleClusterWrite: promRuleClusterWrite,

					RelaySignatureVerification:   relayVerifier.Enabled(),
					WriteActionsRequireSignature: writesNeedSignature,

					IdentityMode:     identityMode(ids),
					IdentityProblems: identityProblems(ids),
					ScopedIdentities: ids.ScopedNames(),
				}
			},
			LightActions: func() []string {
				set := validator.LightActionsSet()
				out := make([]string, 0, len(set))
				for k := range set {
					out = append(out, k)
				}
				return out
			},
		}
		g.Go(func() error {
			logger.Info("starting telemetry poster", "endpoint", cfg.BackendEndpoint, "period", ts.Period)
			return ts.Run(gctx)
		})
	}

	// Task poller: drains agent_task queue (recommendation jobs — krr_scan,
	// popeye_scan, image_scanner, certificate_scanner, trivy_cis_scan,
	// kube_bench_scan, k8s_version_upgrade, helm_chart_upgrade, …).
	// api-server inserts rows into agent_task with status=TODO; we GET
	// /v1/k8s/tasks, dispatch through the trusted handler path, and POST the
	// result back. Without this loop no recommendations reach the UI for
	// the tenant. Period defaults to 120s (matches TASK_RUNNER_WINDOW).
	if cfg.BackendEndpoint != "" {
		ts := &tasks.Service{
			Endpoint:    cfg.BackendEndpoint,
			AuthSecret:  cfg.AuthSecretKey,
			Period:      tasks.ParseTaskWindow(os.Getenv("TASK_RUNNER_WINDOW")),
			Logger:      logger,
			Dispatch:    disp,
			LongActions: longActions,
		}
		g.Go(func() error {
			logger.Info("starting task poller", "endpoint", cfg.BackendEndpoint, "period", ts.Period)
			return ts.Run(gctx)
		})
	}

	// Discovery: K8s informer-driven resource sync. Reuses typedKube built above.
	if cfg.DiscoveryEnabled {
		discoverySink := discovery.NewSink(cfg.BackendEndpoint, cfg.AuthSecretKey, cfg.AccountID, cfg.ClusterName, logger)
		discoverySink.Metrics = mreg
		discSvc := discovery.NewServiceWithFactory(rd.Typed, discoverySink, sharedFactory, cfg.DiscoveryResync, logger)
		discSvc.SetOptions(discovery.Options{
			SnapshotBatching:  cfg.DiscoverySnapshotBatching,
			BatchSize:         cfg.DiscoveryBatchSize,
			IncrementalBatch:  cfg.IncrementalBatchSize,
			IncrementalWindow: cfg.IncrementalBatchWindow,
			EmitTombstones:    cfg.EmitTombstones,
		})
		discSvc.RegisterAll() // Pod, Deployment, StatefulSet, DaemonSet, Node, Namespace
		// TODO(phase-4): ReplicaSet, Job, CronJob, Helm releases — each requires
		// a converter + shadow-diff before promotion.
		if dynamicKube != nil {
			// Argo Rollouts inventory. No-ops (with a log) when the Rollout CRD
			// is not served or the rollouts RBAC is absent.
			discSvc.RegisterRollouts(gctx, rd.Dynamic)
		}
		g.Go(func() error {
			logger.Info("starting discovery", "resync", cfg.DiscoveryResync)
			if err := discSvc.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("discovery: %w", err)
			}
			return nil
		})

		// Alert-rules push: feeds the collector's `event_rules` table so the
		// UI's eventrules + runbook-fire paths know about every alert in the
		// cluster. The Prometheus source skips itself while no URL is known.
		var kubeForRules *kube.Client
		if dynamicKube != nil {
			kubeForRules = kube.NewClient(rd.Dynamic, rd.Typed)
		}
		ar := &discovery.AlertRulesCollector{
			Prom:   promClient,
			Kube:   kubeForRules,
			Sink:   discoverySink,
			Logger: logger,
			SkipPromRules: func() bool {
				return promBackend(promClient, chPromQL) == promBackendClickHouse
			},
		}
		// Without an install namespace the list would span every namespace;
		// the rule actions refuse to write in that case, so report nothing.
		if ns := installNamespace(cfg); cfg.VMAlertEnabled && typedKube != nil && ns != "" {
			ar.RuleConfigMaps = typedKube
			ar.RuleConfigMapNamespace = ns
		}
		g.Go(func() error {
			logger.Info("starting alert_rules collector", "interval", cfg.AlertRulesInterval)
			return ar.Run(gctx, cfg.AlertRulesInterval)
		})
	}

	return g.Wait()
}

// shellTerminalAdapter bridges pkg/dispatch's TerminalHandler interface to
// the pkg/podshell.Manager's typed Handle method.
type shellTerminalAdapter struct{ m *podshell.Manager }

func (a *shellTerminalAdapter) Handle(ctx context.Context, r *dispatch.TerminalRequest) (any, int) {
	return a.m.Handle(ctx, toPodshellRequest(r))
}

// toPodshellRequest copies the dispatch wire struct across to podshell's.
//
// Extracted from the adapter so it can be tested directly: a field-by-field
// copy between two structs that duplicate the same wire shape silently drops
// anything the author forgets to list, and no compiler or linter flags it.
// That is how `container` was lost after #581 — the picker looked functional
// while every session attached to the default container.
func toPodshellRequest(r *dispatch.TerminalRequest) *podshell.Request {
	return &podshell.Request{
		Action:    r.Action,
		SessionID: r.SessionID,
		Name:      r.Name,
		Namespace: r.Namespace,
		Command:   r.Command,
		RequestID: r.RequestID,
		Container: r.Container,
	}
}

// grafanaAdapter bridges pkg/dispatch's GrafanaHandler interface to
// pkg/grafana.Proxy. ch, when set, serves the Prometheus proxy while PromQL
// goes to ClickHouse.
type grafanaAdapter struct {
	p  *grafana.Proxy
	ch *clickhouseProxy
}

func (a *grafanaAdapter) HandleGrafana(ctx context.Context, r *dispatch.GrafanaRequest) any {
	return a.p.HandleGrafana(ctx, &grafana.Request{
		Method:        r.Method,
		URL:           r.URL,
		ContentLength: r.ContentLength,
		Body:          r.Body,
		Header:        r.Header,
	})
}

func (a *grafanaAdapter) HandleAPI(ctx context.Context, baseURL string, r *dispatch.GrafanaRequest) any {
	return a.p.HandleAPI(ctx, baseURL, &grafana.Request{
		Method:        r.Method,
		URL:           r.URL,
		ContentLength: r.ContentLength,
		Body:          r.Body,
		Header:        r.Header,
	})
}

func (a *grafanaAdapter) HandlePrometheus(ctx context.Context, r *dispatch.GrafanaRequest) any {
	if a.ch != nil && a.ch.labels.active() {
		return a.ch.handle(ctx, r)
	}
	return a.p.HandlePrometheus(ctx, &grafana.Request{
		Method:        r.Method,
		URL:           r.URL,
		ContentLength: r.ContentLength,
		Body:          r.Body,
		Header:        r.Header,
	})
}

// prometheusConnected reports whether the agent can actually query Prometheus,
// using the authenticated prometheus client (which carries PROMETHEUS_HEADERS).
// It runs a trivial `vector(1)` query instead of GET /-/healthy so query-only
// backends that don't serve the Prometheus admin/health endpoints and require
// auth — Chronosphere, Thanos Query, Grafana Mimir, Amazon Managed Prometheus —
// are reported Connected when metric queries work. Returns false on any error
// so a broken backend shows Disconnected rather than panicking the tick.
func prometheusConnected(ctx context.Context, c *prometheus.Client, logger *slog.Logger) (ok bool, reason string) {
	if c == nil || c.URL() == "" {
		return false, ""
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := c.Query(cctx, "vector(1)", "", "")
	if err != nil {
		logger.Debug("prometheus health query failed", "err", err)
		return false, err.Error()
	}
	var resp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false, err.Error()
	}
	if resp.Status == "success" {
		return true, ""
	}
	return false, fmt.Sprintf("prometheus query returned status %q", resp.Status)
}

// queryNodeAgentCount
// (lines 246-264). Runs q (nodeAgentCountQuery), which returns one series per
// node agent, so len(result) is the count. Returns 0 on any error so the UI
// shows Disconnected rather than panicking the telemetry tick.
//
// Note: the legacy query embeds `__CLUSTER__` for multi-cluster Prom setups;
// __CLUSTER__ is replaced upstream by the relay before queries reach the
// agent. Our local probe runs against the agent's own cluster so we drop
// the token entirely.
func queryNodeAgentCount(ctx context.Context, c *prometheus.Client, q string, logger *slog.Logger) int {
	if c == nil || c.URL() == "" {
		return 0
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := c.Query(cctx, q, "", "")
	if err != nil {
		logger.Debug("node-agent prom query failed", "err", err)
		return 0
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Result []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Status != "success" {
		return 0
	}
	return len(resp.Data.Result)
}

// selectedLogsProvider returns the provider (and its URL) that probeLogsProvider
// would pick, without the network probe — for a startup log. Precedence must
// stay in sync with probeLogsProvider: pinot → ES → signoz → loki.
func selectedLogsProvider(cfg *config.Config) (provider, url string) {
	switch {
	case cfg.PinotURL != "":
		return "pinot", cfg.PinotURL
	case cfg.ElasticsearchEnabled && cfg.ElasticsearchURL != "":
		return "ES", cfg.ElasticsearchURL
	case cfg.SignozURL != "":
		return "signoz", cfg.SignozURL
	case cfg.LokiURL != "":
		return "loki", cfg.LokiURL
	default:
		return "", ""
	}
}

// probeLogsProvider
// (lines 204-242). Picks the first configured provider (ES → Signoz → Loki),
// probes its health endpoint, and returns the wire-shape fields the UI reads.
//
// We only do the cheap HTTP probe (no auth) — clients with creds use the
// configured provider's own client at action-handler time. Fail-closed: any
// non-2xx → status=false, URL stays in payload so the UI can show "URL
// configured but unhealthy".
func probeLogsProvider(ctx context.Context, cfg *config.Config) (provider, url string, ok bool, reason string, providerCfg map[string]any) {
	httpClient := &http.Client{Timeout: 5 * time.Second}
	switch {
	case cfg.PinotURL != "":
		err := httpProbeErr(ctx, httpClient, cfg.PinotURL+"/health")
		return "pinot", cfg.PinotURL, err == nil, errString(err), map[string]any{}
	case cfg.ElasticsearchEnabled && cfg.ElasticsearchURL != "":
		// ES exposes a `_cluster/health` endpoint; we treat 200 as healthy.
		// Probe with the configured credentials so the badge reflects whether
		// queries will actually succeed — a secured OpenSearch/ES otherwise 401s
		// on an unauthenticated probe even when the configured creds work fine.
		err := httpProbeErr(ctx, httpClient, cfg.ElasticsearchURL+"/_cluster/health", esAuthHeader(cfg))
		providerCfg = map[string]any{}
		if v := os.Getenv("ELASTICSEARCH_LOG_INDEX"); v != "" {
			providerCfg["default_index"] = v
		}
		return "ES", cfg.ElasticsearchURL, err == nil, errString(err), providerCfg
	case cfg.SignozURL != "":
		// Signoz health endpoint: /api/v1/health.
		err := httpProbeErr(ctx, httpClient, cfg.SignozURL+"/api/v1/health")
		providerCfg = map[string]any{}
		// Report the Signoz server version so the backend/UI can surface it
		// and gate version-specific behaviour. /api/v1/version is unauthed.
		if v := fetchSignozVersion(ctx, httpClient, cfg.SignozURL); v != "" {
			providerCfg["version"] = v
		}
		return "signoz", cfg.SignozURL, err == nil, errString(err), providerCfg
	case cfg.LokiURL != "":
		// LOKI_URL points at the loki gateway, whose nginx only proxies the
		// `/loki/...` API paths — the backend `/ready` is not exposed there and
		// 404s. Probe a gateway-served API endpoint instead so the badge
		// reflects query reachability.
		err := httpProbeErr(ctx, httpClient, cfg.LokiURL+"/loki/api/v1/status/buildinfo")
		providerCfg = map[string]any{"url": cfg.LokiURL}
		return "loki", cfg.LokiURL, err == nil, errString(err), providerCfg
	default:
		return "", "", false, "", map[string]any{}
	}
}

// errString renders a probe failure for the health UI: empty when healthy so
// the wire field clears, the error text otherwise.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// probeClickhouse mirrors the legacy _check_clickhouse → db.health() probe.
// Returns false (without probing) when CLICKHOUSE_HOST is unset — the Helm
// chart only wires the host when clickhouse/otel-collector is enabled, so
// an empty host means traces are off and there's nothing to reach. When
// the host is set, hit `/ping` on the HTTP port and reflect the result.
// TRACES_ENABLED=true|false acts as an explicit override (some users run
// an external clickhouse the agent can't reach).
//
// The second return is the reason traces are down, shipped as
// tracesConnectionError and rendered verbatim by the UI. It is empty whenever
// ClickHouse is healthy, and also when traces are off deliberately — an
// operator disabling a backend isn't a failure to explain.
func probeClickhouse(ctx context.Context, c *http.Client, host, port string) (bool, string) {
	if v := os.Getenv("TRACES_ENABLED"); v == "true" {
		return true, ""
	} else if v == "false" {
		return false, ""
	}
	if host == "" {
		return false, "CLICKHOUSE_HOST is not set: no traces backend is configured"
	}
	if err := httpProbeErr(ctx, c, fmt.Sprintf("http://%s:%s/ping", host, port)); err != nil {
		return false, fmt.Sprintf("ClickHouse ping failed at %s:%s: %v", redact.URL(host), port, probeCause(err))
	}
	return true, ""
}

// readerQueueWait is how long a query_data query waits for one of the reader
// user's query slots. It is the ClickHouse client's HTTP timeout: every query
// that held a slot when the wait began has ended by then, so a query still
// without one is behind more than a full round of queries.
const readerQueueWait = 60 * time.Second

// clickhouseLogsStatus is the ClickHouse logs health the agent reports beside
// its logs provider: ClickHouse answers and database.table, where logs are
// written, is present. It reads system.tables, never the logs, so it does not
// say whether logs are arriving. checked is the `database.table` looked at,
// empty without a client.
//
// Pass the admin client. As the read-only user the check counts against that
// user's query and memory caps and, through query_data's client, waits in its
// queue: a burst of wide searches would then report the logs table as missing
// for as long as it lasts.
func clickhouseLogsStatus(ctx context.Context, ch *chclient.Client, database, table string) (present bool, reason, checked string) {
	if ch == nil {
		return false, "ClickHouse is not configured (CLICKHOUSE_HOST is empty or CLICKHOUSE_ENABLED is false)", ""
	}
	checked = database + "." + table
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	present, err := chclient.LogsTablePresent(ctx, ch, database, table)
	switch {
	case err != nil:
		return false, "ClickHouse logs table check failed: " + err.Error(), checked
	case !present:
		return false, fmt.Sprintf("ClickHouse logs table %s is not present, or not visible to this ClickHouse user", checked), checked
	}
	return true, "", checked
}

// traceColumnsReady latches the materialized-column check. The columns are
// created once and never removed, so after a confirmed pass there is nothing
// left to decide — re-issuing the system.columns read on every heartbeat would
// be pure noise. While it is false we keep retrying, which is what makes the
// setup self-healing: the exporter creates otel_traces lazily on its first span
// batch, so the agent usually starts before the table exists.
var traceColumnsReady atomic.Bool

// traceColumnsWarned suppresses repeats of the same failure reason. The check
// runs every heartbeat until it confirms, so a ClickHouse that stays down would
// otherwise repeat one warning forever and bury the rest of the tick's output.
var traceColumnsWarned atomic.Bool

// ensureTraceColumns reports whether otel_traces carries the materialized
// columns, creating them when it doesn't.
//
// Deliberately not gated on the clickhouseStatus probe. That probe pings
// http://host:port/ping with the scheme hardcoded and no handling for a scheme
// already in CLICKHOUSE_HOST, whereas this client honours CLICKHOUSE_SSL_ENABLED
// and a URL-form host. Skipping the check whenever the probe says "down" would
// therefore leave every SSL or external ClickHouse without its materialized
// columns permanently, silently, while queries against it work fine —
// and TRACES_ENABLED=false forces that probe false regardless of reachability.
func ensureTraceColumns(ctx context.Context, ch *chclient.Client, logger *slog.Logger) bool {
	if ch == nil {
		return false
	}
	if traceColumnsReady.Load() {
		return true
	}
	l := logger
	if traceColumnsWarned.Load() {
		l = slog.New(slog.DiscardHandler)
	}
	if chclient.EnsureMaterializedColumns(ctx, ch, l) {
		traceColumnsReady.Store(true)
		return true
	}
	traceColumnsWarned.Store(true)
	return false
}

// probeCause unwraps the *url.Error net/http wraps around transport failures.
// The wrapper stringifies the whole request URL; the inner cause ("connection
// refused", "i/o timeout") is the half worth showing and carries no address.
func probeCause(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return err
}

// warnMisparsedCredentials flags datasource URLs whose inline credentials the
// HTTP client will misread (see redact.Misparsed). Such a datasource cannot
// connect, and the misread is otherwise visible only through confusing errors
// like "lookup <username>: no such host".
func warnMisparsedCredentials(logger *slog.Logger, urls map[string]string) {
	for env, u := range urls {
		if redact.Misparsed(u) {
			logger.Warn("datasource URL credentials are not percent-encoded and will not be sent as credentials",
				"env", env, "url", redact.URL(u))
		}
	}
}

// fetchSignozVersion GETs Signoz's /api/v1/version and returns the reported
// server version (e.g. "v0.51.0"), or "" on any error. Unauthenticated —
// the endpoint is public. Best-effort: a failure just omits the version.
func fetchSignozVersion(ctx context.Context, c *http.Client, baseURL string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/version", nil) //nolint:gosec // operator-provided URL
	if err != nil {
		return ""
	}
	resp, err := c.Do(req) //nolint:gosec // operator-provided URL
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return ""
	}
	return v.Version
}

// httpProbe is a copy of telemetry.httpHealth — kept here to avoid exporting
// it. Returns true iff GET <url> returns 2xx within the client's timeout.
//
// URL is sourced from operator-provided config (PROMETHEUS_URL, LOKI_URL,
// etc.), not request-derived — taint flow is operator → probe by design.
func httpProbe(ctx context.Context, c *http.Client, url string, headers ...map[string]string) bool {
	return httpProbeErr(ctx, c, url, headers...) == nil
}

// httpProbeErr is httpProbe with the failure preserved, for the callers that
// report *why* a datasource is unreachable rather than just that it is.
func httpProbeErr(ctx context.Context, c *http.Client, url string, headers ...map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // operator-provided URL
	if err != nil {
		return err
	}
	for _, h := range headers {
		for k, v := range h {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.Do(req) //nolint:gosec // operator-provided URL
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Include a compact body snippet (whitespace collapsed, truncated) —
		// backends put the useful detail ("token is expired", CORS/auth pages)
		// in the body, and the UI renders this string verbatim.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.Join(strings.Fields(string(body)), " ")
		if len(msg) > 200 {
			msg = msg[:200] + "…"
		}
		if msg == "" {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	// Drain the body so the transport can reuse the keep-alive connection.
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// esHTTPClient returns the HTTP client the ES query client uses. When
// sslVerify is false (the legacy default), it disables TLS certificate
// verification to match the legacy client's verify_certs=False. For plain
// http URLs the TLS config is inert.
func esHTTPClient(sslVerify bool) *http.Client {
	if sslVerify {
		return nil // nil → elasticsearch.New builds a default verifying client
	}
	// Clone DefaultTransport so we keep its connection pooling, keep-alives,
	// dial timeouts, and HTTP/2 support — only TLS verification is relaxed.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // legacy parity: ELASTICSEARCH_SSL_VERIFY defaults false
	return &http.Client{
		Timeout:   60 * time.Second,
		Transport: transport,
	}
}

// esAuthHeader builds the Authorization header for ES probes from the
// configured credentials (API key takes precedence over basic auth), mirroring
// elasticsearch.Client.do. Returns nil when no credentials are set.
func esAuthHeader(cfg *config.Config) map[string]string {
	switch {
	case cfg.ElasticsearchAPIKey != "":
		return map[string]string{"Authorization": "ApiKey " + cfg.ElasticsearchAPIKey}
	case cfg.ElasticsearchUser != "":
		creds := base64.StdEncoding.EncodeToString([]byte(cfg.ElasticsearchUser + ":" + cfg.ElasticsearchPassword))
		return map[string]string{"Authorization": "Basic " + creds}
	default:
		return nil
	}
}

// parseTelemetryPeriod reads CLUSTER_STATUS_PERIOD_SEC (default 60s).
// We parse as integer seconds rather than a Go Duration so the chart's
// existing env can be reused unchanged.
func parseTelemetryPeriod() time.Duration {
	s := os.Getenv("CLUSTER_STATUS_PERIOD_SEC")
	if s == "" {
		return 60 * time.Second
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 60 * time.Second
	}
	return time.Duration(n) * time.Second
}

// parseLabelMap decodes the comma-separated `key=value` syntax used by
// PROMETHEUS_ADDITIONAL_LABELS into a map. Empty input → nil so the JSON
// payload omits the field rather than emitting `{}`.
func parseLabelMap(s string) map[string]string {
	if s == "" {
		return nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func handlePing(_ map[string]any) (any, error) {
	return map[string]any{"pong": true, "ts": time.Now().UTC().Format(time.RFC3339Nano)}, nil
}

func handleEcho(params map[string]any) (any, error) {
	return params, nil
}

func handleHealth(_ map[string]any) (any, error) {
	return map[string]any{
		"healthy":    true,
		"version":    version.Version,
		"commit":     version.Commit,
		"build_time": version.BuildTime,
		"go":         runtime.Version(),
		"goroutines": runtime.NumGoroutine(),
	}, nil
}

// vmalertName is the vmalert Service, and so Deployment, name: the first
// label of the URL's host (http://<name>.<namespace>.svc:8880).
func vmalertName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "vmalert"
	}
	name, _, _ := strings.Cut(u.Hostname(), ".")
	return name
}

// installNamespace is the release namespace the agent runs in.
// INSTALLATION_NAMESPACE is set by the chart via the downward API; it falls
// back to the scanner namespace (also chart-set) so a hand-rolled deployment
// without INSTALLATION_NAMESPACE still resolves to the right namespace.
func installNamespace(cfg *config.Config) string {
	if ns := os.Getenv("INSTALLATION_NAMESPACE"); ns != "" {
		return ns
	}
	return cfg.ScannerNamespace
}

// kindSet turns K8S_WATCH_KINDS into the watcher's kind filter; nil (unset)
// means every kind.
func kindSet(kinds []string) map[string]bool {
	if kinds == nil {
		return nil
	}
	m := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		m[k] = true
	}
	return m
}

// isWriteHTTPMethod marks http_proxy_request calls other than GET/HEAD as
// writes. An absent method is GET (httpproxy's default). Exact match: the
// proxy sends the method as given, so "get" is not treated as GET.
func isWriteHTTPMethod(params map[string]any) bool {
	method, _ := params["method"].(string)
	switch method {
	case "", http.MethodGet, http.MethodHead:
		return false
	}
	return true
}

// isWriteKubectlCommand marks a kubectl_command_executor command as a write
// when the read-only executor would refuse it.
func isWriteKubectlCommand(params map[string]any) bool {
	command, _ := params["command"].(string)
	// identity=write runs the command as the writer whatever the parser says,
	// so it needs the same signature as a write.
	return !kube.IsReadOnlyCommand(command) || kube.IsWriteIdentityHint(params)
}

// isRightsizingApply marks a continuous_rightsizing run as a write unless its
// settings make it recommend_only.
func isRightsizingApply(params map[string]any) bool {
	return !rightsize.IsRecommendOnly(params)
}

// sortedNames lists the keys of m in order, for a stable log line.
func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// truthy reads a boolean action parameter sent as a JSON boolean or as the
// string "true".
func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "true")
	}
	return false
}
