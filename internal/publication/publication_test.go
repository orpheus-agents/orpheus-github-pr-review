package publication

import (
	"context"
	"strings"
	"testing"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
	"github.com/orpheus-agents/orpheus-github-pr-review/internal/github"
	"github.com/orpheus-agents/orpheus-github-pr-review/internal/protocol"
	"github.com/orpheus-agents/orpheus-github-pr-review/internal/review"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type fakeGitHub struct {
	Client
	current                   github.PullRequest
	viewer                    github.User
	review                    github.Review
	draft                     github.ReviewDraft
	diff                      github.Diff
	threadSnapshots           [][]github.Discussion
	creates, submits, deletes int
	loseCreate, loseSubmit    bool
}

func (c *fakeGitHub) GetPullRequest(context.Context, int64, int64) (github.PullRequest, error) {
	return c.current, nil
}

func (c *fakeGitHub) GetDiff(context.Context, int64, int64, github.DiffRefs) (github.Diff, error) {
	return c.diff, nil
}

func (c *fakeGitHub) ListPullRequestDiscussions(context.Context, int64, int64) ([]github.Discussion, error) {
	threads := c.threadSnapshots[0]
	c.threadSnapshots = c.threadSnapshots[1:]
	return threads, nil
}

func (c *fakeGitHub) ListReviews(context.Context, int64, int64) ([]github.Review, error) {
	if c.review.ID == 0 {
		return nil, nil
	}
	return []github.Review{c.review}, nil
}

func (c *fakeGitHub) CreateReview(_ context.Context, _, _ int64, draft github.ReviewDraft) (github.Review, error) {
	c.creates++
	c.draft = draft
	c.review = github.Review{ID: 11, NodeID: "review", User: c.viewer, State: "PENDING", Body: draft.Body, CommitID: draft.CommitID}
	if c.loseCreate {
		return github.Review{}, context.DeadlineExceeded
	}
	return c.review, nil
}

func (c *fakeGitHub) SubmitReview(_ context.Context, _, _, _ int64, body string) error {
	c.review.Body = body
	c.submits++
	c.review.State = "COMMENTED"
	c.current.AssignmentID = 0
	c.current.Reviewers = nil
	if c.loseSubmit {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *fakeGitHub) DeletePendingReview(context.Context, int64, int64, int64) error {
	c.deletes++
	c.review = github.Review{}
	return nil
}

func publicationFixture(t *testing.T) (review.Input, *fakeGitHub) {
	t.Helper()
	viewer := github.User{ID: 17, Username: "reviewer"}
	repo := github.Repository{ID: 12, FullName: "org/repo"}
	pr := github.PullRequest{Number: 23, RepositoryID: 12, AssignmentID: 800,
		State: "open", Reviewers: []github.User{viewer}, DiffRefs: github.DiffRefs{BaseSHA: "base", Digest: "diff", HeadSHA: "head"}}
	input, err := review.NewInput(github.Host, viewer, github.ReviewInput{PullRequest: pr, Repository: repo})
	require.NoError(t, err)
	return input, &fakeGitHub{current: pr, viewer: viewer}
}

func TestPendingAndSubmitRecoveryUsesOneReview(t *testing.T) {
	t.Parallel()
	input, client := publicationFixture(t)
	client.loseCreate, client.loseSubmit = true, true
	publisher := New(zap.NewNop(), client, github.Host, "https://orpheus.example")
	err := publisher.PublishError(t.Context(), input, Failure{
		Message: "Public error <detail> @somebody", Code: "run_failed",
		Notes: review.NoteTemplates{Fail: "Review failed.\n\n> {{ .Reason }}"},
	})
	require.NoError(t, err)
	require.Equal(t, 1, client.creates)
	require.Equal(t, 1, client.submits)
	require.Equal(t, "head", client.draft.CommitID)
	require.Contains(t, client.draft.Body, "> Public error &lt;detail&gt; &#64;somebody")
	require.True(t, hasTrailingMarker(client.draft.Body, lifecycleMarker(input, "failed")))

	done, err := publisher.Finalize(t.Context(), input)
	require.NoError(t, err)
	require.True(t, done)
}

func TestStaleRunDoesNotCloseNewRequest(t *testing.T) {
	t.Parallel()
	input, client := publicationFixture(t)
	client.current.AssignmentID++
	client.current.DiffRefs.HeadSHA = "new-head"
	publisher := New(zap.NewNop(), client, github.Host, "")
	require.NoError(t, publisher.Discard(t.Context(), input))
	require.ErrorIs(t, publisher.PublishSkipped(t.Context(), input), ErrReviewInactive)
	require.Zero(t, client.creates)
	require.Zero(t, client.submits)
}

func TestRemovedRequestCleansUpOwnedPendingReview(t *testing.T) {
	t.Parallel()
	input, client := publicationFixture(t)
	client.review = github.Review{ID: 101, NodeID: "pending", User: input.Reviewer,
		State: "PENDING", Body: "Summary\n\n" + lifecycleMarker(input, "complete"), CommitID: "head"}
	input.PullRequest.AssignmentID = 0
	input.PullRequest.Reviewers = nil
	client.current = input.PullRequest
	publisher := New(zap.NewNop(), client, github.Host, "")
	_, err := publisher.Finalize(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, 1, client.deletes)
	require.Zero(t, client.submits)
}

func TestNewRequestClearsDraftForPreviousAssignment(t *testing.T) {
	t.Parallel()

	input, client := publicationFixture(t)
	client.review = github.Review{ID: 101, NodeID: "pending", User: input.Reviewer,
		State: "PENDING", Body: "Summary\n\n" + lifecycleMarker(input, "complete"), CommitID: "head"}
	input.PullRequest.AssignmentID++
	client.current = input.PullRequest
	publisher := New(zap.NewNop(), client, github.Host, "")

	done, err := publisher.Finalize(t.Context(), input)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 1, client.deletes)
	require.NoError(t, publisher.PublishSkipped(t.Context(), input))
	require.Equal(t, 1, client.creates)
	require.Equal(t, 1, client.submits)
}

func TestOutdatedResolutionDoesNotBlockReview(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name                string
		threadChangesDuring bool
	}{
		{name: "outdated when planning"},
		{name: "outdated before applying", threadChangesDuring: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input, client := publicationFixture(t)
			marker := FindingMarker("old-diff", protocol.Finding{ID: "F-0001"})
			thread := github.Discussion{
				ID:               "old-thread",
				ViewerCanReply:   true,
				ViewerCanResolve: true,
				Notes:            []github.Note{{ID: 11, Author: input.Reviewer, Body: "Old finding\n\n" + marker}},
			}
			if test.threadChangesDuring {
				client.threadSnapshots = append(client.threadSnapshots, []github.Discussion{thread})
			}
			thread.ResolutionCause = github.ResolutionCauseOutdatedByPush
			client.threadSnapshots = append(client.threadSnapshots, []github.Discussion{thread})
			publisher := New(zap.NewNop(), client, github.Host, "")
			bundle := protocol.Bundle{
				Confirmed: []protocol.Finding{{ID: "F-0002", Path: "file.go", Line: 1, Side: "RIGHT", Title: "New finding"}},
				Resolutions: []protocol.Resolution{{
					DiscussionID: thread.ID, NoteID: 11, Marker: marker, Body: "Fixed in the current diff.",
				}},
			}

			require.NoError(t, publisher.Publish(t.Context(), input, bundle))
			require.Contains(t, client.draft.Body, "**New finding**")
			require.True(t, hasTrailingMarker(client.draft.Body, lifecycleMarker(input, "complete")))
			require.Equal(t, 1, client.submits)
			require.Empty(t, client.threadSnapshots)
		})
	}
}

