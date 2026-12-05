package hud

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stahnma/pr-hud/internal/github"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func pr(n int, bot bool, updated time.Duration) github.PullRequest {
	return github.PullRequest{Number: n, AuthorIsBot: bot, UpdatedAt: t0.Add(updated)}
}

func repo(name string, prs ...github.PullRequest) github.Repo {
	return github.Repo{NameWithOwner: name, OpenPRCount: len(prs), PRs: prs}
}

func names(rs []github.Repo) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.NameWithOwner)
	}
	return out
}

func TestBuildViewOrdering(t *testing.T) {
	snap := &Snapshot{Repos: []github.Repo{
		repo("me/zeta"),
		repo("me/old", pr(1, false, time.Hour)),
		repo("me/Alpha"),
		repo("me/new", pr(2, false, 3*time.Hour), pr(3, false, 2*time.Hour)),
		repo("me/botonly", pr(4, true, 5*time.Hour)),
	}}

	v := BuildView(snap)
	if got, want := names(v.Active), []string{"me/botonly", "me/new", "me/old"}; !slices.Equal(got, want) {
		t.Errorf("active = %v, want %v", got, want)
	}
	if got, want := names(v.Quiet), []string{"me/Alpha", "me/zeta"}; !slices.Equal(got, want) {
		t.Errorf("quiet = %v, want %v", got, want)
	}
	if v.Summary != (Summary{Repos: 5, ReposWithPRs: 3, OpenPRs: 4}) {
		t.Errorf("summary = %+v", v.Summary)
	}
	if v.Authored == nil || len(v.Authored) != 0 {
		t.Errorf("authored = %#v, want empty non-nil", v.Authored)
	}
	if prs := v.PRs(); len(prs) != 4 || prs[0].Number != 4 || prs[0].Repo != "me/botonly" {
		t.Errorf("flat PRs = %+v", prs)
	}
}

type fakeFetcher struct {
	owners      map[string][]github.Repo
	authored    []github.RepoPR
	authoredErr error
	calls       int
}

func (f *fakeFetcher) AuthoredPRs(_ context.Context, login string, _ github.OwnerOptions) ([]github.RepoPR, error) {
	if login != "me" {
		return nil, errors.New("unexpected login " + login)
	}
	return f.authored, f.authoredErr
}

func (f *fakeFetcher) Viewer(context.Context) (string, error) { return "me", nil }
func (f *fakeFetcher) RateLimit() github.RateLimit            { return github.RateLimit{Remaining: 42} }

func (f *fakeFetcher) OwnerRepos(_ context.Context, login string, _ github.OwnerOptions) ([]github.Repo, error) {
	f.calls++
	rs, ok := f.owners[login]
	if !ok {
		return nil, errors.New("no such owner")
	}
	return rs, nil
}

func (f *fakeFetcher) Repos(_ context.Context, names []string) ([]github.Repo, []error) {
	var rs []github.Repo
	var errs []error
	for _, n := range names {
		if n == "x/missing" {
			errs = append(errs, errors.New(n+": not found"))
			continue
		}
		rs = append(rs, repo(n))
	}
	return rs, errs
}

