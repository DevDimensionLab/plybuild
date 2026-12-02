// Package githubprs reads the open pull requests that are on the GitHub user gh
// is logged in as: review requested from the user or a team, assigned to the
// user, or made by the user. Ply gets what gh gets; a pull request GitHub
// gives search data but no details for keeps its search data.
package githubprs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/ghapi"
)

// Deadline bounds a read with details: one search call and the details calls.
const Deadline = 40 * time.Second

// ListDeadline bounds the overview: the search call only.
const ListDeadline = 20 * time.Second

// Reasons a pull request has no details in Details.
const (
	DetailRefused = "refused"   // GitHub answered without it, for example SAML; lasting
	DetailFailed  = "gh_failed" // its batch got no readable answer, for example 502
	DetailTimeout = "timeout"   // the deadline passed before its batch was read
	detailOK      = ""
)

// Reason says why a pull request is on the user.
type Reason struct {
	Kind string `json:"kind"`
	Via  string `json:"via,omitempty"`
}

// PullRequest is one open pull request; detail fields are GitHub's values
// unchanged and null when GitHub gave no details.
type PullRequest struct {
	Repository        string   `json:"repository"`
	Number            int      `json:"number"`
	Title             string   `json:"title"`
	URL               string   `json:"url"`
	Author            string   `json:"author"`
	AuthorIsBot       bool     `json:"author_is_bot"`
	Approvals         *int     `json:"approvals"`
	Draft             bool     `json:"draft"`
	CreatedAt         string   `json:"created_at"`
	UpdatedAt         string   `json:"updated_at"`
	Reasons           []Reason `json:"reasons"`
	Detail            string   `json:"detail"`
	ReviewDecision    *string  `json:"review_decision"`
	Checks            *string  `json:"checks"`
	Mergeable         *string  `json:"mergeable"`
	MergeState        *string  `json:"merge_state"`
	UnresolvedThreads *int     `json:"unresolved_threads"`
	NeedsYou          []string `json:"needs_you"`
}

// Listed is one pull request of the overview: what the searches give.
type Listed struct {
	ID          string   `json:"id"`
	Repository  string   `json:"repository"`
	Number      int      `json:"number"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Author      string   `json:"author"`
	AuthorIsBot bool     `json:"author_is_bot"`
	Approvals   *int     `json:"approvals"`
	Draft       bool     `json:"draft"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	Reasons     []Reason `json:"reasons"`
	NeedsYou    []string `json:"needs_you"`
}

// ListResult is the overview.
type ListResult struct {
	IncompleteReasons []string
	PullRequests      []Listed
}

// Detailed is the details of one pull request; NeedsYou has only the reasons
// the details give.
type Detailed struct {
	ID                string   `json:"id"`
	Repository        string   `json:"repository"`
	Number            int      `json:"number"`
	Detail            string   `json:"detail"`
	DetailReason      *string  `json:"detail_reason"`
	ReviewDecision    *string  `json:"review_decision"`
	Checks            *string  `json:"checks"`
	Mergeable         *string  `json:"mergeable"`
	MergeState        *string  `json:"merge_state"`
	UnresolvedThreads *int     `json:"unresolved_threads"`
	NeedsYou          []string `json:"needs_you"`
}

// Result is the user and the pull requests on the user.
type Result struct {
	Viewer            string
	IncompleteReasons []string
	PullRequests      []PullRequest
}

const directReviewSearch = 1
const githubBotType = "Bot"

// searches are ordered by the reasons they contribute.
var searches = []struct {
	qualifier string
	reason    Reason
}{
	{"review-requested:@me", Reason{Kind: "review_requested", Via: "team"}},
	{"user-review-requested:@me", Reason{Kind: "review_requested", Via: "direct"}},
	{"assignee:@me", Reason{Kind: "assigned"}},
	{"author:@me", Reason{Kind: "author"}},
}

var nodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]+$`)

type searchItem struct {
	ID         string
	Number     int
	Title      string
	URL        string
	IsDraft    bool
	CreatedAt  string
	UpdatedAt  string
	Repository struct{ NameWithOwner string }
	Author     struct {
		Login string
		Type  string `json:"__typename"`
	}
	LatestOpinionatedReviews struct {
		Nodes []struct{ State string }
	}
}

type searchResult struct {
	IssueCount int
	Nodes      []*searchItem
}

type searchHit struct {
	id string
	pr PullRequest
}

// found is the merged search results and their node IDs in the same order.
type found struct {
	viewer     string
	incomplete []string
	prs        []PullRequest
	ids        []string
}

const searchFields = `id number title url isDraft createdAt updatedAt repository{nameWithOwner} author{login __typename} latestOpinionatedReviews(first:100,writersOnly:true){nodes{state}}`

func searchQuery() string {
	var query strings.Builder
	query.WriteString(`query{viewer{login}`)
	for i, search := range searches {
		fmt.Fprintf(&query, `s%d:search(type:ISSUE,first:100,query:%q){issueCount nodes{... on PullRequest{%s}}}`,
			i, searchQueryPrefix+search.qualifier, searchFields)
	}
	query.WriteByte('}')
	return query.String()
}

// searchAll runs one query and merges the four lists of hits with their reasons.
func searchAll(ctx context.Context, runner process.Runner) (found, error) {
	var body struct {
		Data map[string]json.RawMessage
	}
	stdout, err := runGraphQL(ctx, runner, searchQuery())
	if errors.Is(err, ghapi.ErrNotPermitted) {
		return found{}, fmt.Errorf("%w: GitHub refused the search", ghapi.ErrFailed)
	}
	if err != nil {
		return found{}, err
	}
	var viewer struct{ Login string }
	if json.Unmarshal(stdout, &body) != nil || json.Unmarshal(body.Data["viewer"], &viewer) != nil || viewer.Login == "" {
		return found{}, fmt.Errorf("%w: unreadable GitHub search", ghapi.ErrFailed)
	}
	f := found{viewer: viewer.Login, incomplete: []string{}, prs: []PullRequest{}}
	results := make([]searchResult, len(searches))
	for i := range results {
		if json.Unmarshal(body.Data[fmt.Sprintf("s%d", i)], &results[i]) != nil || results[i].Nodes == nil {
			return found{}, fmt.Errorf("%w: unreadable GitHub search", ghapi.ErrFailed)
		}
	}
	hits := make([][]searchHit, len(searches))
	for i, result := range results {
		rows, incomplete, err := searchHits(ctx, runner, searches[i].qualifier, result)
		if err != nil {
			return found{}, err
		}
		hits[i] = rows
		for _, reason := range incomplete {
			f.incomplete = appendOnce(f.incomplete, reason)
		}
	}
	f.merge(hits)
	return f, nil
}

func (f *found) merge(hits [][]searchHit) {
	direct := map[string]bool{}
	for _, hit := range hits[directReviewSearch] {
		direct[hit.id] = true
	}
	byID := map[string]int{}
	for q, rows := range hits {
		for _, hit := range rows {
			i, seen := byID[hit.id]
			if !seen {
				i = len(f.prs)
				byID[hit.id] = i
				f.ids = append(f.ids, hit.id)
				f.prs = append(f.prs, hit.pr)
			} else if f.prs[i].Approvals == nil && hit.pr.Approvals != nil {
				// A different alias could see this PR in GraphQL.
				hit.pr.Reasons = f.prs[i].Reasons
				f.prs[i] = hit.pr
			}
			r := searches[q].reason
			if r.Via == "team" && direct[hit.id] {
				r.Via = "direct"
			}
			if !hasReason(f.prs[i], r.Kind) {
				f.prs[i].Reasons = append(f.prs[i].Reasons, r)
			}
		}
	}
}

// Read runs the searches and the details calls within Deadline, for
// PlyGitHubPullRequests@1: a batch without details fails the whole read.
// Errors carry one of the ghapi codes.
func Read(ctx context.Context, runner process.Runner) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	f, err := searchAll(ctx, runner)
	if err != nil {
		return Result{}, err
	}
	if _, err := details(ctx, runner, f.ids, f.prs, true); err != nil {
		return Result{}, err
	}
	for i := range f.prs {
		f.prs[i].NeedsYou = append(searchNeeds(f.prs[i]), detailNeeds(f.prs[i], hasReason(f.prs[i], "author"))...)
	}
	return Result{Viewer: f.viewer, IncompleteReasons: f.incomplete, PullRequests: f.prs}, nil
}

// List reads the overview within ListDeadline.
func List(ctx context.Context, runner process.Runner) (ListResult, error) {
	ctx, cancel := context.WithTimeout(ctx, ListDeadline)
	defer cancel()
	f, err := searchAll(ctx, runner)
	if err != nil {
		return ListResult{}, err
	}
	list := make([]Listed, len(f.prs))
	for i, pr := range f.prs {
		list[i] = Listed{ID: f.ids[i], Repository: pr.Repository, Number: pr.Number, Title: pr.Title, URL: pr.URL, Author: pr.Author,
			AuthorIsBot: pr.AuthorIsBot, Draft: pr.Draft, Approvals: pr.Approvals, CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt, Reasons: pr.Reasons, NeedsYou: searchNeeds(pr)}
	}
	return ListResult{IncompleteReasons: f.incomplete, PullRequests: list}, nil
}

// ValidateDetailIDs checks the public details command's input.
func ValidateDetailIDs(ids []string) error {
	if len(ids) < 1 || len(ids) > 100 {
		return errors.New("provide between 1 and 100 --id values")
	}
	for _, id := range ids {
		if !nodeID.MatchString(id) {
			return errors.New("each --id must be a GitHub node ID (letters, digits, _, = or -)")
		}
	}
	return nil
}

// Details reads the given IDs in order within Deadline. A batch without
// details leaves its pull requests unavailable with a reason.
func Details(ctx context.Context, runner process.Runner, ids []string) ([]Detailed, error) {
	if err := ValidateDetailIDs(ids); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	prs := make([]PullRequest, len(ids))
	for i := range prs {
		prs[i].Detail = "unavailable"
	}
	reasons, err := details(ctx, runner, ids, prs, false)
	if err != nil {
		return nil, err
	}
	rows := make([]Detailed, len(prs))
	for i, pr := range prs {
		rows[i] = Detailed{ID: ids[i], Repository: pr.Repository, Number: pr.Number, Detail: pr.Detail,
			ReviewDecision: pr.ReviewDecision, Checks: pr.Checks, Mergeable: pr.Mergeable, MergeState: pr.MergeState,
			UnresolvedThreads: pr.UnresolvedThreads, NeedsYou: detailNeeds(pr, pr.UnresolvedThreads != nil)}
		if reasons[i] != detailOK {
			rows[i].DetailReason = &reasons[i]
		}
	}
	return rows, nil
}

func (it searchItem) pullRequest() PullRequest {
	approvals := 0
	for _, review := range it.LatestOpinionatedReviews.Nodes {
		if review.State == "APPROVED" {
			approvals++
		}
	}
	return PullRequest{Repository: it.Repository.NameWithOwner, Number: it.Number, Title: it.Title, URL: it.URL,
		Author: it.Author.Login, AuthorIsBot: it.Author.Type == githubBotType, Draft: it.IsDraft, CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt,
		Approvals: &approvals, Reasons: []Reason{}, Detail: "unavailable"}
}

// batchSize bounds the pull requests of one details call; GitHub answered 502
// when one call asked for dozens of pull requests with their review threads.
const batchSize = 20

const detailsQuery = `query{viewer{login} nodes(ids:[%s]){... on PullRequest{id author{login} number repository{nameWithOwner} reviewDecision mergeable mergeStateStatus ` +
	`commits(last:1){nodes{commit{statusCheckRollup{state}}}} reviewThreads(first:100){nodes{isResolved}}}}}`

// details fills the detail fields in batches of at most 20. An unavailable
// batch fails Read, while Details marks each ID with a detail_reason.
func details(ctx context.Context, runner process.Runner, ids []string, prs []PullRequest, strict bool) ([]string, error) {
	reasons := make([]string, len(ids))
	offset := 0
	for batch := range slices.Chunk(ids, batchSize) {
		end := offset + len(batch)
		err := readBatch(ctx, runner, batch, prs[offset:end], strict)
		switch {
		case err == nil:
			for i, pr := range prs[offset:end] {
				if pr.Detail != "available" {
					reasons[offset+i] = DetailRefused
				}
			}
		case strict || errors.Is(err, ghapi.ErrMissing) || errors.Is(err, ghapi.ErrAuth) || errors.Is(err, ghapi.ErrRateLimited) || errors.Is(err, ghapi.ErrRateLimitState):
			return nil, err
		default:
			reason := DetailFailed
			if errors.Is(err, ghapi.ErrTimeout) {
				reason = DetailTimeout
			}
			for i := offset; i < end; i++ {
				reasons[i] = reason
			}
		}
		offset = end
	}
	return reasons, nil
}

// readBatch reads one batch and fills the pull requests GitHub returned.
func readBatch(ctx context.Context, runner process.Runner, ids []string, prs []PullRequest, fromSearch bool) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: the details did not come within %s", ghapi.ErrTimeout, Deadline)
	}
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = `"` + id + `"`
	}
	stdout, err := runGraphQL(ctx, runner, fmt.Sprintf(detailsQuery, strings.Join(quoted, ",")))
	if errors.Is(err, ghapi.ErrNotPermitted) {
		return fmt.Errorf("%w: GitHub refused the details", ghapi.ErrFailed)
	}
	if err != nil {
		return err
	}
	var body struct {
		Data *struct {
			Viewer struct{ Login string }
			Nodes  []*detailNode
		}
	}
	if json.Unmarshal(stdout, &body) != nil || body.Data == nil || body.Data.Viewer.Login == "" || len(body.Data.Nodes) != len(ids) {
		return fmt.Errorf("%w: unreadable GitHub details", ghapi.ErrFailed)
	}
	for i, n := range body.Data.Nodes {
		if n == nil || n.ID != ids[i] {
			continue
		}
		own := strings.EqualFold(n.Author.Login, body.Data.Viewer.Login)
		if fromSearch {
			own = hasReason(prs[i], "author")
		} else {
			prs[i].Repository, prs[i].Number = n.Repository.NameWithOwner, n.Number
		}
		n.fill(&prs[i], own)
	}
	return nil
}

func runGraphQL(ctx context.Context, runner process.Runner, query string) ([]byte, error) {
	return ghapi.Run(ctx, runner, []string{"api", "graphql", "-f", "query=" + query})
}

// detailNode is one pull request in the GraphQL answer; null when GitHub refused it.
type detailNode struct {
	ID               string
	Author           struct{ Login string }
	Number           int
	Repository       struct{ NameWithOwner string }
	ReviewDecision   *string `json:"reviewDecision"`
	Mergeable        *string `json:"mergeable"`
	MergeStateStatus *string `json:"mergeStateStatus"`
	Commits          struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	ReviewThreads struct {
		Nodes []struct {
			IsResolved bool `json:"isResolved"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
}

