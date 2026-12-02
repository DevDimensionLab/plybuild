package githubprs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/ghapi"
)

const searchQueryPrefix = "is:pr is:open archived:false "

// searchHits keeps the visible GraphQL hits and supplements this alias if
// GitHub returned null nodes, for example when gh lacks SAML authorization.
func searchHits(ctx context.Context, runner process.Runner, qualifier string, result searchResult) ([]searchHit, []string, error) {
	var hits []searchHit
	var incomplete []string
	if result.IssueCount > len(result.Nodes) {
		incomplete = append(incomplete, "search_truncated")
	}
	hidden := false
	for _, node := range result.Nodes {
		if node == nil {
			hidden = true
			continue
		}
		if !nodeID.MatchString(node.ID) {
			return nil, nil, fmt.Errorf("%w: unreadable search result", ghapi.ErrFailed)
		}
		hits = append(hits, searchHit{id: node.ID, pr: node.pullRequest()})
	}
	if !hidden {
		return hits, incomplete, nil
	}

	rest, err := searchREST(ctx, runner, qualifier)
	if err != nil {
		return nil, nil, err
	}
	if rest.TotalCount > len(rest.Items) {
		incomplete = appendOnce(incomplete, "search_truncated")
	}
	if rest.IncompleteResults {
		incomplete = append(incomplete, "search_incomplete")
	}
	for _, item := range rest.Items {
		if !nodeID.MatchString(item.ID) {
			return nil, nil, fmt.Errorf("%w: unreadable search result", ghapi.ErrFailed)
		}
		hits = append(hits, searchHit{id: item.ID, pr: item.pullRequest()})
	}
	return hits, incomplete, nil
}

type restSearchResult struct {
	TotalCount        int              `json:"total_count"`
	IncompleteResults bool             `json:"incomplete_results"`
	Items             []restSearchItem `json:"items"`
}

type restSearchItem struct {
	ID            string `json:"node_id"`
	Number        int    `json:"number"`
	Title         string `json:"title"`
	URL           string `json:"html_url"`
	Draft         bool   `json:"draft"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	RepositoryURL string `json:"repository_url"`
	User          struct{ Login, Type string }
}

func searchREST(ctx context.Context, runner process.Runner, qualifier string) (restSearchResult, error) {
	var response restSearchResult
	err := ghapi.Get(ctx, runner, "search/issues", []string{"q=" + searchQueryPrefix + qualifier, "per_page=100"}, &response)
	if errors.Is(err, ghapi.ErrNotPermitted) {
		return response, fmt.Errorf("%w: GitHub refused the search %s", ghapi.ErrFailed, qualifier)
	}
	return response, err
}

func (it restSearchItem) pullRequest() PullRequest {
	author := it.User.Login
	isBot := it.User.Type == githubBotType
	if isBot {
		author = strings.TrimSuffix(author, "[bot]")
	}
	return PullRequest{Repository: strings.TrimPrefix(it.RepositoryURL, "https://api.github.com/repos/"),
		Number: it.Number, Title: it.Title, URL: it.URL, Author: author, AuthorIsBot: isBot, Draft: it.Draft,
		CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt, Reasons: []Reason{}, Detail: "unavailable"}
}
