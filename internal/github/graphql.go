package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type pageInfo struct {
	HasNextPage bool
	EndCursor   string
}

type connection[T any] struct {
	Nodes    []T
	PageInfo pageInfo
}

func (p pageInfo) next(previous string) (*string, error) {
	if !p.HasNextPage {
		return nil, nil
	}
	if p.EndCursor == "" || p.EndCursor == previous {
		return nil, errors.New("invalid GitHub GraphQL pagination cursor")
	}
	return &p.EndCursor, nil
}

type graphQLError struct {
	Type       string
	Message    string
	Path       json.RawMessage
	Extensions json.RawMessage
}

func (c *Client) graphQL(ctx context.Context, operation, query string, variables map[string]any, result any) error {
	payload := map[string]any{"query": query, "variables": variables}
	data, headers, err := c.request(ctx, http.MethodPost, "/graphql", jsonMediaType, payload, maxResponseBytes)
	// GitHub can echo mutation inputs in validation messages.
	_, hasBody := variables["body"]
	if err != nil {
		requestErr := fmt.Errorf("GitHub GraphQL %s%s: %w", operation, graphQLRequestDetails(headers), err)
		var failure struct {
			Errors  json.RawMessage
			Message json.RawMessage
		}
		if len(data) > 0 && json.Unmarshal(data, &failure) == nil {
			var message string
			var operationErrors []graphQLError
			_ = json.Unmarshal(failure.Message, &message)
			_ = json.Unmarshal(failure.Errors, &operationErrors)
			details := c.graphQLErrorDetails(message, operationErrors, !hasBody)
			if details != "" {
				return fmt.Errorf("%w: %s", requestErr, details)
			}
		}
		return requestErr
	}
	var response struct {
		Data   json.RawMessage
		Errors []graphQLError
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return fmt.Errorf("decode GitHub GraphQL %s response%s: %w", operation, graphQLRequestDetails(headers), err)
	}
	if len(response.Errors) > 0 || len(response.Data) == 0 || bytes.Equal(response.Data, []byte("null")) {
		details := c.graphQLErrorDetails("", response.Errors, !hasBody)
		if details == "" {
			details = "response contained no data"
		}
		for _, failure := range response.Errors {
			if failure.Type == "RATE_LIMITED" || failure.Type == "ABUSE_DETECTED" || strings.Contains(failure.Message, "secondary rate limit") {
				c.pause(nil)
				return fmt.Errorf("GitHub GraphQL %s%s: %s: %w", operation, graphQLRequestDetails(headers), details, ErrRateLimited)
			}
		}
		return fmt.Errorf("GitHub GraphQL %s rejected%s: %s", operation, graphQLRequestDetails(headers), details)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(response.Data, result); err != nil {
		return fmt.Errorf("decode GitHub GraphQL %s data%s: %w", operation, graphQLRequestDetails(headers), err)
	}
	return nil
}

func graphQLRequestDetails(headers http.Header) string {
	var fields []string
	for _, header := range []struct{ name, label string }{
		{"X-GitHub-Request-Id", "request_id"},
		{"X-RateLimit-Remaining", "rate_limit_remaining"},
		{"X-RateLimit-Reset", "rate_limit_reset"},
		{"Retry-After", "retry_after"},
	} {
		if value := headers.Get(header.name); value != "" {
			fields = append(fields, header.label+"="+strconv.Quote(value))
		}
	}
	if len(fields) == 0 {
		return ""
	}
	return " (" + strings.Join(fields, ", ") + ")"
}

func (c *Client) graphQLErrorDetails(message string, failures []graphQLError, includeMessage bool) string {
	const maxErrors = 3
	details := make([]string, 0, min(len(failures), maxErrors)+2)
	if message != "" {
		details = append(details, "message="+strconv.Quote(c.graphQLLogMessage(message, includeMessage)))
	}
	for _, failure := range failures[:min(len(failures), maxErrors)] {
		details = append(details, fmt.Sprintf("type=%q code=%q path=%q message=%q",
			c.graphQLLogValue(failure.Type), c.graphQLLogValue(graphQLErrorCode(failure.Extensions)),
			c.graphQLLogValue(string(failure.Path)), c.graphQLLogMessage(failure.Message, includeMessage)))
	}
	if omitted := len(failures) - maxErrors; omitted > 0 {
		details = append(details, fmt.Sprintf("%d more errors", omitted))
	}
	return strings.Join(details, "; ")
}

func graphQLErrorCode(rawExtensions json.RawMessage) string {
	var extensions struct{ Code json.RawMessage }
	if json.Unmarshal(rawExtensions, &extensions) != nil || len(extensions.Code) == 0 {
		return ""
	}
	raw := extensions.Code
	if raw[0] == '"' {
		var code string
		_ = json.Unmarshal(raw, &code) // The outer JSON decoder already validated the string.
		return code
	}
	if raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
		return string(raw)
	}
	return ""
}