// fill copies the details into pr; unresolved threads only for the user's own.
func (n *detailNode) fill(pr *PullRequest, own bool) {
	pr.Detail, pr.ReviewDecision, pr.Mergeable, pr.MergeState = "available", n.ReviewDecision, n.Mergeable, n.MergeStateStatus
	if c := n.Commits.Nodes; len(c) == 1 && c[0].Commit.StatusCheckRollup != nil {
		pr.Checks = &c[0].Commit.StatusCheckRollup.State
	}
	if own {
		unresolved := 0
		for _, t := range n.ReviewThreads.Nodes {
			if !t.IsResolved {
				unresolved++
			}
		}
		pr.UnresolvedThreads = &unresolved
	}
}

// searchNeeds and detailNeeds follow the table in the contract, in its order;
// each reason comes from one field.
func searchNeeds(pr PullRequest) []string {
	return needs([]rule{
		{"review_requested", hasReason(pr, "review_requested")},
		{"assigned", hasReason(pr, "assigned")},
	})
}

func detailNeeds(pr PullRequest, own bool) []string {
	is := func(v *string, values ...string) bool {
		for _, want := range values {
			if v != nil && *v == want {
				return true
			}
		}
		return false
	}
	return needs([]rule{
		{"changes_requested", own && is(pr.ReviewDecision, "CHANGES_REQUESTED")},
		{"checks_failed", own && is(pr.Checks, "FAILURE", "ERROR")},
		{"conflict", own && is(pr.Mergeable, "CONFLICTING")},
		{"unresolved_threads", own && pr.UnresolvedThreads != nil && *pr.UnresolvedThreads > 0},
		{"ready_to_merge", own && is(pr.MergeState, "CLEAN")},
	})
}

type rule struct {
	name string
	when bool
}

func needs(rules []rule) []string {
	out := []string{}
	for _, r := range rules {
		if r.when {
			out = append(out, r.name)
		}
	}
	return out
}

func hasReason(pr PullRequest, kind string) bool {
	for _, r := range pr.Reasons {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

func appendOnce(list []string, value string) []string {
	for _, v := range list {
		if v == value {
			return list
		}
	}
	return append(list, value)
}
