package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/music-gang/nops/internal/engine"
	"github.com/music-gang/nops/internal/gitwatch"
	"github.com/music-gang/nops/internal/meta"
	"github.com/music-gang/nops/internal/store"
)

func diffJSON(t *testing.T, d *api.JobDiff) string {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sampleDiff changes one job field and, inside task group g / task t, two more.
func sampleDiff() *api.JobDiff {
	return &api.JobDiff{
		Type:   "Edited",
		Fields: []*api.FieldDiff{{Type: "Edited", Name: "Priority", Old: "50", New: "60"}},
		TaskGroups: []*api.TaskGroupDiff{{
			Type: "Edited", Name: "g",
			Tasks: []*api.TaskDiff{{
				Type: "Edited", Name: "t",
				Fields:  []*api.FieldDiff{{Type: "Added", Name: "Env[FOO]", Old: "", New: "<redacted>"}},
				Objects: []*api.ObjectDiff{{Type: "Edited", Name: "Resources", Fields: []*api.FieldDiff{{Type: "Deleted", Name: "CPU", Old: "100"}}}},
			}},
		}},
	}
}

// -- helpers -----------------------------------------------------------------

func TestRelative(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		ago  time.Duration
		want string
	}{
		{-time.Hour, "just now"}, // a clock a little ahead of ours
		{0, "just now"},
		{59 * time.Second, "just now"},
		{time.Minute, "1m ago"},
		{59*time.Minute + 59*time.Second, "59m ago"},
		{time.Hour, "1h ago"},
		{23 * time.Hour, "23h ago"},
		{24 * time.Hour, "1d ago"},
		{29 * 24 * time.Hour, "29d ago"},
		{30 * 24 * time.Hour, "2026-08-25"},
		{400 * 24 * time.Hour, "2025-08-20"},
	} {
		if got := relative(now, now.Add(-c.ago)); got != c.want {
			t.Errorf("relative(%v ago) = %q, want %q", c.ago, got, c.want)
		}
	}
}

func TestWhen(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	_ = ts
	s := &server{now: func() time.Time { return testNow }}
	if got := s.when(time.Time{}); got != (timeView{}) {
		t.Errorf("when(zero) = %+v, want the zero timeView", got)
	}
	got := s.when(testNow.Add(-90 * time.Minute))
	if got.Rel != "1h ago" || got.Full != "2026-01-02 02:34:05 UTC" || got.ISO != "2026-01-02T02:34:05Z" {
		t.Errorf("when = %+v", got)
	}
}

func TestDayLabel(t *testing.T) {
	today := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC), "Today"},
		{time.Date(2026, 9, 24, 23, 59, 0, 0, time.UTC), "Today"},
		{time.Date(2026, 9, 23, 23, 59, 0, 0, time.UTC), "Yesterday"},
		{time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC), "Tue, 22 Sep 2026"},
	} {
		if got := dayLabel(today, c.t); got != c.want {
			t.Errorf("dayLabel(%v) = %q, want %q", c.t, got, c.want)
		}
	}
}

func TestShort(t *testing.T) {
	for _, c := range []struct {
		n    int
		in   string
		want string
	}{{12, "0123456789abcdef", "0123456789ab"}, {12, "short", "short"}, {8, "", ""}, {3, "abc", "abc"}} {
		if got := short(c.n, c.in); got != c.want {
			t.Errorf("short(%d, %q) = %q, want %q", c.n, c.in, got, c.want)
		}
	}
}

func TestDuration(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{10 * time.Minute, "10m"},
		{5 * time.Minute, "5m"},
		{time.Hour, "1h"},
		{90 * time.Minute, "1h30m"},
		{time.Minute + 30*time.Second, "1m30s"},
		{45 * time.Second, "45s"},
		{10 * time.Second, "10s"},
		{20 * time.Hour, "20h"},
		{0, "0s"},
	} {
		if got := duration(c.d); got != c.want {
			t.Errorf("duration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestPlanSteps(t *testing.T) {
	d := sampleDeployment()
	steps := planSteps(d, sampleHooks(), 2*time.Hour)
	kinds := make([]string, len(steps))
	for i, st := range steps {
		kinds[i] = st.Kind
	}
	if got := strings.Join(kinds, ","); got != "pre,register,health,post" {
		t.Fatalf("steps = %s, want pre,register,health,post", got)
	}
	if steps[0].Job != "web-migrate" || steps[0].Timeout != "10m" || steps[3].Job != "web-smoke" {
		t.Errorf("hooks = %+v / %+v", steps[0], steps[3])
	}
	if steps[0].Revision != "0a1b2c3d" || steps[3].Revision != "9f8e7d6c" {
		t.Errorf("revisions = %q / %q, want the 8 hex of each frozen hook", steps[0].Revision, steps[3].Revision)
	}
	if steps[2].Timeout != "2h" {
		t.Errorf("health step timeout = %q, want the apply timeout 2h", steps[2].Timeout)
	}
	if !strings.Contains(steps[1].Text, "index 42") {
		t.Errorf("register step = %q, want the CAS index", steps[1].Text)
	}

	d.CASIndex = 0
	d.JobSpec = `{"ID":"web"}`
	steps = planSteps(d, nil, 2*time.Hour)
	if len(steps) != 2 || !strings.HasPrefix(steps[0].Text, "Create the job") {
		t.Errorf("a new job with no hooks: steps %+v; want create + health", steps)
	}

	// Several hooks in a phase come out in the order they were frozen, and one
	// whose spec cannot be read is still listed, without a timeout.
	steps = planSteps(d, []store.DeploymentHook{
		{Phase: "pre", Position: 0, HookID: "backup", Revision: "backup-11111111", JobSpec: `{"Meta":{"nops_role":"hook","nops_timeout":"30m"}}`},
		{Phase: "pre", Position: 1, HookID: "migrate", Revision: "migrate-22222222", JobSpec: "not json"},
		{Phase: "post", Position: 0, HookID: "smoke", Revision: "smoke-33333333", JobSpec: `{}`},
		{Phase: "post", Position: 1, HookID: "notify", Revision: "notify-44444444", JobSpec: `{}`},
	}, 2*time.Hour)
	var seq []string
	for _, st := range steps {
		seq = append(seq, st.Kind+":"+st.Job)
	}
	if got := strings.Join(seq, " "); got != "pre:backup pre:migrate register: health: post:smoke post:notify" {
		t.Errorf("steps = %s", got)
	}
	if steps[0].Timeout != "30m" || steps[1].Timeout != "" {
		t.Errorf("timeouts = %q / %q, want the hook's own and none for an unreadable spec", steps[0].Timeout, steps[1].Timeout)
	}
}

// -- Overview ------------------------------------------------------------------

func TestOverviewEmpty(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	page := ts.get("/")
	mustContain(t, page, "Overview", "Nothing needs your attention.", "No deployment is in progress.",
		"No deployment has completed yet.", "no commit read yet", "waiting for the first cycle")
	mustNotContain(t, page, specMarker)
}

// TestOverviewRecentlyCompleted covers the section a completed deployment
// moves into once it drops out of "In progress" (#46): it is listed, linked,
// and ordered exactly as the store returns it (newest completion first,
// Store.ListRecentCompleted's job).
func TestOverviewRecentlyCompleted(t *testing.T) {
	c1 := dep("c1", "web", store.StateCompleted, time.Hour)
	c2 := dep("c2", "db", store.StateCompleted, 3*time.Hour)
	ts := newTestServer(t, &fakeStore{recent: []*store.Deployment{c1, c2}}, &fakeEngine{}, "")

	page := ts.get("/")
	mustContain(t, page, "Recently completed", `href="/deployments/c1"`, `href="/deployments/c2"`, "1h ago", "3h ago")
	mustNotContain(t, page, "No deployment has completed yet.", specMarker)
	if strings.Index(page, `href="/deployments/c1"`) > strings.Index(page, `href="/deployments/c2"`) {
		t.Error("recently completed deployments are not shown in the store's own order")
	}
}

func TestOverviewGitAndCycle(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{
		At: testNow.Add(-30 * time.Second), Duration: 250 * time.Millisecond, Managed: 3,
	}}, "")
	ts.git.snap = gitwatch.Snapshot{Commit: "0123456789abcdef", Subject: "fix: the thing", Author: "Iacopo", CommittedAt: testNow.Add(-2 * time.Hour)}
	ts.git.status = gitwatch.Status{CheckedAt: testNow.Add(-3 * time.Minute)}

	page := ts.get("/")
	mustContain(t, page,
		`href="https://git.test/commit/0123456789abcdef"`, "0123456", "fix: the thing", "Iacopo", "2h ago",
		"checked", "3m ago",
		"took 250ms", "3 managed jobs", `<span class="pill state-success">OK</span>`,
		`action="/fetch"`, "Fetch now")
	mustNotContain(t, page, "flash--error", "flash--warn", "degraded", "aborted")
}

