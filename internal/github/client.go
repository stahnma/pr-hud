// Package github is a small GitHub GraphQL client that fetches repositories
// together with their open pull requests.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	userAgent = "pr-hud"
	// repoBatchSize is how many explicitly named repos are fetched per query.
	repoBatchSize = 25
)

// prFragment selects everything pr-hud shows for a pull request.
const prFragment = `
fragment PRFields on PullRequest {
  number title url isDraft createdAt updatedAt reviewDecision
  author { login __typename }
  commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
}`

// branchCIFragment selects the checks on a repo's default branch head. This
// is where scheduled, push, workflow_dispatch and Dependabot update runs
// land.
const branchCIFragment = `
fragment BranchCIFields on Ref {
  name
  target { ... on Commit {
    url committedDate
    statusCheckRollup { state }
    status { contexts { context state targetUrl createdAt } }
    checkSuites(last: ` + checkSuitesPerCommit + `) { nodes {
      status conclusion createdAt updatedAt url
      app { name }
      workflowRun { event url workflow { name } }
    } }
  } }
}`

// checkSuitesPerCommit is how many of the newest check suites are fetched for
// a default branch head. A long-idle repo with a frequent cron job can push
// older suites out of this window.
const checkSuitesPerCommit = "50"

// repoFragment selects everything pr-hud shows for a repo. Up to 25 PRs are
// fetched per repo; totalCount reports the real number.
const repoFragment = `
fragment RepoFields on Repository {
  nameWithOwner name url isPrivate isArchived isFork pushedAt
  owner { login }
  defaultBranchRef { ...BranchCIFields }
  pullRequests(states: OPEN, first: 25, orderBy: {field: UPDATED_AT, direction: DESC}) {
    totalCount
    nodes { ...PRFields }
  }
}` + prFragment + branchCIFragment

const ownerReposQuery = `
query($login: String!, $first: Int!, $cursor: String, $isFork: Boolean, $privacy: RepositoryPrivacy) {
  rateLimit { remaining resetAt }
  repositoryOwner(login: $login) {
    repositories(first: $first, after: $cursor, ownerAffiliations: [OWNER], isFork: $isFork, privacy: $privacy) {
      pageInfo { hasNextPage endCursor }
      nodes { ...RepoFields }
    }
  }
}` + repoFragment

// searchPRsQuery finds pull requests matching a search string.
const searchPRsQuery = `
query($q: String!, $cursor: String) {
  rateLimit { remaining resetAt }
  search(query: $q, type: ISSUE, first: 50, after: $cursor) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest { ...PRFields repository { nameWithOwner url } } }
  }
}` + prFragment

// maxSearchPages caps how many pages of search results are fetched.
const maxSearchPages = 10

// ownerPageSizes is how many repos OwnerRepos asks for per page, by attempt.
// Each repo pulls in its PRs and default-branch check suites, so a full page
// is an expensive query, and GitHub answers queries that run too long with a
// bare 502 or 504. Retries after such a failure ask for smaller pages, and
// the rest of that listing keeps the smaller size.
var ownerPageSizes = []int{25, 25, 10, 5}

// defaultBackoff is how long to wait before each retry of a transient
// failure. Its length is the number of retries.
var defaultBackoff = []time.Duration{time.Second, 3 * time.Second, 8 * time.Second}

// Client talks to the GitHub GraphQL API.
type Client struct {
	url   string
	token string
	http  *http.Client
	// backoff is the wait before each retry of a transient failure.
	backoff []time.Duration

	mu        sync.Mutex
	rateLimit RateLimit
}

// New returns a client for the GraphQL endpoint at url.
func New(url, token string) *Client {
	return &Client{
		url:     url,
		token:   token,
		http:    &http.Client{Timeout: 60 * time.Second},
		backoff: defaultBackoff,
	}
}

// OwnerOptions filters the repos returned by OwnerRepos.
type OwnerOptions struct {
	IncludePrivate  bool
	IncludeArchived bool
	IncludeForks    bool
}

// RateLimit returns the rate limit reported by the most recent query.
func (c *Client) RateLimit() RateLimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rateLimit
}

// Viewer returns the login of the token's owner.
func (c *Client) Viewer(ctx context.Context) (string, error) {
	var data struct{ Viewer struct{ Login string } }
	errs, err := c.query(ctx, `query { viewer { login } }`, nil, &data)
	if err != nil {
		return "", err
	}
	if len(errs) > 0 {
		return "", fmt.Errorf("github: %s", errs[0])
	}
	return data.Viewer.Login, nil
}