func TestInlineCommentsUseGitHubPathAndSide(t *testing.T) {
	t.Parallel()
	files, _, err := gitdiff.Parse(strings.NewReader(`diff --git a/old.go b/new.go
similarity index 50%
rename from old.go
rename to new.go
--- a/old.go
+++ b/new.go
@@ -1,2 +1,2 @@
 context
-old
+new
`))
	require.NoError(t, err)
	diff := github.Diff{Files: files}
	for _, finding := range []protocol.Finding{
		{Path: "old.go", Line: 2, Side: "LEFT"},
		{Path: "new.go", Line: 2, Side: "RIGHT"},
	} {
		comment, ok := inlineComment(diff, finding, "body")
		require.True(t, ok)
		require.Equal(t, github.InlineComment{Path: "new.go", Line: 2, Side: finding.Side, Body: "body"}, comment)
	}
	_, ok := inlineComment(diff, protocol.Finding{Path: "old.go", Line: 1, Side: "LEFT"}, "body")
	require.False(t, ok)
}

func TestPartialReviewRecoversDraftAndLostResponses(t *testing.T) {
	for _, restart := range []bool{false, true} {
		input, client := publicationFixture(t)
		bundle := protocol.Bundle{
			Stage:     protocol.StagePartial,
			Blocked:   protocol.BlockedChecks{{ID: "F-0002", Summary: "Schema unavailable."}, {ID: "F-0003"}},
			Counts:    protocol.Counts{Confirmed: 1, Pending: 2},
			Confirmed: []protocol.Finding{{ID: "F-0001", Path: "service.go", Line: 1, Side: "RIGHT", Title: "Invalid input", Body: "Check input."}},
		}
		client.threadSnapshots = [][]github.Discussion{nil}
		files, _, err := gitdiff.Parse(strings.NewReader("diff --git a/service.go b/service.go\n--- a/service.go\n+++ b/service.go\n@@ -1 +1 @@\n-old\n+new\n"))
		require.NoError(t, err)
		client.diff = github.Diff{Files: files}
		client.loseCreate, client.loseSubmit = true, true
		marker := lifecycleMarker(input, "partial")
		if restart {
			client.review = github.Review{ID: 11, NodeID: "review", User: input.Reviewer, State: "PENDING", CommitID: "head", Body: partialBody(bundle, "en", maxReviewTextBytes) + "\n\nRequest another review once the checks can run.\n\n" + marker}
		}
		publisher := New(zap.NewNop(), client, github.Host, "")
		done, err := publisher.Finalize(t.Context(), input)
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, publisher.Publish(t.Context(), input, bundle, Options{Success: "CUSTOM"}))
		if restart {
			require.Zero(t, client.creates)
		} else {
			require.Equal(t, 1, client.creates)
			require.Len(t, client.draft.Comments, 1)
			require.Contains(t, client.draft.Comments[0].Body, "Invalid input")
		}
		require.Zero(t, client.deletes)
		require.Equal(t, 1, client.submits)
		require.Equal(t, "head", client.review.CommitID)
		require.Contains(t, client.review.Body, "Review incomplete.")
		require.Contains(t, client.review.Body, "Confirmed findings: 1.")
		require.Contains(t, client.review.Body, "Schema unavailable.")
		require.NotContains(t, client.review.Body, "Request another review")
		require.Contains(t, client.review.Body, "One required check could not be completed.")
		require.NotContains(t, client.review.Body, "CUSTOM")
		require.True(t, hasTrailingMarker(client.review.Body, marker))
		done, err = publisher.Finalize(t.Context(), input)
		require.NoError(t, err)
		require.True(t, done)
		client.review.User.ID++
		done, err = publisher.Finalize(t.Context(), input)
		require.NoError(t, err)
		require.False(t, done)
		client.review.User = input.Reviewer
		input.PullRequest.AssignmentID++
		done, err = publisher.Finalize(t.Context(), input)
		require.NoError(t, err)
		require.False(t, done)
	}
}