func (c *Client) graphQLLogMessage(message string, includeMessage bool) string {
	if !includeMessage && message != "" {
		return "[omitted for mutation with comment body]"
	}
	return c.graphQLLogValue(message)
}

func (c *Client) graphQLLogValue(value string) string {
	if c.token != "" {
		value = strings.ReplaceAll(value, c.token, "[redacted]")
	}
	value = strings.Join(strings.Fields(value), " ")
	const maxBytes = 512
	for offset := range value {
		if offset >= maxBytes {
			return value[:offset] + "…"
		}
	}
	return value
}

const discoveryQuery = `query($owner: String!, $repo: String!, $login: String!, $cursor: String) {
  repository(owner: $owner, name: $repo) {
    databaseId
    pullRequests(first: 25, states: OPEN, after: $cursor) {
      nodes {
        number
        reviewRequests(first: 100) {
          nodes { requestedReviewer { ... on User { databaseId } } }
          pageInfo { hasNextPage }
        }
        reviews(first: 1, author: $login, states: [PENDING]) { nodes { id } }
      }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

func (c *Client) ListPullRequestsForReview(ctx context.Context, reviewerID int64) ([]PullRequest, error) {
	if reviewerID <= 0 || reviewerID != c.viewer.ID {
		return nil, errors.New("invalid GitHub reviewer identity")
	}
	repositories, err := c.refreshRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var candidates []PullRequest
	for _, repository := range repositories {
		owner, repo, _ := strings.Cut(repository.FullName, "/")
		var cursor *string
		for {
			var result struct {
				Repository struct {
					DatabaseID   int64
					PullRequests connection[struct {
						Number         int64
						ReviewRequests connection[struct{ RequestedReviewer struct{ DatabaseID int64 } }]
						Reviews        connection[struct{ ID string }]
					}]
				}
			}
			if err := c.graphQL(ctx, "list open pull requests", discoveryQuery, map[string]any{
				"owner": owner, "repo": repo, "login": c.viewer.Username, "cursor": cursor,
			}, &result); err != nil {
				return nil, fmt.Errorf("discover review requests in %s: %w", repository.FullName, err)
			}
			if result.Repository.DatabaseID != repository.ID {
				return nil, errors.New("GitHub repository identity changed")
			}
			pulls := result.Repository.PullRequests
			for _, pr := range pulls.Nodes {
				if pr.Number <= 0 || pr.ReviewRequests.PageInfo.HasNextPage {
					return nil, errors.New("incomplete GitHub pull request listing")
				}
				assigned := slices.ContainsFunc(pr.ReviewRequests.Nodes, func(node struct{ RequestedReviewer struct{ DatabaseID int64 } }) bool {
					return node.RequestedReviewer.DatabaseID == reviewerID
				})
				pending := len(pr.Reviews.Nodes) > 0
				if assigned || pending {
					candidates = append(candidates, PullRequest{RepositoryID: repository.ID, Number: pr.Number, HasPendingReview: pending})
				}
			}
			var previous string
			if cursor != nil {
				previous = *cursor
			}
			next, err := pulls.PageInfo.next(previous)
			if err != nil {
				return nil, err
			}
			if next == nil {
				break
			}
			cursor = next
		}
	}
	return candidates, nil
}

// GitHub encodes its GraphQL BigInt scalar as a decimal string.
type databaseID int64

func (id *databaseID) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	value, err := strconv.ParseInt(strings.Trim(string(data), `"`), 10, 64)
	if err != nil {
		return errors.New("invalid GitHub database ID")
	}
	*id = databaseID(value)
	return nil
}

type graphUser struct {
	DatabaseID int64
	Login      string
}

func (u graphUser) user() User {
	return User{ID: u.DatabaseID, Username: u.Login}
}

type graphComment struct {
	FullDatabaseID    databaseID
	Body              string
	CreatedAt         time.Time
	Author            graphUser
	PullRequestReview struct{ ID, State string }
}

type graphThread struct {
	ID                 string
	IsOutdated         bool
	IsResolved         bool
	ResolvedBy         graphUser
	ViewerCanResolve   bool
	ViewerCanUnresolve bool
	ViewerCanReply     bool
	Comments           connection[graphComment]
}

const commentFields = `fullDatabaseId body createdAt author { login ... on User { databaseId } }
  pullRequestReview { id state }`