func TestOverviewLivePolls(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	page := ts.get("/")
	mustContain(t, page, `id="live"`, `hx-get="/"`, `hx-trigger="every 5s"`, `hx-select="#live"`, `hx-swap="outerHTML"`,
		// hx-select and hx-swap must not leak to a boosted link or form inside
		// #live (a nav link, Fetch now, a Retry button): without this, following
		// one picks #live out of the destination page instead of the whole body.
		`hx-disinherit="hx-select hx-swap"`)
}

func TestOverviewFetchNowNeedsATrigger(t *testing.T) {
	// A dashboard built with no trigger does not offer what it cannot do.
	a := newTestAuth(t)
	tokens := openTestStore(t)
	h, err := New(Options{Auth: a, Store: &fakeStore{}, Engine: &fakeEngine{}, Git: &fakeGit{}, Access: tokens, Log: slogDiscard()})
	if err != nil {
		t.Fatal(err)
	}
	rec := doWith(h, "GET", "/", mintSession(t, tokens, false, "alice"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	mustNotContain(t, rec.Body.String(), "Fetch now", `action="/fetch"`)
}

func TestOverviewGitFailure(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	ts.git.snap = gitwatch.Snapshot{Commit: "0123456789abcdef"}
	ts.git.status = gitwatch.Status{CheckedAt: testNow.Add(-3 * time.Hour), Error: "authentication required", ErrorAt: testNow.Add(-2 * time.Minute)}

	page := ts.get("/")
	mustContain(t, page, "The last poll of the repository failed", "2m ago", "working from the last commit it read", "authentication required", "3h ago")
}

func TestOverviewSeveralRepositories(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	ts.git.snap = gitwatch.Snapshot{Repository: "default", Commit: "0123456789abcdef", Subject: "fix: the thing"}
	ts.git.status = gitwatch.Status{CheckedAt: testNow.Add(-time.Minute)}
	ts.git.more = []gitwatch.Repo{{Name: "apps", Snapshot: gitwatch.Snapshot{Repository: "apps", Commit: "fedcba9876543210", Subject: "feat: web"},
		Status: gitwatch.Status{CheckedAt: testNow.Add(-3 * time.Hour), Error: "authentication required", ErrorAt: testNow.Add(-2 * time.Minute)}}}

	page := ts.get("/")
	mustContain(t, page, "2 repositories", "1 failing", `href="/repositories"`,
		"The last poll of the repository apps failed", "authentication required")
	mustNotContain(t, page, "fix: the thing", "feat: web")
	if n := strings.Count(page, "Fetch all"); n != 1 || strings.Contains(page, "Fetch now") {
		t.Errorf("%d Fetch all buttons, and Fetch now: %v; want one Fetch all for every repository", n, strings.Contains(page, "Fetch now"))
	}
	if n := strings.Count(page, "flash--error"); n != 1 {
		t.Errorf("%d error flashes, want 1: only apps failed", n)
	}
}

func TestRepositoriesPage(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	ts.git.snap = gitwatch.Snapshot{Repository: "default", Commit: "0123456789abcdef", Subject: "fix: the thing"}
	ts.git.status = gitwatch.Status{CheckedAt: testNow.Add(-time.Minute)}
	ts.git.more = []gitwatch.Repo{{Name: "apps", Snapshot: gitwatch.Snapshot{Repository: "apps", Commit: "fedcba9876543210", Subject: "feat: web"},
		Status: gitwatch.Status{CheckedAt: testNow.Add(-3 * time.Hour), Error: "authentication required", ErrorAt: testNow.Add(-2 * time.Minute)}}}

	page := ts.get("/repositories")
	mustContain(t, page,
		`href="https://git.test/commit/0123456789abcdef"`, "fix: the thing",
		`href="https://git.test/apps/commit/fedcba9876543210"`, "feat: web",
		"The last poll of the repository apps failed", "authentication required")
	if n := strings.Count(page, "flash--error"); n != 1 {
		t.Errorf("%d error flashes, want 1: only apps failed", n)
	}
}

func TestRepositoriesPageWithOneRepository(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	ts.git.snap = gitwatch.Snapshot{Repository: "default", Commit: "0123456789abcdef", Subject: "fix: the thing"}
	page := ts.get("/repositories")
	mustContain(t, page, "fix: the thing", "default")
	if n := strings.Count(page, "strip__row"); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestOverviewOneRepositoryHasNoName(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	ts.git.snap = gitwatch.Snapshot{Repository: "default", Commit: "0123456789abcdef"}
	page := ts.get("/")
	mustNotContain(t, page, `<span class="muted">default</span>`, "repositories")
	mustContain(t, page, "Fetch now")
}

func TestDeploymentPageLinksTheCommitOfItsRepository(t *testing.T) {
	d := sampleDeployment()
	d.Repository = "apps"
	ts := newTestServer(t, &fakeStore{deployment: d, hooks: sampleHooks()}, &fakeEngine{}, "")
	page := ts.get("/deployments/d1")
	if n := strings.Count(page, `href="https://git.test/apps/commit/abc123def456"`); n != 2 {
		t.Errorf("%d links to the commit in apps, want 2 (header and Details)", n)
	}
	mustContain(t, page, "<dt>Repository</dt><dd>apps</dd>")
}

func TestOverviewCycleProblems(t *testing.T) {
	t.Run("aborted", func(t *testing.T) {
		ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{At: testNow, Error: "disk on fire"}}, "")
		mustContain(t, ts.get("/"), "aborted", "The last cycle stopped: disk on fire")
	})
	t.Run("degraded", func(t *testing.T) {
		ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{At: testNow, Managed: 5, Skipped: 2, Unparsed: 1}}, "")
		page := ts.get("/")
		mustContain(t, page, "degraded", "couldn't read or plan 2 jobs in Nomad", `href="/jobs?state=nomad-error"`, "1 file in the repository could not be parsed", "5 managed jobs")
		mustNotContain(t, page, "aborted")
	})
	t.Run("one of each is singular", func(t *testing.T) {
		ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{At: testNow, Managed: 1, Skipped: 1, Unparsed: 1}}, "")
		mustContain(t, ts.get("/"), "1 managed job", "couldn't read or plan 1 job in Nomad", "1 file in the repository could not be parsed by Nomad and is ignored")
	})
}

func TestOverviewNeedsAttention(t *testing.T) {
	pending := dep("d1", "web", store.StatePendingApproval, time.Hour)
	applying := dep("d2", "db", store.StateApplying, 5*time.Minute)

	failedRecent := dep("f1", "api", store.StateFailed, 2*time.Hour)
	failedRecent.Error = "pre-hook failed"
	failedRetried := dep("f2", "old1", store.StateFailed, 2*time.Hour)
	failedRetried.RetriedAt = testNow.Add(-time.Hour)
	failedOld := dep("f3", "old2", store.StateFailed, 8*24*time.Hour)
	blocker := dep("blk", "web2", store.StateFailed, 3*time.Hour)
	completed := dep("c1", "fine", store.StateCompleted, time.Hour)

	st := &fakeStore{
		active: []*store.Deployment{pending, applying},
		latest: []*store.Deployment{failedRecent, failedRetried, failedOld, blocker, completed},
	}
	en := &fakeEngine{observations: []engine.Observation{
		{JobID: "web2", Namespace: "default", Policy: meta.PolicyApproval, Drift: true, BlockedBy: "blk", BlockedReason: "failed on the same live job; push a new commit or retry it"},
		{JobID: "bad", Namespace: "default", Issues: []meta.Issue{
			{Severity: meta.SeverityWarn, Key: "nops_pre_hook_timeout", Message: "a warning"},
			{Severity: meta.SeverityError, Key: "nops_policy", Message: "unknown value"},
		}},
		{JobID: "batch", Namespace: "default", Policy: meta.PolicyNone, Drift: true}, // drift under "none" is its policy, not news
	}}
	ts := newTestServer(t, st, en, "")

	page := ts.get("/")
	mustContain(t, page,
		// approval: what it is, the subject, where to go
		"Needs approval", `href="/deployments/d1"`, "feat(web): scale up", ">Review<",
		// blocked: the reason and the retry, which comes back to the Overview
		"Blocked", "failed on the same live job; push a new commit or retry it", `action="/deployments/blk/retry"`, `name="back" value="overview"`,
		// a failure nobody dealt with
		"pre-hook failed", `href="/deployments/f1"`,
		// invalid meta names the error, not the warning
		"nops_policy: unknown value",
		// in progress
		"In progress", "Applying", "default/db")
	mustNotContain(t, page,
		"old1", "old2", // retried, and too old
		"a warning", "default/batch", "default/fine",
		specMarker)
	if n := strings.Count(page, `>Failed<`); n != 1 {
		t.Errorf("%d Failed lines, want 1: the failure that blocks web2 is listed once, as Blocked", n)
	}
	if n := strings.Count(page, "Retry</button>"); n != 1 {
		t.Errorf("%d Retry buttons, want 1", n)
	}

	// Most urgent first: approvals, blocked, failures, invalid meta.
	order := []string{"Needs approval", ">Blocked<", ">Failed<", ">Invalid meta<"}
	last := -1
	for _, want := range order {
		i := strings.Index(page, want)
		if i < 0 || i < last {
			t.Fatalf("%q is at %d, after %d: the list is not ordered %v", want, i, last, order)
		}
		last = i
	}
}

