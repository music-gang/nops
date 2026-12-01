// Package web serves the dashboard, the JSON API (api.go, authenticated by the
// tokens of access.go) and the git webhook. Authentication is
// session.go (shared session/cookie/actor mechanics), auth.go (OpenID
// Connect) and auth_basic.go (local users); this file wires the pages, the
// diff renderer and the webhook behind whichever Authenticator it is given;
// login.go is what happens after a person has proved who they are.
// The pages are documented in docs/dashboard.md.
package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/music-gang/nops/internal/acl"
	"github.com/music-gang/nops/internal/engine"
	"github.com/music-gang/nops/internal/gitwatch"
	"github.com/music-gang/nops/internal/store"
)

//go:embed static
var staticFiles embed.FS

//go:embed templates
var templateFiles embed.FS

// recentCompletedLimit is how many deployments the Overview's "Recently
// completed" section shows.
const recentCompletedLimit = 5

// Store is what the dashboard reads from SQLite. *store.Store implements it.
type Store interface {
	GetDeployment(ctx context.Context, id string) (*store.Deployment, error)
	ListActive(ctx context.Context) ([]*store.Deployment, error)
	ListDeployments(ctx context.Context, q store.DeploymentQuery) ([]*store.Deployment, bool, error)
	CountDeployments(ctx context.Context, q store.DeploymentQuery, upTo int) (int, error)
	ListRecentCompleted(ctx context.Context, limit int) ([]*store.Deployment, error)
	ListByJob(ctx context.Context, namespace, jobID string, limit int) ([]*store.Deployment, error)
	LatestPerJob(ctx context.Context) ([]*store.Deployment, error)
	Events(ctx context.Context, deploymentID string) ([]store.Event, error)
	ListHookRuns(ctx context.Context, deploymentID string) ([]*store.HookRun, error)
	DeploymentHooks(ctx context.Context, deploymentID string) ([]store.DeploymentHook, error)
	RetryOf(ctx context.Context, id string) (*store.Deployment, error)
	DismissalOf(ctx context.Context, namespace, jobID string) (store.Dismissal, error)
}

// Engine is what the dashboard calls to decide a pending deployment, to
// retry a failed or rejected one, to pause and resume a job or every job, to deploy a job held by its
// sync window, to promote the canaries of a
// deployment that waits for it, to dismiss an orphan and to read the drift of "none"-policy jobs.
// *engine.Engine implements it.
type Engine interface {
	Approve(ctx context.Context, id, specHash, actor string) error
	Reject(ctx context.Context, id, actor string) error
	Observations() []engine.Observation
	Orphans() []engine.Orphan
	Retry(ctx context.Context, id, actor string) (string, error)
	Retryable(d, latest *store.Deployment) bool
	DeployNow(ctx context.Context, namespace, jobID, specHash, actor string) (string, error)
	Promote(ctx context.Context, id, actor string) error
	Pause(ctx context.Context, namespace, jobID, actor, reason string) error
	Resume(ctx context.Context, namespace, jobID, actor string) error
	PauseAll(ctx context.Context, actor, reason string) error
	ResumeAll(ctx context.Context, actor string) error
	PausedAll() *engine.Hold
	DismissOrphan(ctx context.Context, namespace, jobID, deploymentID, actor string) error
	UndismissOrphan(ctx context.Context, namespace, jobID, actor string) error
	Status() engine.Status
	ApplyTimeout(d *store.Deployment) (time.Duration, error)
	Plan(ctx context.Context, snap gitwatch.Snapshot, allow func(namespace string) bool) (engine.Plan, error)
}

// AccessStore is what the access control needs from SQLite: the ACL policies,
// the binding rules and the tokens, which the Administration page and /api/acl/
// change and every request looks up. *store.Store implements it.
type AccessStore interface {
	PutACLPolicy(ctx context.Context, p store.ACLPolicy, by store.Audit) error
	ACLPolicy(ctx context.Context, name string) (store.ACLPolicy, error)
	ACLPolicies(ctx context.Context) ([]store.ACLPolicy, error)
	DeleteACLPolicy(ctx context.Context, name string, by store.Audit) error
	CreateACLToken(ctx context.Context, t store.ACLToken, secretHash string, by store.Audit) (store.ACLToken, error)
	ACLTokens(ctx context.Context) ([]store.ACLToken, error)
	ACLToken(ctx context.Context, accessorID string) (store.ACLToken, error)
	ACLTokenBySecret(ctx context.Context, hash string, acl bool) (store.ACLToken, error)
	RevokeACLToken(ctx context.Context, accessorID string, by store.Audit) error
	TokensToRevoke(ctx context.Context, r store.Revocation) ([]store.ACLToken, error)
	RevokeACLTokens(ctx context.Context, r store.Revocation, by store.Audit) ([]string, error)
	ACLChanges(ctx context.Context, limit int) ([]store.ACLChange, error)
	Backup(ctx context.Context, by store.Audit) (*os.File, error)
	DeleteExpiredTokens(ctx context.Context) (int, error)
	PutBindingRule(ctx context.Context, r store.BindingRule, by store.Audit) (store.BindingRule, error)
	BindingRule(ctx context.Context, id string) (store.BindingRule, error)
	BindingRules(ctx context.Context) ([]store.BindingRule, error)
	DeleteBindingRule(ctx context.Context, id string, by store.Audit) error
}