const threadListQuery = `query($owner: String!, $repo: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $repo) {
    databaseId
    pullRequest(number: $number) {
      reviewThreads(first: 25, after: $cursor) {
        nodes {
          id isOutdated isResolved resolvedBy { login databaseId }
          viewerCanResolve viewerCanUnresolve viewerCanReply
          comments(first: 50) {
            nodes { ` + commentFields + ` }
            pageInfo { hasNextPage endCursor }
          }
        }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`

const threadCommentsQuery = `query($id: ID!, $cursor: String!) {
  node(id: $id) {
    ... on PullRequestReviewThread {
      comments(first: 50, after: $cursor) {
        nodes { ` + commentFields + ` }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`

func (c *Client) ListPullRequestDiscussions(ctx context.Context, repositoryID, number int64) ([]Discussion, error) {
	repository, err := c.repository(repositoryID)
	if err != nil {
		return nil, err
	}
	owner, repo, _ := strings.Cut(repository.FullName, "/")
	var discussions []Discussion
	var cursor *string
	for {
		var result struct {
			Repository struct {
				DatabaseID  int64
				PullRequest *struct{ ReviewThreads connection[graphThread] }
			}
		}
		if err := c.graphQL(ctx, "list review threads", threadListQuery, map[string]any{
			"owner": owner, "repo": repo, "number": number, "cursor": cursor,
		}, &result); err != nil {
			return nil, err
		}
		if result.Repository.DatabaseID != repositoryID || result.Repository.PullRequest == nil {
			return nil, errors.New("GitHub review threads belong to an unexpected pull request")
		}
		threads := result.Repository.PullRequest.ReviewThreads
		for _, thread := range threads.Nodes {
			discussion, err := c.discussion(ctx, thread)
			if err != nil {
				return nil, err
			}
			discussions = append(discussions, discussion)
		}
		var previous string
		if cursor != nil {
			previous = *cursor
		}
		cursor, err = threads.PageInfo.next(previous)
		if err != nil || cursor == nil {
			return discussions, err
		}
	}
}

func (c *Client) discussion(ctx context.Context, thread graphThread) (Discussion, error) {
	discussion := Discussion{
		ID: thread.ID, Resolvable: true, Resolved: thread.IsResolved,
		ResolvedBy: thread.ResolvedBy.user(), ViewerCanReply: thread.ViewerCanReply,
		ViewerCanResolve: thread.ViewerCanResolve, ViewerCanUnresolve: thread.ViewerCanUnresolve,
	}
	switch {
	case thread.IsOutdated:
		discussion.ResolutionCause = ResolutionCauseOutdatedByPush
	case thread.IsResolved && thread.ResolvedBy.DatabaseID > 0:
		discussion.ResolutionCause = ResolutionCauseExplicit
	case thread.IsResolved:
		discussion.ResolutionCause = ResolutionCauseUnknown
	}
	comments := thread.Comments
	var previous string
	for {
		for _, comment := range comments.Nodes {
			discussion.Notes = append(discussion.Notes, Note{
				ID: int64(comment.FullDatabaseID), Body: comment.Body, Author: comment.Author.user(),
				CreatedAt: comment.CreatedAt, Resolvable: true, Resolved: thread.IsResolved,
				ReviewNodeID: comment.PullRequestReview.ID,
				Pending:      comment.PullRequestReview.State == "PENDING",
			})
		}
		cursor, err := comments.PageInfo.next(previous)
		if err != nil || cursor == nil {
			return discussion, err
		}
		previous = *cursor
		var result struct {
			Node *struct{ Comments connection[graphComment] }
		}
		if err := c.graphQL(ctx, "list review thread comments", threadCommentsQuery, map[string]any{"id": thread.ID, "cursor": cursor}, &result); err != nil {
			return Discussion{}, err
		}
		if result.Node == nil {
			return Discussion{}, ErrReviewInputChanged
		}
		comments = result.Node.Comments
	}
}

func (c *Client) AddReviewReply(ctx context.Context, threadID, reviewNodeID, body string) error {
	const mutation = `mutation($thread: ID!, $review: ID!, $body: String!) {
	  addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: $thread, pullRequestReviewId: $review, body: $body}) {
	    comment { id }
	  }
	}`
	return c.graphQL(ctx, "add review thread reply", mutation, map[string]any{"thread": threadID, "review": reviewNodeID, "body": body}, nil)
}

func (c *Client) SetReviewThreadResolved(ctx context.Context, threadID string, resolved bool) error {
	mutation := "unresolveReviewThread"
	if resolved {
		mutation = "resolveReviewThread"
	}
	query := "mutation($id: ID!) {" + mutation + "(input: {threadId: $id}) { thread { id } }}"
	return c.graphQL(ctx, mutation, query, map[string]any{"id": threadID}, nil)
}
