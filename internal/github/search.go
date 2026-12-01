package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const assignedPullRequestsQuery = "is:pr is:open user-review-requested:@me"

func (c *Client) ListPullRequestsForReview(ctx context.Context, reviewerID int64) ([]PullRequest, error) {
	if reviewerID <= 0 || reviewerID != c.viewer.ID {
		return nil, errors.New("invalid GitHub reviewer identity")
	}
	repositories, err := c.refreshRepositories(ctx)
	if err != nil {
		return nil, err
	}
	// Scope the search on GitHub so unrelated assignments do not fill its
	// result window. Bound the group size to keep the request URL short.
	const repositoriesPerSearch = 40
	var candidates []PullRequest
	for group := range slices.Chunk(repositories, repositoriesPerSearch) {
		pulls, err := c.searchPullRequests(ctx, group)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, pulls...)
	}
	return candidates, nil
}

func (c *Client) searchPullRequests(ctx context.Context, repositories []Repository) ([]PullRequest, error) {
	repositoryIDs := make(map[string]int64, len(repositories))
	var query strings.Builder
	query.WriteString(assignedPullRequestsQuery)
	for _, repo := range repositories {
		repositoryIDs[strings.ToLower(apiOrigin+"/repos/"+repo.FullName)] = repo.ID
		query.WriteString(" repo:")
		query.WriteString(repo.FullName)
	}

	type searchItem struct {
		RepositoryURL string `json:"repository_url"`
		Number        int64  `json:"number"`
	}
	const pageSize = 100
	const resultLimit = 1000
	var candidates []PullRequest
	seen := make(map[[2]int64]bool)
	params := url.Values{
		"q":        {query.String()},
		"per_page": {strconv.Itoa(pageSize)},
	}
	for page := 1; page <= resultLimit/pageSize; page++ {
		params.Set("page", strconv.Itoa(page))
		var result struct {
			TotalCount        int          `json:"total_count"`
			IncompleteResults bool         `json:"incomplete_results"`
			Items             []searchItem `json:"items"`
		}
		if err := c.json(ctx, http.MethodGet, "/search/issues?"+params.Encode(), nil, &result); err != nil {
			return nil, fmt.Errorf("search GitHub review requests: %w", err)
		}
		if result.IncompleteResults || result.TotalCount > resultLimit {
			return nil, errors.New("incomplete GitHub review request search results")
		}
		for _, item := range result.Items {
			if item.Number <= 0 || item.RepositoryURL == "" {
				return nil, errors.New("invalid GitHub review request search result")
			}
			repositoryID := repositoryIDs[strings.ToLower(item.RepositoryURL)]
			key := [2]int64{repositoryID, item.Number}
			if repositoryID != 0 && !seen[key] {
				seen[key] = true
				candidates = append(candidates, PullRequest{RepositoryID: repositoryID, Number: item.Number})
			}
		}
		if len(result.Items) < pageSize {
			break
		}
	}
	return candidates, nil
}
