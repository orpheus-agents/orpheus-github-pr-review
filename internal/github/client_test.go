package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testDiff = `diff --git a/old name.go b/new name.go
similarity index 75%
rename from old name.go
rename to new name.go
index 7898192..6178079 100644
--- a/old name.go
+++ b/new name.go
@@ -1,2 +1,2 @@
 keep
-old
+new
`

func TestPinnedDiffRequiresAllFilesAndLines(t *testing.T) {
	t.Parallel()

	diff, err := parseDiff([]byte(testDiff), 1, 1, 1)
	require.NoError(t, err)
	require.Len(t, diff.Digest, 64)
	require.Equal(t, "old name.go", diff.Files[0].OldName)
	require.Equal(t, "new name.go", diff.Files[0].NewName)
	for _, test := range []struct {
		body                 string
		files                int
		additions, deletions int64
	}{
		{testDiff, 2, 1, 1},
		{testDiff, 1, 2, 1},
		{strings.TrimSuffix(testDiff, "+new\n"), 1, 1, 1},
		{"GitHub error\n" + testDiff, 1, 1, 1},
	} {
		_, err := parseDiff([]byte(test.body), test.files, test.additions, test.deletions)
		require.ErrorIs(t, err, errInvalidDiff)
	}
}

func TestGetReviewInputBindsTimelineRequestToDiff(t *testing.T) {
	t.Parallel()

	const repo = "/repos/org/repo"
	const pulls = repo + "/pulls/23"
	viewer := User{ID: 17, Username: "reviewer"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pulls, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == diffMediaType {
			_, _ = w.Write([]byte(testDiff))
			return
		}
		_, _ = w.Write([]byte(`{
		  "id":246,"number":23,"state":"open","draft":true,"body":"PR context","html_url":"https://github.com/org/repo/pull/23",
		  "base":{"ref":"main","sha":"base","repo":{"id":12}},"head":{"ref":"fork","sha":"head","repo":null},
		  "requested_reviewers":[{"id":17,"login":"reviewer"}],"changed_files":1,"additions":1,"deletions":1
		}`))
	})
	mux.HandleFunc("GET "+repo+"/issues/23/timeline", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
		  {"id":99,"event":"review_requested","requested_reviewer":{"id":17}},
		  {"id":100,"event":"review_request_removed","requested_reviewer":{"id":17}},
		  {"id":101,"event":"review_requested","requested_reviewer":{"id":17}},
		  {"id":102,"event":"review_requested","requested_reviewer":{"id":19}},
		  {"id":103,"event":"review_requested","requested_team":{"id":17}}
		]`))
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"repository":{"databaseId":12,"pullRequest":{"reviewThreads":{"nodes":[]}}}},"message":{"unrecognized":true}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	client := &Client{http: server.Client(), origin: server.URL, token: "test", viewer: viewer,
		repositories: []Repository{{ID: 12, FullName: "org/repo", CloneURL: "https://github.com/org/repo.git"}}}
	input, err := client.GetReviewInput(t.Context(), 12, 23)
	require.NoError(t, err)
	require.EqualValues(t, 101, input.PullRequest.AssignmentID)
	require.True(t, input.PullRequest.Draft)
	require.Equal(t, "head", input.PullRequest.DiffRefs.HeadSHA)
	require.Len(t, input.PullRequest.DiffRefs.Digest, 64)
	_, err = client.GetReviewInput(t.Context(), 44, 23)
	require.ErrorIs(t, err, ErrRepositoryOutsideScope)
}

func TestSecondaryRateLimitPausesBothReadAndWrite(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		err := client.json(t.Context(), method, "/user", nil, nil)
		require.ErrorIs(t, err, ErrRateLimited)
		require.True(t, IsRetryable(err))
	}
	require.EqualValues(t, 1, calls.Load())
}

func TestSubmitReviewUsesNativeCommentReview(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/org/repo/pulls/23/reviews/11/events" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["event"] != "COMMENT" || body["body"] != "finished" {
			http.Error(w, "invalid review payload", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL,
		repositories: []Repository{{ID: 12, FullName: "org/repo"}}}
	require.NoError(t, client.SubmitReview(context.Background(), 12, 23, 11, "finished"))
}

func TestGraphQLFailureKeepsDiagnostics(t *testing.T) {
	t.Parallel()

	const token = "mock-sensitive-bearer"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-GitHub-Request-Id", "ABC:123")
		w.Header().Set("X-RateLimit-Remaining", "41")
		w.Header().Set("X-RateLimit-Reset", "1796050800")
		_, _ = w.Write([]byte(`{"data":{"repository":{"databaseId":12}},"errors":[
			{"type":"FORBIDDEN","message":"Could not resolve review requests using ` + token + `",
			"path":["repository","pullRequests","nodes",0,"reviewRequests"],"extensions":{"code":"INSUFFICIENT_SCOPES"}}
		]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL, token: token, viewer: User{ID: 17, Username: "reviewer"}}

	err := client.graphQL(t.Context(), "list review threads", threadListQuery, nil, nil)
	require.ErrorContains(t, err, "GitHub GraphQL list review threads")
	require.ErrorContains(t, err, `request_id="ABC:123"`)
	require.ErrorContains(t, err, `rate_limit_remaining="41"`)
	require.ErrorContains(t, err, `rate_limit_reset="1796050800"`)
	require.ErrorContains(t, err, `type="FORBIDDEN" code="INSUFFICIENT_SCOPES"`)
	require.ErrorContains(t, err, "Could not resolve review requests using [redacted]")
	require.ErrorContains(t, err, "reviewRequests")
	require.NotContains(t, err.Error(), token)
}