// Git is what the dashboard shows about the repositories nops reads: the
// commit each one is on and how its last poll went. *gitwatch.Group implements
// it.
type Git interface {
	Repositories() []gitwatch.Repo
	// Select picks the job files of a repository from files sent for a plan.
	Select(repo string, files map[string]string) ([]gitwatch.File, bool)
}

var (
	_ Authenticator = (*Auth)(nil)
	_ Authenticator = (*BasicAuth)(nil)
)

// Options configures New.
type Options struct {
	Auth   Authenticator
	Store  Store
	Engine Engine
	Git    Git
	Access AccessStore

	// Secure makes the cookies Secure: the public URL is https.
	Secure bool

	// TLS says that Nops serves HTTPS itself: every answer then carries
	// Strict-Transport-Security. The browser applies it to the public host, so it
	// holds behind a proxy too.
	TLS bool

	// ACL turns the access control on (the acl block, docs/acl.md). Off, every token
	// and every login can do everything.
	ACL bool
	// BootstrapToken is the secret of the bootstrap token, a management token
	// that lives in configuration. Empty unless ACL is on.
	BootstrapToken string

	// NomadUIURL is where a person opens Nomad in a browser (ui_url of the
	// nomad block), the base the dashboard's "Open in Nomad" links are built
	// on. Optional: empty shows no link.
	NomadUIURL string

	// Nomad is what the Nomad panel of the Job and Deployment pages reads.
	// Optional: without it the panel is not shown.
	Nomad Nomad

	// CommitURL returns the web address of a commit of the named repository,
	// or "" if there is none (the SHA is then shown without a link). Optional.
	CommitURL func(repo, sha string) string
	// Now is the clock the relative times ("3m ago") are counted from.
	// Optional: time.Now.
	Now func() time.Time

	// Trigger runs the git watcher's non-blocking poll after a webhook
	// request passes its signature check, and for the dashboard's "fetch
	// now" button. Required when WebhookSecret is set; without it the button
	// is not served.
	Trigger func()
	// WebhookSecret is compared against the per-forge signature of an
	// incoming webhook request. Empty disables /webhook/git (a 404).
	WebhookSecret string

	// Version is the build shown in the dashboard's footer. Optional: empty
	// shows none.
	Version string

	// Metrics serves GET /metrics (internal/metrics). With the ACL on it needs
	// a token with the metrics capability, never a session; off, it is open.
	// Optional: nil serves no /metrics.
	Metrics http.Handler

	// BasePath is the sub path the dashboard is served under (e.g. "/nops"),
	// or "" for the domain root. It is stripped from every incoming request
	// (except /healthz and /metrics, reachable at the bare path too: an
	// orchestrator probes, and Prometheus scrapes, the task's own port,
	// bypassing whatever prefix a reverse proxy mounts it under) and
	// prepended to every generated URL: redirects, cookie paths, template
	// links and static asset addresses. There is no
	// separate flag for it: config.Config reads it from -public-url's own
	// path. See docs/running-nops.md#under-a-sub-path.
	BasePath string

	// WriteTimeout is the server's write timeout (the listen block of
	// -config). A plan and a backup lift it while they wait before their
	// first byte, and a backup download moves its write deadline forward by
	// it at each block it writes. Zero leaves the deadline alone.
	WriteTimeout time.Duration

	Log *slog.Logger
}

// server holds the dependencies every handler needs.
type server struct {
	auth      Authenticator
	store     Store
	engine    Engine
	git       Git
	access    AccessStore
	aclOn     bool
	bootstrap string
	secure    bool // cookies are Secure
	tls       bool // Nops serves HTTPS: the answers carry HSTS
	cliCodes  cliCodes
	xorigin   *http.CrossOriginProtection
	nomad     Nomad  // nil: no Nomad panel
	nomadUI   string // "": no links into the Nomad UI
	panels    panelCache
	trigger   func()
	commitURL func(repo, sha string) string
	now       func() time.Time
	secret    []byte
	version   string
	metrics   http.Handler // nil: no /metrics
	basePath  string
	writeWait time.Duration // the server's write timeout; 0: a plan or a backup leaves the deadline alone
	log       *slog.Logger
	tmpl      *template.Template
	static    fs.FS
	started   time.Time
}