func TestStoreRefresh(t *testing.T) {
	f := &fakeFetcher{owners: map[string][]github.Repo{
		"me":  {repo("me/a")},
		"org": {repo("org/b"), repo("me/a")},
	}}
	s := NewStore(f, Options{
		ExtraOwners: []string{"org", "ghost"},
		ExtraRepos:  []string{"ME/A", "x/c", "x/missing"},
		Interval:    time.Hour,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, err := s.State()
	if err != nil || snap == nil {
		t.Fatalf("State() = %v, %v", snap, err)
	}
	if snap.User != "me" || snap.RateLimit.Remaining != 42 {
		t.Errorf("snap = %+v", snap)
	}
	if got, want := names(snap.Repos), []string{"me/a", "org/b", "x/c"}; !slices.Equal(got, want) {
		t.Errorf("repos = %v, want %v", got, want)
	}
	if snap.Repos[0].Source != SourceOwned || snap.Repos[1].Source != SourceExtra {
		t.Errorf("sources = %q, %q", snap.Repos[0].Source, snap.Repos[1].Source)
	}
	if len(snap.Errors) != 2 || !strings.HasPrefix(snap.Errors[0], "ghost/*") || !strings.Contains(snap.Errors[1], "x/missing") {
		t.Errorf("errors = %v", snap.Errors)
	}

	// A second refresh right away is coalesced and doesn't hit GitHub.
	calls := f.calls
	s.Refresh(context.Background())
	if f.calls != calls {
		t.Errorf("refresh within %s was not coalesced", minRefreshGap)
	}
}

func TestStoreKeepsSnapshotOnFailure(t *testing.T) {
	f := &fakeFetcher{owners: map[string][]github.Repo{"me": {repo("me/a")}}}
	s := NewStore(f, Options{Interval: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	delete(f.owners, "me")
	s.lastDone = time.Time{} // bypass the coalescing window
	if err := s.Refresh(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	snap, err := s.State()
	if snap == nil || len(snap.Repos) != 1 || err == nil {
		t.Errorf("State() = %v, %v; want old snapshot plus error", snap, err)
	}
}

func TestBuildViewAuthored(t *testing.T) {
	v := BuildView(&Snapshot{Authored: []github.RepoPR{
		{Repo: "x/old", PullRequest: pr(1, false, time.Hour)},
		{Repo: "y/new", PullRequest: pr(2, false, 2*time.Hour)},
	}})
	if v.Summary.AuthoredPRs != 2 || v.Authored[0].Repo != "y/new" || v.Authored[1].Repo != "x/old" {
		t.Errorf("authored = %+v, summary = %+v", v.Authored, v.Summary)
	}
}

func TestStoreAuthored(t *testing.T) {
	f := &fakeFetcher{
		owners:   map[string][]github.Repo{"me": {repo("me/a")}},
		authored: []github.RepoPR{{Repo: "other/x", PullRequest: pr(5, false, 0)}},
	}
	s := NewStore(f, Options{Interval: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, _ := s.State()
	if len(snap.Authored) != 1 || snap.Authored[0].Repo != "other/x" || len(snap.Errors) != 0 {
		t.Errorf("snap = %+v", snap)
	}

	// A failed search is reported but doesn't fail the refresh.
	f.authoredErr = errors.New("search broke")
	s.lastDone = time.Time{}
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, _ = s.State()
	if len(snap.Repos) != 1 || len(snap.Errors) != 1 || !strings.Contains(snap.Errors[0], "search broke") {
		t.Errorf("snap = %+v", snap)
	}
}

func branch(state string, at time.Duration) *github.BranchCI {
	return &github.BranchCI{Branch: "main", State: state, Checks: []github.Check{{Name: "CI", State: state, At: t0.Add(at)}}}
}

func TestBuildViewCI(t *testing.T) {
	failOld := repo("me/fail-old")
	failOld.DefaultBranch = branch(github.CIFailure, time.Hour)
	failNew := repo("me/fail-new")
	failNew.DefaultBranch = branch(github.CIFailure, 2*time.Hour)
	archived := repo("me/archived")
	archived.Archived, archived.DefaultBranch = true, branch(github.CIFailure, 3*time.Hour)
	running := repo("me/running")
	running.DefaultBranch = branch(github.CIPending, 0)
	green := repo("me/green")
	green.DefaultBranch = branch(github.CISuccess, 0)

	botPR, minePR, okPR := pr(1, true, 0), pr(2, false, time.Hour), pr(3, false, 2*time.Hour)
	botPR.Author, botPR.CIStatus = "dependabot", "FAILURE"
	minePR.Author, minePR.CIStatus = "ME", "ERROR"
	okPR.Author, okPR.CIStatus = "alice", "SUCCESS"
	withPRs := repo("me/prs", botPR, minePR, okPR)

	v := BuildView(&Snapshot{User: "me", Repos: []github.Repo{green, failOld, archived, withPRs, running, failNew}})
	if got, want := names(v.CI.Failing), []string{"me/fail-new", "me/fail-old"}; !slices.Equal(got, want) {
		t.Errorf("failing = %v, want %v", got, want)
	}
	if got := names(v.CI.Pending); !slices.Equal(got, []string{"me/running"}) {
		t.Errorf("pending = %v", got)
	}
	if got := names(v.CI.Passing); !slices.Equal(got, []string{"me/green"}) {
		t.Errorf("passing = %v", got)
	}
	if got := names(v.CI.NoCI); !slices.Equal(got, []string{"me/prs"}) {
		t.Errorf("no CI = %v (archived repos should be left out)", got)
	}
	if len(v.CI.FailingPRs) != 1 || v.CI.FailingPRs[0].Number != 1 || v.CI.FailingPRs[0].Repo != "me/prs" {
		t.Errorf("failing PRs = %+v (want only the bot's)", v.CI.FailingPRs)
	}
	if v.Summary.CIFailingRepos != 2 || v.Summary.FailingPRs != 1 || v.Summary.CIProblems() != 3 {
		t.Errorf("summary = %+v", v.Summary)
	}
}

func TestStoreStale(t *testing.T) {
	s := NewStore(&fakeFetcher{}, Options{Interval: 15 * time.Minute}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, c := range []struct {
		snap *Snapshot
		want bool
	}{
		{nil, true},
		{&Snapshot{FetchedAt: time.Now().Add(-20 * time.Minute)}, false}, // one missed refresh
		{&Snapshot{FetchedAt: time.Now().Add(-31 * time.Minute)}, true},
	} {
		if got := s.Stale(c.snap); got != c.want {
			t.Errorf("Stale(%v) = %v, want %v", c.snap, got, c.want)
		}
	}

	// Short intervals still allow a few minutes of retries.
	s = NewStore(&fakeFetcher{}, Options{Interval: time.Minute}, nil)
	if s.Stale(&Snapshot{FetchedAt: time.Now().Add(-3 * time.Minute)}) {
		t.Error("3m-old data stale with a 1m interval")
	}
}