func TestOverviewErrors(t *testing.T) {
	for name, st := range map[string]*fakeStore{
		"active": {activeErr: fmt.Errorf("database is locked")},
		"latest": {latestErr: fmt.Errorf("database is locked")},
		"recent": {recentErr: fmt.Errorf("database is locked")},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, st, &fakeEngine{}, "")
			rec := ts.do("GET", "/", nil, ts.session("alice"))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500", rec.Code)
			}
			mustNotContain(t, rec.Body.String(), "database is locked")
			mustContain(t, ts.logs.String(), "level=ERROR", "database is locked")
		})
	}
}

// -- Jobs ----------------------------------------------------------------------

func TestJobSync(t *testing.T) {
	errIssue := []meta.Issue{{Severity: meta.SeverityError, Key: "k"}}
	warnIssue := []meta.Issue{{Severity: meta.SeverityWarn, Key: "k"}}
	st := func(s store.State) *store.Deployment { return &store.Deployment{State: s} }

	for _, c := range []struct {
		name   string
		obs    engine.Observation
		latest *store.Deployment
		want   syncKey
	}{
		{"nothing to say", engine.Observation{}, nil, syncInSync},
		{"in sync after a deployment", engine.Observation{}, st(store.StateCompleted), syncInSync},
		{"drift and nobody on it", engine.Observation{Drift: true}, nil, syncDrift},
		{"drift after a failure with a new commit not yet seen", engine.Observation{Drift: true}, st(store.StateFailed), syncDrift},
		{"waiting for a decision", engine.Observation{Drift: true}, st(store.StatePendingApproval), syncPending},
		{"detected", engine.Observation{Drift: true}, st(store.StateDetected), syncDeploying},
		{"pre-hook", engine.Observation{Drift: true}, st(store.StatePreHook), syncDeploying},
		{"applying", engine.Observation{Drift: true}, st(store.StateApplying), syncDeploying},
		{"post-hook", engine.Observation{Drift: true}, st(store.StatePostHook), syncDeploying},
		{"blocked", engine.Observation{Drift: true, BlockedBy: "x"}, st(store.StateFailed), syncBlocked},
		{"a warning is not invalid", engine.Observation{Issues: warnIssue}, nil, syncInSync},
		{"an error is invalid", engine.Observation{Issues: errIssue}, nil, syncInvalid},
		{"invalid beats blocked", engine.Observation{Issues: errIssue, BlockedBy: "x"}, nil, syncInvalid},
		{"blocked beats pending", engine.Observation{BlockedBy: "x"}, st(store.StatePendingApproval), syncBlocked},
		{"pending beats drift", engine.Observation{Drift: true}, st(store.StatePendingApproval), syncPending},
		{"a Nomad error beats pending and a pause", engine.Observation{NomadError: "plan job: x", Hold: &engine.Hold{Kind: engine.HoldPaused}}, st(store.StatePendingApproval), syncNomad},
		{"invalid beats a Nomad error", engine.Observation{Issues: errIssue, NomadError: "plan job: x"}, nil, syncInvalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := jobSync(c.obs, c.latest); got != c.want {
				t.Errorf("jobSync = %q, want %q", got, c.want)
			}
		})
	}

	for _, k := range syncOrder {
		if !k.valid() || k.label() == "" || !strings.HasPrefix(k.class(), "state-") {
			t.Errorf("sync state %q has no label or class", k)
		}
	}
	if syncKey("nope").valid() || syncKey("").valid() {
		t.Error("an unknown sync state is valid")
	}
}

func jobsFixture() (*fakeStore, *fakeEngine) {
	pending := dep("d1", "web", store.StatePendingApproval, time.Hour)
	done := dep("d2", "db", store.StateCompleted, 26*time.Hour)
	st := &fakeStore{latest: []*store.Deployment{pending, done}}
	en := &fakeEngine{observations: []engine.Observation{
		{JobID: "batch", Namespace: "default", Policy: meta.PolicyNone, Drift: true, FilePath: "batch.nomad.hcl", ObservedAt: testNow.Add(-time.Minute)},
		{JobID: "bad", Namespace: "default", FilePath: "bad.nomad.hcl", Policy: meta.PolicyNone, Issues: []meta.Issue{{Severity: meta.SeverityError, Key: "nops_policy", Message: "m"}}},
		{JobID: "db", Namespace: "default", Policy: meta.PolicyAuto, FilePath: "db.nomad.hcl"},
		{JobID: "web", Namespace: "default", Policy: meta.PolicyApproval, Drift: true, FilePath: "apps/web.nomad.hcl",
			Issues: []meta.Issue{{Severity: meta.SeverityWarn, Key: "k", Message: "m"}}},
		{JobID: "stuck", Namespace: "default", Policy: meta.PolicyAuto, Drift: true, BlockedBy: "x", BlockedReason: "failed on the same live job; push a new commit or retry it"},
	}}
	return st, en
}

func TestJobsPage(t *testing.T) {
	ts := newTestServer(t, func() *fakeStore { st, _ := jobsFixture(); return st }(), func() *fakeEngine { _, en := jobsFixture(); return en }(), "")
	page := ts.get("/jobs")

	mustContain(t, page,
		"Jobs", `href="/jobs/default/web"`, `href="/jobs/default/batch"`,
		// every sync state that is present
		"Awaiting approval", "In sync", "Drift", "Invalid meta", "Blocked",
		// policies, files, the last deployment
		"apps/web.nomad.hcl", "batch.nomad.hcl", ">approval<", ">none<", `href="/deployments/d1"`, "1h ago", "1d ago", "never",
		// what is under the state
		"failed on the same live job; push a new commit or retry it", "1 meta warning",
		// the filter, with counts
		`href="/jobs"`, `href="/jobs?state=drift"`, `href="/jobs?state=blocked"`)
	mustNotContain(t, page, specMarker, `href="/jobs?state=deploying"`) // no deploying job: no chip
	if n := strings.Count(page, `class="row__title"`); n != 5 {
		t.Errorf("%d rows, want 5", n)
	}
}

func TestJobsPageFilter(t *testing.T) {
	newServer := func() *testServer {
		st, en := jobsFixture()
		return newTestServer(t, st, en, "")
	}

	page := newServer().get("/jobs?state=drift")
	mustContain(t, page, `href="/jobs/default/batch"`, `is-active" href="/jobs?state=drift"`)
	mustNotContain(t, page, `href="/jobs/default/db"`, `href="/jobs/default/web"`)
	if n := strings.Count(page, `class="row__title"`); n != 1 {
		t.Errorf("%d rows for the drift filter, want 1", n)
	}

	// Not one of ours: a 400 that says why, with the way back.
	ts := newServer()
	rec := ts.do("GET", "/jobs?state=who-knows", nil, ts.session("alice"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown filter: status %d, want 400", rec.Code)
	}
	mustContain(t, rec.Body.String(), "is not a sync state", `<a href="/jobs">Show everything</a>`)

	// A known state with no job: an empty page that still says which filter it is.
	page = newServer().get("/jobs?state=deploying")
	mustContain(t, page, "No job matches this filter.", `is-active" href="/jobs?state=deploying"`)
}

func TestJobsPageLivePollsKeepItsFilter(t *testing.T) {
	st, en := jobsFixture()
	ts := newTestServer(t, st, en, "")
	page := ts.get("/jobs?state=drift")
	mustContain(t, page, `id="live"`, `hx-get="/jobs?state=drift"`, `hx-trigger="every 5s"`, `hx-select="#live"`, `hx-disinherit="hx-select hx-swap"`)
}

func TestJobsPageEmptyAndErrors(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	mustContain(t, ts.get("/jobs"), "No managed job observed yet.")

	ts = newTestServer(t, &fakeStore{latestErr: fmt.Errorf("database is locked")}, &fakeEngine{}, "")
	rec := ts.do("GET", "/jobs", nil, ts.session("alice"))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "database is locked") {
		t.Errorf("status %d, body leaks the error: %v", rec.Code, strings.Contains(rec.Body.String(), "database is locked"))
	}
}