// New builds the dashboard and git webhook handler. It parses every template
// once, so a broken one fails loud at startup rather than on the first
// request.
func New(o Options) (http.Handler, error) {
	s, err := newServer(o)
	if err != nil {
		return nil, err
	}
	return s.handler(), nil
}

// newServer checks the options and builds the server behind New.
func newServer(o Options) (*server, error) {
	if o.Auth == nil || o.Store == nil || o.Engine == nil || o.Git == nil || o.Access == nil || o.Log == nil {
		return nil, errors.New("web: Auth, Store, Engine, Git, Access and Log are required")
	}
	if o.ACL && o.BootstrapToken == "" {
		return nil, errors.New("web: BootstrapToken is required when ACL is on")
	}
	if o.WebhookSecret != "" && o.Trigger == nil {
		return nil, errors.New("web: Trigger is required when WebhookSecret is set")
	}
	tmpl, err := parseTemplates()
	if err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}
	staticDir, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, fmt.Errorf("web: static assets: %w", err)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &server{
		auth:      o.Auth,
		store:     o.Store,
		engine:    o.Engine,
		git:       o.Git,
		access:    o.Access,
		aclOn:     o.ACL,
		bootstrap: o.BootstrapToken,
		secure:    o.Secure,
		tls:       o.TLS,
		xorigin:   http.NewCrossOriginProtection(),
		nomad:     o.Nomad,
		nomadUI:   strings.TrimRight(o.NomadUIURL, "/"),
		trigger:   o.Trigger,
		commitURL: o.CommitURL,
		now:       o.Now,
		secret:    []byte(o.WebhookSecret),
		version:   o.Version,
		metrics:   o.Metrics,
		basePath:  o.BasePath,
		writeWait: o.WriteTimeout,
		log:       o.Log,
		tmpl:      tmpl,
		static:    staticDir,
		started:   time.Now(),
	}
	return s, nil
}

// handler wraps the routes with the security headers and, if the dashboard
// is served under a base path, strips it from every incoming request before
// they reach the routes below, which are registered at their bare paths:
// docs/running-nops.md#under-a-sub-path has the reasoning. /healthz and
// /metrics stay reachable at the bare path too, without the prefix, since an
// orchestrator's health check and a Prometheus scrape hit the task's own port
// directly.
func (s *server) handler() http.Handler {
	h := securityHeaders(s.routes(), s.tls)
	if s.basePath == "" {
		return h
	}
	stripped := http.StripPrefix(s.basePath, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || (s.metrics != nil && r.URL.Path == "/metrics") {
			h.ServeHTTP(w, r)
			return
		}
		stripped.ServeHTTP(w, r)
	})
}