// OwnerRepos lists every repo owned by login (a user or an org).
func (c *Client) OwnerRepos(ctx context.Context, login string, opt OwnerOptions) ([]Repo, error) {
	vars := map[string]any{"login": login}
	if !opt.IncludeForks {
		vars["isFork"] = false
	}
	if !opt.IncludePrivate {
		vars["privacy"] = "PUBLIC"
	}

	var repos []Repo
	pageSize := ownerPageSizes[0]
	for {
		var data struct {
			RateLimit       *gqlRateLimit
			RepositoryOwner *struct {
				Repositories struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []gqlRepo
				}
			}
		}
		errs, err := c.queryRetry(ctx, func(attempt int) (string, map[string]any) {
			pageSize = min(pageSize, ownerPageSizes[min(attempt, len(ownerPageSizes)-1)])
			vars["first"] = pageSize
			return ownerReposQuery, vars
		}, &data)
		if err != nil {
			return nil, err
		}
		if errs = withoutHiddenCheckSuites(errs); len(errs) > 0 {
			return nil, fmt.Errorf("github: %s", errs[0])
		}
		c.noteRateLimit(data.RateLimit)
		if data.RepositoryOwner == nil {
			return nil, fmt.Errorf("github: owner %q not found", login)
		}
		conn := data.RepositoryOwner.Repositories
		for _, n := range conn.Nodes {
			if n.IsArchived && !opt.IncludeArchived {
				continue
			}
			repos = append(repos, n.toRepo())
		}
		if !conn.PageInfo.HasNextPage {
			return repos, nil
		}
		vars["cursor"] = conn.PageInfo.EndCursor
	}
}

// AuthoredPRs lists open pull requests opened by login in any repo the token
// can see, most recently updated first. opt filters by repo the same way it
// does for OwnerRepos (forks are not filtered).
func (c *Client) AuthoredPRs(ctx context.Context, login string, opt OwnerOptions) ([]RepoPR, error) {
	q := fmt.Sprintf("is:pr is:open author:%s sort:updated-desc", login)
	if !opt.IncludePrivate {
		q += " is:public"
	}
	if !opt.IncludeArchived {
		q += " archived:false"
	}
	vars := map[string]any{"q": q}

	prs := []RepoPR{}
	for range maxSearchPages {
		var data struct {
			RateLimit *gqlRateLimit
			Search    struct {
				PageInfo struct {
					HasNextPage bool
					EndCursor   string
				}
				Nodes []gqlPR
			}
		}
		errs, err := c.query(ctx, searchPRsQuery, vars, &data)
		if err != nil {
			return nil, err
		}
		if len(errs) > 0 {
			return nil, fmt.Errorf("github: %s", errs[0])
		}
		c.noteRateLimit(data.RateLimit)
		for _, n := range data.Search.Nodes {
			if n.Repository == nil { // a non-PR result; shouldn't happen with is:pr
				continue
			}
			prs = append(prs, RepoPR{Repo: n.Repository.NameWithOwner, RepoURL: n.Repository.URL, PullRequest: n.toPR()})
		}
		if !data.Search.PageInfo.HasNextPage {
			break
		}
		vars["cursor"] = data.Search.PageInfo.EndCursor
	}
	return prs, nil
}

// Repos fetches explicitly named "owner/name" repos. Repos that cannot be
// fetched are reported in the returned errors; the rest are still returned.
func (c *Client) Repos(ctx context.Context, names []string) ([]Repo, []error) {
	var repos []Repo
	var errs []error
	for start := 0; start < len(names); start += repoBatchSize {
		r, e := c.repoBatch(ctx, names[start:min(start+repoBatchSize, len(names))])
		repos = append(repos, r...)
		errs = append(errs, e...)
	}
	return repos, errs
}

func (c *Client) repoBatch(ctx context.Context, names []string) ([]Repo, []error) {
	var decls []string
	var fields strings.Builder
	vars := make(map[string]any, 2*len(names))
	for i, full := range names {
		owner, name, _ := strings.Cut(full, "/")
		decls = append(decls, fmt.Sprintf("$o%d: String!, $n%d: String!", i, i))
		fmt.Fprintf(&fields, "  r%d: repository(owner: $o%d, name: $n%d) { ...RepoFields }\n", i, i, i)
		vars[fmt.Sprintf("o%d", i)] = owner
		vars[fmt.Sprintf("n%d", i)] = name
	}
	q := fmt.Sprintf("query(%s) {\n  rateLimit { remaining resetAt }\n%s}\n%s",
		strings.Join(decls, ", "), fields.String(), repoFragment)

	var data map[string]json.RawMessage
	gqlErrs, err := c.query(ctx, q, vars, &data)
	if err != nil {
		return nil, []error{fmt.Errorf("%s: %w", strings.Join(names, ", "), err)}
	}

	if raw, ok := data["rateLimit"]; ok {
		var rl gqlRateLimit
		if json.Unmarshal(raw, &rl) == nil {
			c.noteRateLimit(&rl)
		}
	}

	// Map each error back to the aliased field it belongs to.
	errByAlias := map[string]string{}
	for _, e := range gqlErrs {
		if len(e.Path) == 0 {
			continue
		}
		if alias, ok := e.Path[0].(string); ok {
			if _, seen := errByAlias[alias]; !seen {
				errByAlias[alias] = e.Message
			}
		}
	}

	var repos []Repo
	var errs []error
	for i, full := range names {
		alias := fmt.Sprintf("r%d", i)
		raw := data[alias]
		if len(raw) == 0 || string(raw) == "null" {
			msg := errByAlias[alias]
			if msg == "" {
				msg = "not found or not accessible"
			}
			errs = append(errs, fmt.Errorf("%s: %s", full, msg))
			continue
		}
		var g gqlRepo
		if err := json.Unmarshal(raw, &g); err != nil {
			errs = append(errs, fmt.Errorf("%s: decoding: %w", full, err))
			continue
		}
		repos = append(repos, g.toRepo())
	}
	return repos, errs
}