// -- Job -----------------------------------------------------------------------

func TestJobPage(t *testing.T) {
	pending := dep("d1", "web", store.StatePendingApproval, time.Hour)
	older := dep("d0", "web", store.StateCompleted, 30*time.Hour)
	older.CommitSubject = ""
	st := &fakeStore{byJob: []*store.Deployment{pending, older}}
	en := &fakeEngine{observations: []engine.Observation{{
		JobID: "web", Namespace: "default", Policy: meta.PolicyApproval, Drift: true, Repository: "infra", FilePath: "apps/web.nomad.hcl",
		PlanDiff: diffJSON(t, sampleDiff()), ObservedAt: testNow.Add(-2 * time.Minute),
		PreHooks: []engine.HookRef{{JobID: "web-migrate", Timeout: 10 * time.Minute}},
		Issues:   []meta.Issue{{Severity: meta.SeverityWarn, Key: "nops_post_hook_timeout", Message: "unusual value"}},
	}}}
	ts := newTestServer(t, st, en, "")

	page := ts.get("/jobs/default/web")
	mustContain(t, page,
		"default/web", "Awaiting approval", "infra: apps/web.nomad.hcl", "2m ago",
		// the hooks it declares
		"web-migrate", "10m", ">none<",
		// the drift, summarized and in full
		"3 field changes", "+1 added", "~1 edited", "removed", "Priority", "Env[FOO]", "&lt;redacted&gt;",
		// meta issues
		"Meta issues", "nops_post_hook_timeout", "unusual value",
		// its deployments, newest first
		`href="/deployments/d1"`, `href="/deployments/d0"`, "feat(web): scale up", "no commit message")
	mustNotContain(t, page, specMarker, "Blocked.", "Retry", "layout--single") // it has its side column
	if strings.Index(page, `href="/deployments/d1"`) > strings.Index(page, `href="/deployments/d0"`) {
		t.Error("deployments are not listed newest first")
	}
}

func TestJobPageLiveRegionsKeepTheDriftDiffStatic(t *testing.T) {
	en := &fakeEngine{observations: []engine.Observation{{
		JobID: "web", Namespace: "default", Policy: meta.PolicyApproval, Drift: true, FilePath: "apps/web.nomad.hcl",
		PlanDiff: diffJSON(t, sampleDiff()),
	}}}
	ts := newTestServer(t, &fakeStore{}, en, "")
	page := ts.get("/jobs/default/web")

	self := `hx-get="/jobs/default/web"`
	mustContain(t, page,
		`id="live-head"`, `id="live-deployments"`, `id="live-details"`, self,
		`hx-trigger="every 5s"`, `hx-select="#live-head"`, `hx-select="#live-deployments"`, `hx-select="#live-details"`)
	// Each region must stop hx-select/hx-swap from leaking to a boosted link or
	// form inside it (Retry, a deployment row link): otherwise following one
	// picks the wrong fragment out of the destination page and it renders blank
	// or loses its chrome.
	if n := strings.Count(page, `hx-disinherit="hx-select hx-swap"`); n != 3 {
		t.Errorf("%d live regions disinherit hx-select/hx-swap, want 3", n)
	}

	// The diff is between the head and the deployments region, in neither: a
	// poll must not reset the <details> a person opened or closed in it.
	head, drift, deployments := strings.Index(page, `id="live-head"`), strings.Index(page, "Priority"), strings.Index(page, `id="live-deployments"`)
	if !(head < drift && drift < deployments) {
		t.Error("the drift diff is not between the head and the deployments live regions, or is inside one of them")
	}
}

func TestJobPageListsSeveralHooksInOrder(t *testing.T) {
	en := &fakeEngine{observations: []engine.Observation{{
		JobID: "db", Namespace: "default", Policy: meta.PolicyAuto, FilePath: "db.nomad.hcl",
		PreHooks:  []engine.HookRef{{JobID: "db-backup", Timeout: 30 * time.Minute}, {JobID: "db-migrate", Timeout: 5 * time.Minute}},
		PostHooks: []engine.HookRef{{JobID: "db-smoke"}, {JobID: "db-notify", Timeout: time.Minute}},
	}}}
	ts := newTestServer(t, &fakeStore{}, en, "")

	page := ts.get("/jobs/default/db")
	mustContain(t, page, "Pre-hooks", "Post-hooks", "db-backup", "30m", "db-migrate", "db-smoke", "db-notify")
	for _, pair := range [][2]string{{"db-backup", "db-migrate"}, {"db-smoke", "db-notify"}} {
		if strings.Index(page, pair[0]) > strings.Index(page, pair[1]) {
			t.Errorf("%s is listed after %s: hooks are shown in the order they run", pair[0], pair[1])
		}
	}
	// A hook that is not in the repository has no timeout to show.
	mustNotContain(t, page, "db-smoke</span> <span class=\"muted\">")
}

func TestDeploymentPageShowsEveryHookInOrder(t *testing.T) {
	d := sampleDeployment()
	st := &fakeStore{
		deployment: d,
		hooks: []store.DeploymentHook{
			{Phase: "pre", Position: 0, HookID: "web-backup", Revision: "web-backup-11111111", JobSpec: `{"Meta":{"nops_role":"hook","nops_timeout":"30m"}}`},
			{Phase: "pre", Position: 1, HookID: "web-migrate", Revision: "web-migrate-22222222", JobSpec: `{"Meta":{"nops_role":"hook"}}`},
			{Phase: "post", Position: 0, HookID: "web-smoke", Revision: "web-smoke-33333333", JobSpec: `{"Meta":{"nops_role":"hook"}}`},
		},
		hookRuns: map[string]*store.HookRun{
			"d1/post/0": {Phase: "post", Position: 0, HookJobID: "web-smoke-33333333", State: store.HookRunning, StartedAt: testNow},
			"d1/pre/1":  {Phase: "pre", Position: 1, HookJobID: "web-migrate-22222222", State: store.HookSucceeded, StartedAt: testNow, FinishedAt: testNow},
			"d1/pre/0":  {Phase: "pre", Position: 0, HookJobID: "web-backup-11111111", State: store.HookSucceeded, StartedAt: testNow, FinishedAt: testNow},
		},
	}
	ts := newTestServer(t, st, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page, "@11111111", "timeout 30m", "@22222222", "@33333333")
	// The plan, and then the runs, list the hooks in the order they run.
	for _, order := range [][]string{
		{"web-backup", "web-migrate", "Update the job", "Wait for the new version", "web-smoke"},
		{"web-backup-11111111", "web-migrate-22222222", "web-smoke-33333333"},
	} {
		last := -1
		for _, want := range order {
			i := strings.Index(page[max(last, 0):], want)
			if i < 0 {
				t.Fatalf("%q is not after the previous one in %v", want, order)
			}
			last = max(last, 0) + i
		}
	}
}

func TestJobPageInSync(t *testing.T) {
	en := &fakeEngine{observations: []engine.Observation{{JobID: "db", Namespace: "default", Policy: meta.PolicyAuto, FilePath: "db.nomad.hcl"}}}
	ts := newTestServer(t, &fakeStore{}, en, "")
	page := ts.get("/jobs/default/db")
	mustContain(t, page, "In sync", "In sync with git.", "This job never had a deployment.")
	mustNotContain(t, page, "Meta issues", "field change")
}

func TestJobPageBlockedOffersARetryThatComesBack(t *testing.T) {
	failed := dep("d1", "web", store.StateFailed, time.Hour)
	st := &fakeStore{byJob: []*store.Deployment{failed}}
	en := &fakeEngine{observations: []engine.Observation{{
		JobID: "web", Namespace: "default", Policy: meta.PolicyAuto, Drift: true,
		BlockedBy: "d1", BlockedReason: "failed on the same live job; push a new commit or retry it",
	}}}
	ts := newTestServer(t, st, en, "")

	page := ts.get("/jobs/default/web")
	mustContain(t, page, "Blocked.", "failed on the same live job; push a new commit or retry it", `href="/deployments/d1"`,
		`action="/deployments/d1/retry"`, `name="back" value="job"`, "Retry</button>")
}

func TestJobPageOnlyDeploymentsRemain(t *testing.T) {
	st := &fakeStore{byJob: []*store.Deployment{dep("d1", "gone", store.StateCompleted, time.Hour)}}
	ts := newTestServer(t, st, &fakeEngine{}, "")
	page := ts.get("/jobs/default/gone")
	mustContain(t, page, "default/gone", "Not in the repository any more", `href="/deployments/d1"`, "layout--single")
	mustNotContain(t, page, "Drift", "Details", "Retry")
}