// parseTemplates parses every template once, shared by New (fail loud at
// startup) and the render smoke test (server_test.go).
func parseTemplates() (*template.Template, error) {
	tmpl, err := template.New("").Funcs(templateFuncs).ParseFS(templateFiles, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	return tmpl, nil
}

// metricsRoute is /metrics: open with the ACL off, since a scrape only reads
// and there is nobody to name; with it on, a token that has the metrics
// capability, answered like /api/ (401 without a valid token, 403 without it).
func (s *server) metricsRoute() http.Handler {
	if !s.aclOn {
		return s.metrics
	}
	return s.requireToken(s.guard(globally(acl.Metrics), apiForbidden, s.metrics))
}

// pageRoutes are the dashboard's routes behind a login, each through page.
func (s *server) pageRoutes() []route {
	routes := []route{
		{"GET /{$}", anyToken(), s.index},
		{"GET /repositories", anyToken(), s.repositories},
		{"GET /jobs", anyToken(), s.jobs},
		{"GET /jobs/{namespace}/{job}", inNamespace(acl.Read), s.job},
		{"GET /history", anyToken(), s.history},
		{"GET /drift", anyToken(), s.drift},
		{"GET /deployments/{id}", onDeployment(acl.Read), s.deployment},
		{"GET /deployments/{id}/status", onDeployment(acl.Read), s.deploymentStatus},
		{"POST /deployments/{id}/approve", onDeployment(acl.Approve), s.approve},
		{"POST /deployments/{id}/reject", onDeployment(acl.Approve), s.reject},
		{"POST /deployments/{id}/promote", onDeployment(acl.Promote), s.promote},
		{"POST /deployments/{id}/retry", onDeployment(acl.Retry), s.retry},
		{"POST /jobs/{namespace}/{job}/pause", inNamespace(acl.Pause), s.pause},
		{"POST /jobs/{namespace}/{job}/resume", inNamespace(acl.Pause), s.resume},
		{"POST /jobs/{namespace}/{job}/deploy-now", inNamespace(acl.DeployNow), s.deployNow},
		{"POST /jobs/{namespace}/{job}/dismiss", inNamespace(acl.Dismiss), s.dismiss},
		{"POST /jobs/{namespace}/{job}/undismiss", inNamespace(acl.Dismiss), s.undismiss},
		{"POST /pause", globally(acl.Pause), s.pauseAll},
		{"POST /resume", globally(acl.Pause), s.resumeAll},
		{"GET /admin", anyToken(), s.adminPage},
		{"GET /admin/backup", globally(acl.Backup), s.backupPage},
		{"POST /admin/backup", globally(acl.Backup), s.backupDownload},
		{"GET /admin/tokens", management(), s.tokensPage},
		{"GET /admin/tokens/new", management(), s.newTokenPage},
		{"GET /admin/policies", management(), s.policiesPage},
		{"GET /admin/policies/new", management(), s.newPolicyPage},
		{"GET /admin/policies/{name}/edit", management(), s.policyPage},
		{"GET /admin/policies/{name}/view", carriesPolicy(), s.policyView},
		{"GET /admin/binding-rules", management(), s.rulesPage},
		{"GET /admin/binding-rules/new", management(), s.newRulePage},
		{"GET /admin/changes", management(), s.changesPage},
		{"POST /admin/policies", management(), s.savePolicy},
		{"POST /admin/policies/{name}/delete", management(), s.deletePolicy},
		{"POST /admin/tokens", management(), s.createTokenForm},
		{"POST /admin/tokens/{accessor}/revoke", management(), s.revokeTokenForm},
		{"POST /admin/tokens/revoke", management(), s.revokeTokensForm},
		{"GET /admin/binding-rules/{id}/edit", management(), s.bindingRulePage},
		{"POST /admin/binding-rules", management(), s.saveBindingRule},
		{"POST /admin/binding-rules/{id}/delete", management(), s.deleteBindingRule},
	}
	if s.trigger != nil {
		routes = append(routes, route{"POST /fetch", globally(acl.Fetch), s.fetchNow})
	}
	return routes
}

func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	s.register(mux)
	return mux
}

// register adds every route of the server to mux: the open ones by hand, the
// dashboard's and the API's from their tables, each behind its login.
func (s *server) register(mux Router) {
	s.auth.Register(mux, s) // the /auth/* routes of the auth method
	mux.HandleFunc("GET "+loginPath, s.loginPage)
	s.registerCLILogin(mux)
	mux.Handle("POST "+tokenPath, s.xorigin.Handler(http.HandlerFunc(s.pasteToken)))
	mux.Handle("POST "+logoutPath, s.xorigin.Handler(http.HandlerFunc(s.logout)))

	mux.HandleFunc("GET /healthz", s.healthz)
	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metricsRoute())
	}
	if len(s.secret) > 0 {
		mux.HandleFunc("POST /webhook/git", s.webhook)
	}

	static := http.FileServerFS(s.static)
	mux.Handle("GET /static/", noStoreExempt(http.StripPrefix("/static/", static)))

	for _, r := range s.pageRoutes() {
		mux.Handle(r.pattern, s.page(r.check, r.handler))
	}

	s.apiRoutes(mux)
}

// healthz never requires a session: it is what an orchestrator or a load
// balancer probes. The body names no build: with the ACL on, a request
// without a token would learn which release runs.
func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "ok")
}

// noStoreExempt serves static assets with a cacheable header instead of the
// no-store the rest of the dashboard gets: they hold no secret and are
// embedded in the binary, so a day-long cache is safe and a new release
// simply serves new bytes at the same path.
func noStoreExempt(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		next.ServeHTTP(w, r)
	})
}

// securityHeaders adds the headers every response gets, dashboard and
// webhook alike. The dashboard has no inline script or style, so the CSP
// allows only same-origin sources; htmx.config.includeIndicatorStyles is
// turned off in the page head so it never needs 'unsafe-inline'. hsts adds
// Strict-Transport-Security, for a server that serves HTTPS itself; it leaves
// out includeSubDomains, since Nops usually sits on one host of a domain.
func securityHeaders(next http.Handler, hsts bool) http.Handler {
	const csp = "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; " +
		"form-action 'self'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