type gqlError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Path    []any  `json:"path"`
}

// String is the message plus the path of the field GitHub rejected, e.g.
// "Resource not accessible by personal access token (at
// repositoryOwner.repositories.nodes.6.defaultBranchRef)".
func (e gqlError) String() string {
	if len(e.Path) == 0 {
		return e.Message
	}
	parts := make([]string, len(e.Path))
	for i, p := range e.Path {
		parts[i] = fmt.Sprint(p)
	}
	return e.Message + " (at " + strings.Join(parts, ".") + ")"
}

// withoutHiddenCheckSuites drops errors for check suites the token can't
// read. Fine-grained tokens have no permission for check suites on private
// repos, so GitHub returns those suites as null with an error, while the
// commit's statusCheckRollup state stays readable. toBranchCI falls back to
// that state, so these errors don't need to fail the query.
func withoutHiddenCheckSuites(errs []gqlError) []gqlError {
	var out []gqlError
	for _, e := range errs {
		if !slices.Contains(e.Path, any("checkSuites")) {
			out = append(out, e)
		}
	}
	return out
}

// query runs a GraphQL query and decodes "data" into out, retrying transient
// failures. GraphQL errors that came back alongside data are returned for the
// caller to judge.
func (c *Client) query(ctx context.Context, q string, vars map[string]any, out any) ([]gqlError, error) {
	return c.queryRetry(ctx, func(int) (string, map[string]any) { return q, vars }, out)
}

// queryRetry is query with the request rebuilt for each attempt (0 is the
// first), so a retry can ask for less.
func (c *Client) queryRetry(ctx context.Context, build func(attempt int) (string, map[string]any), out any) ([]gqlError, error) {
	for attempt := 0; ; attempt++ {
		q, vars := build(attempt)
		errs, err := c.queryOnce(ctx, q, vars, out)
		if err == nil || attempt >= len(c.backoff) || !isTransient(ctx, err) {
			return errs, err
		}
		t := time.NewTimer(c.backoff[attempt])
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
	}
}

// statusError is a non-200 response from GitHub.
type statusError struct {
	code   int
	status string
	body   string
}

func (e *statusError) Error() string {
	if e.body == "" {
		return "github: " + e.status
	}
	return "github: " + e.status + ": " + e.body
}

// isTransient reports whether err is worth retrying: a gateway error, which
// is how GitHub answers a query that ran too long or a brief outage, or a
// network failure. Running out of time on ctx is not transient.
func isTransient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		switch se.code {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func (c *Client) queryOnce(ctx context.Context, q string, vars map[string]any, out any) ([]gqlError, error) {
	body, err := json.Marshal(map[string]any{"query": q, "variables": vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		se := &statusError{code: resp.StatusCode, status: resp.Status}
		// Keep JSON bodies, which explain the error; gateway errors come
		// with an HTML page that only repeats the status.
		if !strings.Contains(resp.Header.Get("Content-Type"), "html") {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			se.body = string(bytes.TrimSpace(snippet))
		}
		return nil, se
	}

	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("github: decoding response: %w", err)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		if len(env.Errors) > 0 {
			return nil, fmt.Errorf("github: %s", env.Errors[0])
		}
		return nil, errors.New("github: empty response")
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return nil, fmt.Errorf("github: decoding data: %w", err)
	}
	return env.Errors, nil
}

func (c *Client) noteRateLimit(rl *gqlRateLimit) {
	if rl == nil {
		return
	}
	c.mu.Lock()
	c.rateLimit = RateLimit{Remaining: rl.Remaining, ResetAt: rl.ResetAt}
	c.mu.Unlock()
}