func TestJobPageErrors(t *testing.T) {
	t.Run("unknown job", func(t *testing.T) {
		ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
		rec := ts.do("GET", "/jobs/default/nope", nil, ts.session("alice"))
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "This job does not exist.") {
			t.Errorf("status %d, body %s", rec.Code, rec.Body)
		}
	})
	t.Run("store error", func(t *testing.T) {
		ts := newTestServer(t, &fakeStore{byJobErr: fmt.Errorf("database is locked")}, &fakeEngine{}, "")
		rec := ts.do("GET", "/jobs/default/web", nil, ts.session("alice"))
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "database is locked") {
			t.Errorf("status %d, leaks the error: %v", rec.Code, strings.Contains(rec.Body.String(), "database is locked"))
		}
		mustContain(t, ts.logs.String(), "level=ERROR", "database is locked")
	})
	t.Run("a diff that does not parse", func(t *testing.T) {
		en := &fakeEngine{observations: []engine.Observation{{JobID: "web", Namespace: "default", Drift: true, PlanDiff: "not json"}}}
		ts := newTestServer(t, &fakeStore{}, en, "")
		rec := ts.do("GET", "/jobs/default/web", nil, ts.session("alice"))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500", rec.Code)
		}
		mustContain(t, ts.logs.String(), "level=ERROR")
	})
}

// -- Activity ------------------------------------------------------------------

func TestActivityPage(t *testing.T) {
	active := dep("a1", "web", store.StatePendingApproval, 30*time.Minute)
	completed := dep("c1", "db", store.StateCompleted, 25*time.Hour)
	completed.DecidedBy = "alice"
	failed := dep("f1", "api", store.StateFailed, 4*24*time.Hour)
	failed.Error = "apply did not become healthy"
	st := &fakeStore{active: []*store.Deployment{active}, history: []*store.Deployment{completed, failed}}
	ts := newTestServer(t, st, &fakeEngine{}, "")

	page := ts.get("/history")
	mustContain(t, page, "Activity", "Today", "Yesterday", "Mon, 29 Dec 2025",
		`href="/deployments/a1"`, `href="/deployments/c1"`, `href="/deployments/f1"`,
		"apply did not become healthy", "alice", "feat(web): scale up")
	mustNotContain(t, page, specMarker, "Only the most recent")
	if !(strings.Index(page, "Today") < strings.Index(page, "Yesterday") && strings.Index(page, "Yesterday") < strings.Index(page, "Mon, 29 Dec 2025")) {
		t.Error("days are not newest first")
	}
}

func TestActivityFilter(t *testing.T) {
	active := dep("a1", "web", store.StatePendingApproval, 30*time.Minute)
	completed := dep("c1", "db", store.StateCompleted, time.Hour)
	failed := dep("f1", "api", store.StateFailed, 2*time.Hour)
	st := &fakeStore{active: []*store.Deployment{active}, history: []*store.Deployment{completed, failed}}
	ts := newTestServer(t, st, &fakeEngine{}, "")

	page := ts.get("/history?state=failed")
	mustContain(t, page, `href="/deployments/f1"`, `is-active" href="/history?state=failed"`)
	mustNotContain(t, page, `href="/deployments/a1"`, `href="/deployments/c1"`)

	page = ts.get("/history?state=active")
	mustContain(t, page, `href="/deployments/a1"`)
	mustNotContain(t, page, `href="/deployments/c1"`)

	rec := ts.do("GET", "/history?state=nonsense", nil, ts.session("alice"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown filter: status %d, want 400", rec.Code)
	}
	mustContain(t, rec.Body.String(), "is not active or a state of a deployment")

	page = ts.get("/history?state=rejected")
	mustContain(t, page, "No deployment matches this filter.")
}

func TestActivityPageLivePollsKeepsItsFilter(t *testing.T) {
	active := dep("a1", "web", store.StatePendingApproval, 30*time.Minute)
	st := &fakeStore{active: []*store.Deployment{active}}
	ts := newTestServer(t, st, &fakeEngine{}, "")
	page := ts.get("/history?state=failed")
	mustContain(t, page, `id="live"`, `hx-get="/history?state=failed"`, `hx-trigger="every 5s"`, `hx-select="#live"`, `hx-disinherit="hx-select hx-swap"`)
}

func TestActivityEmptyLimitedAndErrors(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	mustContain(t, ts.get("/history"), "No deployment yet.")

	for name, st := range map[string]*fakeStore{
		"history": {historyErr: fmt.Errorf("database is locked")},
		"latest":  {history: []*store.Deployment{dep("h1", "web", store.StateCompleted, time.Minute)}, byJobErr: fmt.Errorf("database is locked")},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, st, &fakeEngine{}, "")
			rec := ts.do("GET", "/history", nil, ts.session("alice"))
			if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "database is locked") {
				t.Errorf("status %d, leaks the error: %v", rec.Code, strings.Contains(rec.Body.String(), "database is locked"))
			}
		})
	}
}

func TestDriftMovedToJobs(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	rec := ts.do("GET", "/drift", nil, ts.session("alice"))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/jobs" {
		t.Errorf("status %d, Location %q, want 301 to /jobs", rec.Code, rec.Header().Get("Location"))
	}
}

// -- Deployment ----------------------------------------------------------------

func TestDeploymentPage(t *testing.T) {
	d := sampleDeployment()
	d.PlanDiff = diffJSON(t, sampleDiff())
	st := &fakeStore{deployment: d, hooks: sampleHooks(),
		events: []store.Event{
			{From: "", To: store.StateDetected, Actor: "nops", Message: "detected at commit abc123def456", Time: testNow.Add(-time.Hour)},
			{From: store.StateDetected, To: store.StatePendingApproval, Actor: "nops", Message: "drift detected", Time: testNow.Add(-59 * time.Minute)},
		},
		hookRuns: map[string]*store.HookRun{"d1/pre": {Phase: "pre", HookJobID: "web-migrate", State: store.HookSucceeded,
			StartedAt: testNow.Add(-10 * time.Minute), FinishedAt: testNow.Add(-9 * time.Minute)}},
	}
	ts := newTestServer(t, st, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page,
		// the header: which job, which commit, by whom, when
		"default/web", "Pending approval", `href="/jobs/default/web"`,
		`href="https://git.test/commit/abc123def456"`, "abc123d", "feat(web): scale up", "by Iacopo", "1h ago",
		// the decision, with what it will do
		"Review", "Run the pre-hook", "web-migrate", "timeout 10m", "Wait for the new version to become healthy (timeout 10m).",
		"Run the post-hook", "web-smoke", "only if it has not changed since (index 42)",
		// which version of each hook the approval covers
		"@0a1b2c3d", "@9f8e7d6c",
		`action="/deployments/d1/approve"`, `action="/deployments/d1/reject"`, "Approve", "Reject",
		// the diff, summarized and in full
		"3 field changes", "Priority", "Env[FOO]",
		// hooks and timeline
		"pre-hook", "Succeeded", "drift detected", "Pending approval",
		// the details
		"Live index", "spec-hash-1")
	// The commit links to GitHub in the header and in the Details column alike.
	if n := strings.Count(page, `href="https://git.test/commit/abc123def456"`); n != 2 {
		t.Errorf("%d links to the commit, want 2 (header and Details)", n)
	}
	mustNotContain(t, page, specMarker, "hx-swap-oob")
	// Invariant 3: the approval is for this exact spec, in full, whatever is
	// shown short.
	mustContain(t, page, `<input type="hidden" name="spec_hash" value="spec-hash-1">`)
}

// A diff saved before a redaction rule existed is shown, on the page and in the
// API, with the rules of today.
func TestStoredDiffIsShownRedacted(t *testing.T) {
	d := sampleDeployment()
	d.PlanDiff = diffJSON(t, &api.JobDiff{Type: "Edited", TaskGroups: []*api.TaskGroupDiff{{
		Type: "Edited", Name: "g",
		Tasks: []*api.TaskDiff{{Type: "Edited", Name: "t",
			Objects: []*api.ObjectDiff{{Type: "Edited", Name: "Artifact", Fields: []*api.FieldDiff{
				{Type: "Edited", Name: "GetterOptions[sshkey]", Old: "old-ssh-key", New: "new-ssh-key"}}}}}},
	}}})
	ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page, "GetterOptions[sshkey]")
	mustNotContain(t, page, "old-ssh-key", "new-ssh-key")
	rec := ts.api("GET", "/api/deployments/d1", apiToken(t, ts, "alice", time.Time{}), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); strings.Contains(body, "old-ssh-key") || strings.Contains(body, "new-ssh-key") {
		t.Errorf("the API shows the key of a stored diff: %s", body)
	}
}