func TestGraphQLReplyKeepsRateLimitAndOmitsReflectedComment(t *testing.T) {
	t.Parallel()

	const body = "confidential review comment"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-GitHub-Request-Id", "ABC:456")
		w.Header().Set("Retry-After", "60")
		_, _ = w.Write([]byte(`{"errors":[{"type":"RATE_LIMITED","message":"Variable body rejected: ` + body + `","extensions":{"code":429}}],"message":{"unrecognized":true}}`))
	}))
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL}

	err := client.AddReviewReply(t.Context(), "thread-id", "review-id", body)
	require.ErrorIs(t, err, ErrRateLimited)
	require.ErrorContains(t, err, "add review thread reply")
	require.ErrorContains(t, err, `request_id="ABC:456"`)
	require.ErrorContains(t, err, `retry_after="60"`)
	require.ErrorContains(t, err, `type="RATE_LIMITED" code="429"`)
	require.Positive(t, client.secondaryRetryAt.Load())
	require.NotContains(t, err.Error(), body)
}

func TestGraphQLHTTPErrorIncludesGitHubReason(t *testing.T) {
	t.Parallel()

	const message = "You have exceeded a secondary rate limit"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-GitHub-Request-Id", "ABC:789")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"` + message + `","errors":{"unrecognized":true}}`))
	}))
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL}

	err := client.graphQL(t.Context(), "list review threads", threadListQuery, nil, nil)
	require.ErrorIs(t, err, ErrRateLimited)
	require.ErrorContains(t, err, `request_id="ABC:789"`)
	require.ErrorContains(t, err, message)
	require.Positive(t, client.secondaryRetryAt.Load())
}