func TestPartialBodyReservesSpaceForFindings(t *testing.T) {
	for _, size := range []int{59000, 63200, 63522, 64000} {
		input, client := publicationFixture(t)
		client.threadSnapshots = [][]github.Discussion{nil}
		finding := strings.Repeat("x", size)
		bundle := protocol.Bundle{
			Stage:     protocol.StagePartial,
			Blocked:   make(protocol.BlockedChecks, 10),
			Confirmed: []protocol.Finding{{ID: "F-0001", Path: "service.go", Line: 1, Side: "RIGHT", Title: "Invalid input", Body: finding}},
		}
		summary := strings.Repeat("s", 512)
		for i := range bundle.Blocked {
			bundle.Blocked[i].Summary = summary
		}
		publisher := New(zap.NewNop(), client, github.Host, "")
		opts := Options{}
		if size == 63522 {
			opts.Language = "ru"
		}
		err := publisher.Publish(t.Context(), input, bundle, opts)
		if size == 64000 {
			require.Error(t, err)
			require.Zero(t, client.creates)
			continue
		}
		require.NoError(t, err)
		body := client.review.Body
		require.LessOrEqual(t, len(body), maxReviewTextBytes)
		require.Contains(t, body, finding)
		require.True(t, hasTrailingMarker(body, lifecycleMarker(input, "partial")))
		switch size {
		case 63522:
			require.Contains(t, body, "Неполное ревью. Замечаний 1. Проверок осталось 10.")
		case 59000:
			require.Contains(t, body, "Review incomplete.")
			require.Contains(t, body, summary)
			require.Contains(t, body, "Additional unfinished checks:")
		default:
			require.NotContains(t, body, summary)
			require.Contains(t, body, "Unfinished checks: 10.")
		}
	}
}