func TestDeploymentPageShortensLongHashes(t *testing.T) {
	d := sampleDeployment()
	d.SpecHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	d.EvalID = "abcdef12-3456-7890-abcd-ef1234567890"
	d.State = store.StateApplying
	ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page,
		`title="`+d.SpecHash+`">0123456789ab<`, // short in the text, whole on hover
		`title="`+d.EvalID+`">abcdef12<`)
	mustNotContain(t, page, ">"+d.SpecHash+"<", ">"+d.EvalID+"<")
}

func TestDeploymentPageFailsLoudWhenFrozenHooksCannotBeRead(t *testing.T) {
	ts := newTestServer(t, &fakeStore{deployment: sampleDeployment(), hooksErr: errors.New("disk on fire")}, &fakeEngine{}, "")
	rec := ts.do("GET", "/deployments/d1", nil, ts.session("alice"))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500: a page that cannot say what Approve will run must not offer it", rec.Code)
	}
}

// The health step gives the apply timeout of the deployment, which may be the
// job's own.
func TestDeploymentPageGivesTheApplyTimeout(t *testing.T) {
	ts := newTestServer(t, &fakeStore{deployment: sampleDeployment()}, &fakeEngine{applyTimeout: 2 * time.Hour}, "")
	mustContain(t, ts.get("/deployments/d1"), "Wait for the new version to become healthy (timeout 2h).")
}

func TestDeploymentPageFailsLoudWhenTheApplyTimeoutCannotBeRead(t *testing.T) {
	ts := newTestServer(t, &fakeStore{deployment: sampleDeployment()}, &fakeEngine{applyTimeoutErr: errors.New("bad spec")}, "")
	rec := ts.do("GET", "/deployments/d1", nil, ts.session("alice"))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", rec.Code)
	}
}

func TestDeploymentPageStepsForANewJobWithoutHooks(t *testing.T) {
	d := sampleDeployment()
	d.CASIndex, d.JobSpec = 0, `{"ID":"web"}`
	ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page, "Create the job in Nomad (it is not registered yet).", "Wait for the new version to become healthy")
	mustNotContain(t, page, "pre-hook", "post-hook")
}

func TestDeploymentPageWithoutCommitInfo(t *testing.T) {
	// A deployment created before the commit subject and author were recorded.
	d := sampleDeployment()
	d.CommitSubject, d.CommitAuthor = "", ""
	ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")
	page := ts.get("/deployments/d1")
	mustContain(t, page, "abc123d")
	mustNotContain(t, page, "by ")
}

func TestDeploymentPageNotPending(t *testing.T) {
	d := sampleDeployment()
	d.State, d.Error = store.StateFailed, "pre-hook web-migrate failed"
	d.DecidedBy, d.DecidedAt = "alice", testNow.Add(-50*time.Minute)
	d.RetriedBy, d.RetriedAt = "bob", testNow.Add(-5*time.Minute)
	ts := newTestServer(t, &fakeStore{deployment: d, events: []store.Event{
		{From: store.StateFailed, To: store.StateFailed, Actor: "bob", Message: "retry requested", Time: testNow.Add(-5 * time.Minute)},
	}}, &fakeEngine{}, "")

	page := ts.get("/deployments/d1")
	mustContain(t, page, "Failed", "pre-hook web-migrate failed", "Decided", "alice", "50m ago", "Retried", "bob", "5m ago", "retry requested")
	mustNotContain(t, page, "Approve", "Reject", "Run the pre-hook", specMarker)
}

// A deployment whose specs were dropped says so, and when.
func TestDeploymentPageSaysItsSpecsWereDropped(t *testing.T) {
	d := sampleDeployment()
	d.State = store.StateFailed
	d.SpecsDroppedAt = testNow.Add(-2 * time.Hour)
	page := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "").get("/deployments/d1")
	mustContain(t, page, "<dt>Spec</dt>", "dropped after the retention period", "2h ago")

	d.SpecsDroppedAt = time.Time{}
	mustNotContain(t, newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "").get("/deployments/d1"), "retention period")
}

// The diff is open to be reviewed and folded once there is nothing to decide,
// so a finished deployment's hooks and timeline are not pushed off the page.
func TestDeploymentPageFoldsTheDiffOnceDecided(t *testing.T) {
	pending := newTestServer(t, &fakeStore{deployment: sampleDeployment()}, &fakeEngine{}, "").get("/deployments/d1")
	mustContain(t, pending, `<details class="box fold" open>`)

	for _, st := range []store.State{store.StateApplying, store.StateFailed, store.StateCompleted} {
		d := sampleDeployment()
		d.State = st
		page := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "").get("/deployments/d1")
		mustContain(t, page, `<details class="box fold">`)
		mustNotContain(t, page, `<details class="box fold" open>`)
	}
}

// A failed deployment that holds its job back offers the retry where its
// failure is read, and only while it is the one holding it.
func TestDeploymentPageThatBlocksItsJobOffersARetry(t *testing.T) {
	d := sampleDeployment()
	d.State, d.Error = store.StateFailed, "pre-hook failed"
	en := &fakeEngine{observations: []engine.Observation{
		{JobID: "web", Namespace: "default", BlockedBy: "d1", BlockedReason: "failed on the same live job; push a new commit or retry it"},
		{JobID: "other", Namespace: "default", BlockedBy: "someone-else"},
	}}
	page := newTestServer(t, &fakeStore{deployment: d}, en, "").get("/deployments/d1")
	mustContain(t, page, "This deployment blocks its job.", "failed on the same live job; push a new commit or retry it",
		`action="/deployments/d1/retry"`, "Retry</button>")
	mustNotContain(t, page, `name="back"`) // it goes to the deployment that retries it

	// Not the blocker (a newer deployment replaced it, or it was retried): no button.
	page = newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "").get("/deployments/d1")
	mustNotContain(t, page, "blocks its job", "Retry")
}

// An applying deployment whose Nomad deployment waits for someone to promote
// its canaries says so, on the page and in the polled fragment, until promoted.
func TestDeploymentPageWaitingForCanaryPromotion(t *testing.T) {
	waiting := sampleDeployment()
	waiting.State, waiting.PromotionWaitSince = store.StateApplying, testNow.Add(-2*time.Minute)
	ts := newTestServer(t, &fakeStore{deployment: waiting}, &fakeEngine{}, "")
	for _, path := range []string{"/deployments/d1", "/deployments/d1/status"} {
		mustContain(t, ts.get(path), "Waiting for canary promotion in Nomad.", "The apply timeout does not run meanwhile")
	}

	promoted := sampleDeployment()
	promoted.State, promoted.PromotionWaitSince, promoted.PromotedAt = store.StateApplying, testNow.Add(-2*time.Minute), testNow.Add(-time.Minute)
	applying := sampleDeployment()
	applying.State = store.StateApplying
	failed := sampleDeployment()
	failed.State, failed.PromotionWaitSince = store.StateFailed, testNow.Add(-2*time.Minute)
	for name, d := range map[string]*store.Deployment{"promoted": promoted, "never waited": applying, "finished": failed} {
		page := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "").get("/deployments/d1")
		if strings.Contains(page, "canary promotion") {
			t.Errorf("%s: the page says it waits for a canary promotion", name)
		}
	}
}

func TestDeploymentPageWithNothingToShow(t *testing.T) {
	d := sampleDeployment()
	d.State = store.StateCompleted
	ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")
	mustContain(t, ts.get("/deployments/d1"), "No changes.", "No hook ran.", "No events yet.")
}

func TestDeploymentPageStaleApprovalNotice(t *testing.T) {
	st := &fakeStore{deployment: sampleDeployment()}
	ts := newTestServer(t, st, &fakeEngine{approveErr: engine.ErrStaleApproval}, "")
	rec := ts.do("POST", "/deployments/d1/approve", formBody(map[string][]string{"spec_hash": {"old"}}), ts.session("alice"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", rec.Code)
	}
	// The page that comes back is the review page, with the new spec to decide on.
	mustContain(t, rec.Body.String(), "The spec changed since this page loaded", `value="spec-hash-1"`, "Approve")
}

func TestDeploymentPageErrors(t *testing.T) {
	d := sampleDeployment()
	for name, st := range map[string]*fakeStore{
		"bad diff": {deployment: func() *store.Deployment { x := *d; x.PlanDiff = "not json"; return &x }()},
		"events":   {deployment: d, eventsErr: fmt.Errorf("database is locked")},
		"hooks":    {deployment: d, hookErr: fmt.Errorf("database is locked")},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, st, &fakeEngine{}, "")
			rec := ts.do("GET", "/deployments/d1", nil, ts.session("alice"))
			if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "database is locked") {
				t.Errorf("status %d, leaks the error: %v", rec.Code, strings.Contains(rec.Body.String(), "database is locked"))
			}
			mustContain(t, ts.logs.String(), "level=ERROR")
		})
	}
}