func TestDiscoveryRefreshesAccessibleRepositoriesAndHonorsOptionalLimit(t *testing.T) {
	t.Parallel()

	var changed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user/repos", func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if changed.Load() {
			if page == "1" {
				_, _ = w.Write([]byte(`[
				  {"id":12,"full_name":"org/previous","clone_url":"https://github.com/org/previous.git","permissions":{"push":false}},
				  {"id":16,"full_name":"OtherOrg/NewRepo","clone_url":"https://github.com/OtherOrg/NewRepo.git","permissions":{"push":true}},
				  {"id":17,"full_name":"another/available","clone_url":"https://github.com/another/available.git","permissions":{"push":true}}
				]`))
			}
			return
		}
		if page == "2" {
			_, _ = w.Write([]byte(`[{"id":12,"full_name":"org/previous","clone_url":"https://github.com/org/previous.git","permissions":{"push":true}}]`))
			return
		}
		items := make([]any, 100)
		for index := range items {
			items[index] = map[string]any{"id": 100 + index, "archived": true, "permissions": map[string]bool{"push": true}}
		}
		_ = json.NewEncoder(w).Encode(items)
	})
	mux.HandleFunc("GET /search/issues", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		switch query {
		case assignedPullRequestsQuery + " repo:org/previous",
			assignedPullRequestsQuery + " repo:OtherOrg/NewRepo repo:another/available",
			assignedPullRequestsQuery + " repo:OtherOrg/NewRepo":
		default:
			http.Error(w, "unexpected search query", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("per_page") != "100" {
			http.Error(w, "unexpected search page size", http.StatusBadRequest)
			return
		}
		const firstPage = `{"total_count":3,"items":[
			{"number":23,"repository_url":"https://api.github.com/repos/org/previous"},
			{"number":23,"repository_url":"https://api.github.com/repos/otherorg/newrepo"},
			{"number":23,"repository_url":"https://api.github.com/repos/another/available"}
		]}`
		_, _ = w.Write([]byte(firstPage))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL, viewer: User{ID: 17, Username: "reviewer"}}

	require.NoError(t, client.RefreshRepositories(t.Context()))
	pulls, err := client.ListPullRequestsForReview(t.Context(), 17)
	require.NoError(t, err)
	require.Equal(t, []PullRequest{{RepositoryID: 12, Number: 23}}, pulls)

	changed.Store(true)
	require.NoError(t, client.RefreshRepositories(t.Context()))
	pulls, err = client.ListPullRequestsForReview(t.Context(), 17)
	require.NoError(t, err)
	require.Equal(t, []PullRequest{{RepositoryID: 16, Number: 23}, {RepositoryID: 17, Number: 23}}, pulls)
	_, err = client.repository(12)
	require.ErrorIs(t, err, ErrRepositoryOutsideScope)

	limited := &Client{http: server.Client(), origin: server.URL, viewer: client.viewer,
		names: []string{"otherorg/newrepo"}}
	require.NoError(t, limited.RefreshRepositories(t.Context()))
	pulls, err = limited.ListPullRequestsForReview(t.Context(), 17)
	require.NoError(t, err)
	require.Equal(t, []PullRequest{{RepositoryID: 16, Number: 23}}, pulls)
}

func TestSearchPagesDeduplicateAndRejectIncompleteResults(t *testing.T) {
	t.Parallel()

	var incomplete atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user/repos", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":12,"full_name":"org/repo","clone_url":"https://github.com/org/repo.git","permissions":{"push":true}}]`))
	})
	mux.HandleFunc("GET /search/issues", func(w http.ResponseWriter, r *http.Request) {
		count := 100
		if r.URL.Query().Get("page") == "2" {
			count = 2
		}
		items := make([]map[string]any, 0, count)
		for i := range count {
			number := i + 1
			if count == 2 {
				number += 99
			}
			items = append(items, map[string]any{"number": number, "repository_url": "https://api.github.com/repos/org/repo"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 101, "incomplete_results": count == 2 && incomplete.Load(), "items": items,
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL, viewer: User{ID: 17}}

	require.NoError(t, client.RefreshRepositories(t.Context()))
	pulls, err := client.ListPullRequestsForReview(t.Context(), 17)
	require.NoError(t, err)
	require.Len(t, pulls, 101)
	require.EqualValues(t, 101, pulls[100].Number)
	incomplete.Store(true)
	pulls, err = client.ListPullRequestsForReview(t.Context(), 17)
	require.ErrorContains(t, err, "incomplete GitHub review request search results")
	require.Nil(t, pulls)
}

func TestGraphQLPrimaryRateLimitHonorsResetAndLeavesRESTAvailable(t *testing.T) {
	t.Parallel()

	reset := time.Now().Add(20 * time.Minute).Unix()
	var graphQLCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
		graphQLCalls.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		_, _ = w.Write([]byte(`{"errors":[{"type":"RATE_LIMIT","message":"API rate limit already exceeded"}]}`))
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":17,"login":"reviewer"}`))
	})
	mux.HandleFunc("GET /search/issues", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &Client{http: server.Client(), origin: server.URL}

	err := client.graphQL(t.Context(), "list review threads", threadListQuery, nil, nil)
	require.ErrorIs(t, err, ErrRateLimited)
	require.Equal(t, reset, client.graphQLRetryAt.Load())
	require.ErrorIs(t, client.graphQL(t.Context(), "list review threads", threadListQuery, nil, nil), ErrRateLimited)
	require.EqualValues(t, 1, graphQLCalls.Load())
	_, err = client.CurrentUser(t.Context())
	require.NoError(t, err)
	require.NoError(t, client.json(t.Context(), http.MethodGet, "/search/issues?page=1", nil, nil))
}