func TestDeploymentPageNotFoundAndStoreError(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{}, "")
	rec := ts.do("GET", "/deployments/missing", nil, ts.session("alice"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
	mustContain(t, rec.Body.String(), "This deployment does not exist.")

	ts = newTestServer(t, &fakeStore{getErr: fmt.Errorf("database is locked")}, &fakeEngine{}, "")
	rec = ts.do("GET", "/deployments/d1", nil, ts.session("alice"))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "database is locked") {
		t.Errorf("status %d, leaks the error: %v", rec.Code, strings.Contains(rec.Body.String(), "database is locked"))
	}
	mustContain(t, ts.logs.String(), "database is locked") // logged, never shown
}

func TestDeploymentStatusFragment(t *testing.T) {
	ts := newTestServer(t, &fakeStore{deployment: sampleDeployment()}, &fakeEngine{}, "")
	frag := ts.get("/deployments/d1/status")

	// The head replaces itself and keeps polling; the activity and the details
	// swap out of band; there is no page around them and no diff.
	mustContain(t, frag,
		`id="deployment-status"`, `hx-get="/deployments/d1/status"`, `hx-trigger="every 3s"`,
		`id="deployment-activity" hx-swap-oob="true"`, `id="deployment-details" hx-swap-oob="true"`,
		"Approve")
	mustNotContain(t, frag, "<html", "Plan diff", specMarker)
}

func TestDeploymentStatusFragmentStopsPollingWhenTerminal(t *testing.T) {
	for _, st := range []store.State{store.StateCompleted, store.StateFailed, store.StateRejected, store.StateSuperseded} {
		d := sampleDeployment()
		d.State = st
		ts := newTestServer(t, &fakeStore{deployment: d}, &fakeEngine{}, "")
		if frag := ts.get("/deployments/d1/status"); strings.Contains(frag, "hx-trigger") {
			t.Errorf("%s: the status fragment of a finished deployment must not keep polling", st)
		}
	}
}

// -- small test helpers --------------------------------------------------------

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// doWith serves one request through h with the given cookies.
func doWith(h http.Handler, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// -- orphans: a job nops deployed, gone from git, still running in Nomad --------

func orphanFixture() (*fakeStore, *fakeEngine) {
	last := dep("d9", "old", store.StateCompleted, 3*24*time.Hour)
	st := &fakeStore{
		latest: []*store.Deployment{last},
		byJob:  []*store.Deployment{last},
	}
	en := &fakeEngine{
		observations: []engine.Observation{{JobID: "web", Namespace: "default", Policy: meta.PolicyAuto, FilePath: "web.nomad.hcl"}},
		orphans: []engine.Orphan{{
			JobID: "old", Namespace: "default", Policy: store.PolicyApproval, LastDeploymentID: "d9",
			NomadStatus: "running", ObservedAt: testNow,
		}},
	}
	return st, en
}

func TestJobsPageListsOrphansAmongTheJobs(t *testing.T) {
	st, en := orphanFixture()
	ts := newTestServer(t, st, en, "")
	page := ts.get("/jobs")

	mustContain(t, page,
		`href="/jobs/default/old"`, "Not in git", "removed from git, still running in Nomad",
		"not in the repository", // no file
		">approval<",            // the policy of its last deployment
		`href="/deployments/d9"`, "3d ago", `href="/jobs?state=orphan"`,
		// the orphan comes among the others, sorted by name
		`href="/jobs/default/web"`)
	if strings.Index(page, `href="/jobs/default/old"`) > strings.Index(page, `href="/jobs/default/web"`) {
		t.Error("orphans are not sorted in with the other jobs by name")
	}
	if n := strings.Count(page, `class="row__title"`); n != 2 {
		t.Errorf("%d rows, want 2 (the observed job and the orphan)", n)
	}

	// The filter finds it, and only it.
	filtered := ts.get("/jobs?state=orphan")
	mustContain(t, filtered, `href="/jobs/default/old"`, `is-active" href="/jobs?state=orphan"`)
	mustNotContain(t, filtered, `href="/jobs/default/web"`)
}

func TestJobsPageWithOnlyOrphansIsNotEmpty(t *testing.T) {
	st, en := orphanFixture()
	en.observations = nil
	ts := newTestServer(t, st, en, "")
	page := ts.get("/jobs")
	mustContain(t, page, `href="/jobs/default/old"`)
	mustNotContain(t, page, "No managed job observed yet.")
}

func TestOverviewNeedsAttentionListsOrphansLast(t *testing.T) {
	st, en := orphanFixture()
	st.active = []*store.Deployment{dep("d1", "web", store.StatePendingApproval, time.Hour)}
	en.observations = []engine.Observation{{JobID: "bad", Namespace: "default", Issues: []meta.Issue{{Severity: meta.SeverityError, Key: "nops_policy", Message: "unknown value"}}}}
	ts := newTestServer(t, st, en, "")

	page := ts.get("/")
	mustContain(t, page, "Not in git", `href="/jobs/default/old"`, "Removed from git, still running in Nomad")
	// Nothing is broken with an orphan, so it comes after what is: approvals,
	// meta errors, then it.
	for _, pair := range [][2]string{{"Needs approval", ">Invalid meta<"}, {">Invalid meta<", ">Not in git<"}} {
		if strings.Index(page, pair[0]) > strings.Index(page, pair[1]) {
			t.Errorf("%q comes after %q", pair[0], pair[1])
		}
	}
	// Nops never stops it: the one button dismisses the report.
	mustContain(t, page, `action="/jobs/default/old/dismiss"`)
	if strings.Count(page, `action="/jobs/default/old`) != 1 {
		t.Errorf("the orphan has another button than Dismiss")
	}
}

func refusedStatus() engine.Status {
	return engine.Status{At: testNow, Managed: 1, Refused: []engine.RefusedFile{
		{Repository: "apps", Path: "deploy/crm.nomad.hcl", Namespace: "default", JobID: "crm"},
		{Repository: "apps", Path: "deploy/db.nomad.hcl", Namespace: "labs", JobID: "db"},
	}}
}

func TestOverviewListsTheRefusedFiles(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: refusedStatus()}, "")
	page := ts.get("/")
	mustContain(t, page,
		"The repository apps may not declare the job", "default/crm", "deploy/crm.nomad.hcl", "labs/db", "deploy/db.nomad.hcl",
		`<span class="pill state-pending">degraded</span>`)
	if n := strings.Count(page, "may not declare the job"); n != 2 {
		t.Errorf("%d refused files listed, want 2", n)
	}
	// A refused file is not one that does not parse.
	mustNotContain(t, page, "could not be parsed", "not being looked for")
}

func TestRefusedFilesAreListedToWhoCanReadTheirNamespace(t *testing.T) {
	ts := dashboardAs(t, &fakeStore{}, &fakeEngine{status: refusedStatus()}, `namespace "labs" { policy = "read" }`)
	page := ts.get("/")
	mustContain(t, page, "labs/db", "deploy/db.nomad.hcl")
	mustNotContain(t, page, "default/crm", "deploy/crm.nomad.hcl")

	// The pill counts every file, as the metric does.
	ts = dashboardAs(t, &fakeStore{}, &fakeEngine{status: refusedStatus()}, `namespace "other" { policy = "read" }`)
	page = ts.get("/")
	mustContain(t, page, `<span class="pill state-pending">degraded</span>`)
	mustNotContain(t, page, "may not declare the job")
}

func TestRepositoriesPageListsTheRefusedFilesUnderTheirRepository(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: refusedStatus()}, "")
	ts.git.snap = gitwatch.Snapshot{Repository: "default", Commit: "0123456789abcdef"}
	ts.git.more = []gitwatch.Repo{{Name: "apps", Snapshot: gitwatch.Snapshot{Repository: "apps", Commit: "fedcba9876543210"}}}

	page := ts.get("/repositories")
	mustContain(t, page, "deploy/crm.nomad.hcl", "deploy/db.nomad.hcl")
	// They come after the row of apps, not of default.
	if strings.Index(page, "deploy/crm.nomad.hcl") < strings.Index(page, "fedcba9") {
		t.Error("the refused files of apps are listed before its row")
	}
}

func TestOverviewSaysWhenTheOrphanCheckIsSuspended(t *testing.T) {
	ts := newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{At: testNow, Unparsed: 1, OrphanCheckSkipped: true}}, "")
	mustContain(t, ts.get("/"), "Jobs removed from git are not being looked for while a file does not parse", "What was found before stays listed")

	ts = newTestServer(t, &fakeStore{}, &fakeEngine{status: engine.Status{At: testNow, Unparsed: 1}}, "")
	mustNotContain(t, ts.get("/"), "not being looked for")
}

func TestJobPageOfAnOrphan(t *testing.T) {
	st, en := orphanFixture()
	ts := newTestServer(t, st, en, "")
	page := ts.get("/jobs/default/old")

	mustContain(t, page,
		"default/old", "Not in git", ">approval<", "Not in the repository any more.",
		"Removed from git, still running in Nomad", "status <span class=\"mono\">running</span>",
		"does not stop it on its own",
		// what to do, exactly
		"nomad job stop -namespace default old", "put its file back",
		// and its history is there
		`href="/deployments/d9"`)
	// It offers nothing that changes anything.
	mustNotContain(t, page, "Retry", `/retry"`, "/approve", "/reject", "Drift")
}

func TestJobPageOfANonOrphanHasNoOrphanNotice(t *testing.T) {
	st, en := orphanFixture()
	ts := newTestServer(t, st, en, "")
	mustNotContain(t, ts.get("/jobs/default/web"), "still running in Nomad", "nomad job stop")
}

func TestOrphanWithoutObservationOrDeploymentsIsStillFound(t *testing.T) {
	// ListByJob may be empty in a fake: the orphan alone is enough for the page to exist.
	en := &fakeEngine{orphans: []engine.Orphan{{JobID: "old", Namespace: "default", NomadStatus: "pending"}}}
	ts := newTestServer(t, &fakeStore{}, en, "")
	mustContain(t, ts.get("/jobs/default/old"), "Removed from git, still running in Nomad", "status <span class=\"mono\">pending</span>")
}

func TestJobSyncOrphanHasALabelAndAClass(t *testing.T) {
	if !syncOrphan.valid() || syncOrphan.label() != "Not in git" || syncOrphan.class() != "state-pending" {
		t.Errorf("orphan sync state = %q / %q / %q", syncOrphan, syncOrphan.label(), syncOrphan.class())
	}
}

// A failed deployment can be retried where it is read even when it blocks
// nothing (a failed post-hook leaves no drift), and says so.
func TestDeploymentPageOffersARetryWithoutABlock(t *testing.T) {
	d := sampleDeployment()
	d.State, d.AppliedIndex, d.Error = store.StateFailed, 9, "post-hook smoke failed"
	st := &fakeStore{deployment: d, byJob: []*store.Deployment{d}}
	en := &fakeEngine{
		observations: []engine.Observation{{JobID: "web", Namespace: "default", Policy: meta.PolicyAuto}},
		retryable:    map[string]bool{"d1": true},
	}
	page := newTestServer(t, st, en, "").get("/deployments/d1")
	mustContain(t, page, "This deployment can be retried.", "a retry registers nothing", "revert the job in Nomad and retry", `action="/deployments/d1/retry"`, "Retry</button>")
	mustNotContain(t, page, "blocks its job")

	// With drift, the retry is a new deployment of the spec.
	en.observations[0].Drift = true
	page = newTestServer(t, st, en, "").get("/deployments/d1")
	mustContain(t, page, "A retry starts a new deployment of the same spec.")
	mustNotContain(t, page, "registers nothing")

	// Not the one the engine would take: no button.
	page = newTestServer(t, st, &fakeEngine{observations: en.observations}, "").get("/deployments/d1")
	mustNotContain(t, page, "Retry", "/retry")
}

// Both pages say what retried what: the failed one links to the deployment that
// retries it, and that one to the failed one.
func TestRetriedDeploymentsLinkBothWays(t *testing.T) {
	failed := sampleDeployment()
	failed.State, failed.RetriedBy, failed.RetriedAt = store.StateFailed, "bob", testNow.Add(-5*time.Minute)
	next := dep("d2", "web", store.StateApplying, time.Minute)
	next.RetryOf = "d1"

	page := newTestServer(t, &fakeStore{deployment: failed, retryOf: next}, &fakeEngine{}, "").get("/deployments/d1")
	mustContain(t, page, "Retried", "bob", ` as <a href="/deployments/d2">Applying</a>`)

	page = newTestServer(t, &fakeStore{deployment: next}, &fakeEngine{}, "").get("/deployments/d2")
	mustContain(t, page, "Retry of", `href="/deployments/d1"`)

	// Retried, and the job is held: nothing retries it yet.
	page = newTestServer(t, &fakeStore{deployment: failed}, &fakeEngine{}, "").get("/deployments/d1")
	mustContain(t, page, "Retried", "bob")
	mustNotContain(t, page, " as <a")
}

func TestActivityOffersARetryOnTheDeploymentsTheEngineWouldRetry(t *testing.T) {
	failed := dep("f1", "web", store.StateFailed, time.Hour)
	old := dep("f0", "web", store.StateFailed, 2*time.Hour)
	st := &fakeStore{history: []*store.Deployment{failed, old}, byJob: []*store.Deployment{failed}}
	en := &fakeEngine{retryable: map[string]bool{"f1": true, "f0": true}}

	page := newTestServer(t, st, en, "").get("/history")
	mustContain(t, page, `action="/deployments/f1/retry"`, `name="back" value="activity"`)
	mustNotContain(t, page, `/deployments/f0/retry`) // not the latest of its job
}

func TestJobPageOffersARetryOnItsLatestFailedDeployment(t *testing.T) {
	failed := dep("d1", "web", store.StateFailed, time.Hour)
	st := &fakeStore{byJob: []*store.Deployment{failed}}
	en := &fakeEngine{
		observations: []engine.Observation{{JobID: "web", Namespace: "default", Policy: meta.PolicyAuto}},
		retryable:    map[string]bool{"d1": true},
	}
	page := newTestServer(t, st, en, "").get("/jobs/default/web")
	mustContain(t, page, `action="/deployments/d1/retry"`, `name="back" value="job"`)
	mustNotContain(t, page, "Blocked.")
}

func TestOverviewFailedItemOffersARetry(t *testing.T) {
	failed := dep("f1", "web", store.StateFailed, time.Hour)
	failed.Error = "post-hook smoke failed"
	st := &fakeStore{latest: []*store.Deployment{failed}}
	en := &fakeEngine{retryable: map[string]bool{"f1": true}}

	page := newTestServer(t, st, en, "").get("/")
	mustContain(t, page, "post-hook smoke failed", `action="/deployments/f1/retry"`, `name="back" value="overview"`)
}

// What Approve will do for a retry with nothing to register: no pre-hook, no
// register, the health check and the post-hooks.
func TestReviewOfARetryWithNothingToRegister(t *testing.T) {
	d := sampleDeployment()
	d.RetryOf, d.PlanDiff = "d0", ""
	st := &fakeStore{deployment: d, hooks: sampleHooks()}

	page := newTestServer(t, st, &fakeEngine{}, "").get("/deployments/d1")
	mustContain(t, page, "Wait for the new version to become healthy (timeout 10m).", "Run the post-hook")
	mustNotContain(t, page, "Run the pre-hook", "Update the job in Nomad", "Create the job in Nomad")
}

// A job Nomad couldn't read or plan in the last cycle shows as such, with the
// error, on Jobs, behind its filter and on its page.
func TestJobsPageShowsANomadError(t *testing.T) {
	const nomadErr = "plan job: Unexpected response code: 500"
	pending := dep("d1", "web", store.StatePendingApproval, time.Hour)
	st := &fakeStore{latest: []*store.Deployment{pending}, byJob: []*store.Deployment{pending}, active: []*store.Deployment{pending}}
	en := &fakeEngine{observations: []engine.Observation{
		{JobID: "api", Namespace: "default", Policy: meta.PolicyApproval, FilePath: "api.nomad.hcl"},
		{JobID: "web", Namespace: "default", Policy: meta.PolicyApproval, FilePath: "web.nomad.hcl", NomadError: nomadErr},
	}}
	ts := newTestServer(t, st, en, "")

	page := ts.get("/jobs")
	mustContain(t, page, `href="/jobs/default/web"`, "Nomad error", nomadErr, `href="/jobs?state=nomad-error"`)
	mustNotContain(t, page, "not in the repository")

	page = ts.get("/jobs?state=nomad-error")
	mustContain(t, page, `href="/jobs/default/web"`)
	mustNotContain(t, page, `href="/jobs/default/api"`)

	page = ts.get("/jobs/default/web")
	mustContain(t, page, "Nomad error", nomadErr, "web.nomad.hcl", `href="/deployments/d1"`)
}
