package fakegithub

import (
	"fmt"
	"time"
)

// This file turns model state into the JSON the real REST API returns. Field
// names and order were copied from recorded responses (see testdata/); the
// shape tests compare the two. Values GitHub computes from data the fake does
// not model (diff stats, reactions, labels) are fixed zero values.

const (
	timeFormat = "2006-01-02T15:04:05Z"
	htmlBase   = "https://github.com"
)

func ts(t time.Time) string { return t.UTC().Format(timeFormat) }

func tsPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := ts(*t)
	return &v
}

func strPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

type apiUser struct {
	Login             string `json:"login"`
	ID                int64  `json:"id"`
	NodeID            string `json:"node_id"`
	AvatarURL         string `json:"avatar_url"`
	GravatarID        string `json:"gravatar_id"`
	URL               string `json:"url"`
	HTMLURL           string `json:"html_url"`
	FollowersURL      string `json:"followers_url"`
	FollowingURL      string `json:"following_url"`
	GistsURL          string `json:"gists_url"`
	StarredURL        string `json:"starred_url"`
	SubscriptionsURL  string `json:"subscriptions_url"`
	OrganizationsURL  string `json:"organizations_url"`
	ReposURL          string `json:"repos_url"`
	EventsURL         string `json:"events_url"`
	ReceivedEventsURL string `json:"received_events_url"`
	Type              string `json:"type"`
	UserViewType      string `json:"user_view_type"`
	SiteAdmin         bool   `json:"site_admin"`
}

// apiRepo is a subset of the real repository object (which has about 80
// fields): identity, ownership and dates only. Add fields as consumers need.
type apiRepo struct {
	ID            int64    `json:"id"`
	NodeID        string   `json:"node_id"`
	Name          string   `json:"name"`
	FullName      string   `json:"full_name"`
	Private       bool     `json:"private"`
	Owner         *apiUser `json:"owner"`
	HTMLURL       string   `json:"html_url"`
	Description   *string  `json:"description"`
	Fork          bool     `json:"fork"`
	URL           string   `json:"url"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	PushedAt      string   `json:"pushed_at"`
	Visibility    string   `json:"visibility"`
	DefaultBranch string   `json:"default_branch"`
}

type apiBranch struct {
	Label string   `json:"label"`
	Ref   string   `json:"ref"`
	SHA   string   `json:"sha"`
	User  *apiUser `json:"user"`
	Repo  *apiRepo `json:"repo"`
}

type apiHref struct {
	Href string `json:"href"`
}

type apiPullLinks struct {
	Self           apiHref `json:"self"`
	HTML           apiHref `json:"html"`
	Issue          apiHref `json:"issue"`
	Comments       apiHref `json:"comments"`
	ReviewComments apiHref `json:"review_comments"`
	ReviewComment  apiHref `json:"review_comment"`
	Commits        apiHref `json:"commits"`
	Statuses       apiHref `json:"statuses"`
}

// apiPull is one element of GET /repos/{o}/{r}/pulls.
type apiPull struct {
	URL                string       `json:"url"`
	ID                 int64        `json:"id"`
	NodeID             string       `json:"node_id"`
	HTMLURL            string       `json:"html_url"`
	DiffURL            string       `json:"diff_url"`
	PatchURL           string       `json:"patch_url"`
	IssueURL           string       `json:"issue_url"`
	Number             int          `json:"number"`
	State              string       `json:"state"`
	Locked             bool         `json:"locked"`
	Title              string       `json:"title"`
	User               *apiUser     `json:"user"`
	Body               *string      `json:"body"`
	CreatedAt          string       `json:"created_at"`
	UpdatedAt          string       `json:"updated_at"`
	ClosedAt           *string      `json:"closed_at"`
	MergedAt           *string      `json:"merged_at"`
	MergeCommitSHA     *string      `json:"merge_commit_sha"`
	Assignee           *apiUser     `json:"assignee"`
	Assignees          []apiUser    `json:"assignees"`
	RequestedReviewers []apiUser    `json:"requested_reviewers"`
	RequestedTeams     []struct{}   `json:"requested_teams"`
	Labels             []struct{}   `json:"labels"`
	Milestone          *struct{}    `json:"milestone"`
	Draft              bool         `json:"draft"`
	CommitsURL         string       `json:"commits_url"`
	ReviewCommentsURL  string       `json:"review_comments_url"`
	ReviewCommentURL   string       `json:"review_comment_url"`
	CommentsURL        string       `json:"comments_url"`
	StatusesURL        string       `json:"statuses_url"`
	Head               apiBranch    `json:"head"`
	Base               apiBranch    `json:"base"`
	Links              apiPullLinks `json:"_links"`
	AuthorAssociation  string       `json:"author_association"`
	AutoMerge          *struct{}    `json:"auto_merge"`
	ActiveLockReason   *string      `json:"active_lock_reason"`
}

// apiPullDetail is GET /repos/{o}/{r}/pulls/{n}: the list element plus the
// fields only the single-PR endpoint has.
type apiPullDetail struct {
	apiPull
	Merged              bool     `json:"merged"`
	Mergeable           *bool    `json:"mergeable"`
	Rebaseable          *bool    `json:"rebaseable"`
	MergeableState      string   `json:"mergeable_state"`
	MergedBy            *apiUser `json:"merged_by"`
	Comments            int      `json:"comments"`
	ReviewComments      int      `json:"review_comments"`
	MaintainerCanModify bool     `json:"maintainer_can_modify"`
	Commits             int      `json:"commits"`
	Additions           int      `json:"additions"`
	Deletions           int      `json:"deletions"`
	ChangedFiles        int      `json:"changed_files"`
}

// renderer carries what rendering needs besides the object itself: the URL
// prefix of this fake and the repo the object lives in.
type renderer struct {
	s    *Server
	base string
	repo *repoState
}

func (rn renderer) repoURL() string {
	return fmt.Sprintf("%s/repos/%s/%s", rn.base, rn.repo.Owner, rn.repo.Name)
}

func (rn renderer) repoHTML() string {
	return fmt.Sprintf("%s/%s/%s", htmlBase, rn.repo.Owner, rn.repo.Name)
}

func (rn renderer) user(login string) *apiUser {
	u := rn.s.user(login)
	api := rn.base + "/users/" + u.Login
	return &apiUser{
		Login:             u.Login,
		ID:                u.ID,
		NodeID:            fmt.Sprintf("FAKE_U_%d", u.ID),
		AvatarURL:         fmt.Sprintf("https://avatars.githubusercontent.com/u/%d?v=4", u.ID),
		URL:               api,
		HTMLURL:           htmlBase + "/" + u.Login,
		FollowersURL:      api + "/followers",
		FollowingURL:      api + "/following{/other_user}",
		GistsURL:          api + "/gists{/gist_id}",
		StarredURL:        api + "/starred{/owner}{/repo}",
		SubscriptionsURL:  api + "/subscriptions",
		OrganizationsURL:  api + "/orgs",
		ReposURL:          api + "/repos",
		EventsURL:         api + "/events{/privacy}",
		ReceivedEventsURL: api + "/received_events",
		Type:              u.Type,
		UserViewType:      "public",
	}
}

func (rn renderer) association(login string) string {
	if login == rn.repo.Owner {
		return "OWNER"
	}
	return "NONE"
}

func (rn renderer) apiRepo() *apiRepo {
	r := rn.repo
	return &apiRepo{
		ID:            r.ID,
		NodeID:        fmt.Sprintf("FAKE_R_%d", r.ID),
		Name:          r.Name,
		FullName:      r.Owner + "/" + r.Name,
		Owner:         rn.user(r.Owner),
		HTMLURL:       rn.repoHTML(),
		URL:           rn.repoURL(),
		CreatedAt:     ts(r.CreatedAt),
		UpdatedAt:     ts(r.CreatedAt),
		PushedAt:      ts(r.CreatedAt),
		Visibility:    "public",
		DefaultBranch: r.DefaultBranch,
	}
}

func (rn renderer) branch(ref, sha string) apiBranch {
	return apiBranch{
		Label: rn.repo.Owner + ":" + ref,
		Ref:   ref,
		SHA:   sha,
		User:  rn.user(rn.repo.Owner),
		Repo:  rn.apiRepo(),
	}
}

func (rn renderer) pull(p *PR) apiPull {
	api := fmt.Sprintf("%s/pulls/%d", rn.repoURL(), p.Number)
	issue := fmt.Sprintf("%s/issues/%d", rn.repoURL(), p.Number)
	html := fmt.Sprintf("%s/pull/%d", rn.repoHTML(), p.Number)
	statuses := rn.repoURL() + "/statuses/" + p.HeadSHA
	reviewComment := rn.repoURL() + "/pulls/comments{/number}"
	return apiPull{
		URL:                api,
		ID:                 p.ID,
		NodeID:             fmt.Sprintf("FAKE_PR_%d", p.ID),
		HTMLURL:            html,
		DiffURL:            html + ".diff",
		PatchURL:           html + ".patch",
		IssueURL:           issue,
		Number:             p.Number,
		State:              p.State,
		Title:              p.Title,
		User:               rn.user(p.Author),
		Body:               strPtr(p.Body),
		CreatedAt:          ts(p.CreatedAt),
		UpdatedAt:          ts(p.UpdatedAt),
		ClosedAt:           tsPtr(p.ClosedAt),
		MergedAt:           tsPtr(p.MergedAt),
		MergeCommitSHA:     strPtr(p.MergeCommitSHA),
		Assignees:          []apiUser{},
		RequestedReviewers: []apiUser{},
		RequestedTeams:     []struct{}{},
		Labels:             []struct{}{},
		Draft:              p.Draft,
		CommitsURL:         api + "/commits",
		ReviewCommentsURL:  api + "/comments",
		ReviewCommentURL:   reviewComment,
		CommentsURL:        issue + "/comments",
		StatusesURL:        statuses,
		Head:               rn.branch(p.HeadRef, p.HeadSHA),
		Base:               rn.branch(p.BaseRef, p.BaseSHA),
		Links: apiPullLinks{
			Self:           apiHref{api},
			HTML:           apiHref{html},
			Issue:          apiHref{issue},
			Comments:       apiHref{issue + "/comments"},
			ReviewComments: apiHref{api + "/comments"},
			ReviewComment:  apiHref{reviewComment},
			Commits:        apiHref{api + "/commits"},
			Statuses:       apiHref{statuses},
		},
		AuthorAssociation: rn.association(p.Author),
	}
}

func (rn renderer) pullDetail(p *PR) apiPullDetail {
	d := apiPullDetail{
		apiPull:        rn.pull(p),
		Merged:         p.Merged,
		MergeableState: "unknown",
		Comments:       p.count(KindCommented),
		Commits:        p.count(KindCommitted),
	}
	if p.State == StateOpen {
		yes := true
		d.Mergeable, d.Rebaseable = &yes, &yes
		d.MergeableState = "clean"
		if p.Draft {
			d.MergeableState = "draft"
		}
	}
	if p.Merged {
		d.MergedBy = rn.user(p.MergedBy)
	}
	return d
}

type apiGitActor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

type apiCommitRef struct {
	SHA     string `json:"sha"`
	URL     string `json:"url"`
	HTMLURL string `json:"html_url,omitempty"`
}

type apiVerification struct {
	Verified   bool    `json:"verified"`
	Reason     string  `json:"reason"`
	Signature  *string `json:"signature"`
	Payload    *string `json:"payload"`
	VerifiedAt *string `json:"verified_at"`
}

type apiCommitted struct {
	SHA          string          `json:"sha"`
	NodeID       string          `json:"node_id"`
	URL          string          `json:"url"`
	HTMLURL      string          `json:"html_url"`
	Author       apiGitActor     `json:"author"`
	Committer    apiGitActor     `json:"committer"`
	Tree         apiCommitRef    `json:"tree"`
	Message      string          `json:"message"`
	Parents      []apiCommitRef  `json:"parents"`
	Verification apiVerification `json:"verification"`
	Event        string          `json:"event"`
}

type apiReactions struct {
	URL        string `json:"url"`
	TotalCount int    `json:"total_count"`
	PlusOne    int    `json:"+1"`
	MinusOne   int    `json:"-1"`
	Laugh      int    `json:"laugh"`
	Hooray     int    `json:"hooray"`
	Confused   int    `json:"confused"`
	Heart      int    `json:"heart"`
	Rocket     int    `json:"rocket"`
	Eyes       int    `json:"eyes"`
}

type apiCommented struct {
	URL                   string       `json:"url"`
	HTMLURL               string       `json:"html_url"`
	IssueURL              string       `json:"issue_url"`
	ID                    int64        `json:"id"`
	NodeID                string       `json:"node_id"`
	User                  *apiUser     `json:"user"`
	CreatedAt             string       `json:"created_at"`
	UpdatedAt             string       `json:"updated_at"`
	Body                  string       `json:"body"`
	AuthorAssociation     string       `json:"author_association"`
	Minimized             *struct{}    `json:"minimized"`
	Reactions             apiReactions `json:"reactions"`
	PerformedViaGithubApp *struct{}    `json:"performed_via_github_app"`
	Event                 string       `json:"event"`
	Actor                 *apiUser     `json:"actor"`
}

type apiReviewLinks struct {
	HTML        apiHref `json:"html"`
	PullRequest apiHref `json:"pull_request"`
}

type apiReviewed struct {
	ID                int64          `json:"id"`
	NodeID            string         `json:"node_id"`
	User              *apiUser       `json:"user"`
	Body              string         `json:"body"`
	CommitID          string         `json:"commit_id"`
	State             string         `json:"state"`
	HTMLURL           string         `json:"html_url"`
	PullRequestURL    string         `json:"pull_request_url"`
	Links             apiReviewLinks `json:"_links"`
	SubmittedAt       string         `json:"submitted_at"`
	UpdatedAt         string         `json:"updated_at"`
	AuthorAssociation string         `json:"author_association"`
	Event             string         `json:"event"`
}

// apiIssueEvent is the shape shared by merged, reopened and head_ref_deleted.
type apiIssueEvent struct {
	ID                    int64     `json:"id"`
	NodeID                string    `json:"node_id"`
	URL                   string    `json:"url"`
	Actor                 *apiUser  `json:"actor"`
	Event                 string    `json:"event"`
	CommitID              *string   `json:"commit_id"`
	CommitURL             *string   `json:"commit_url"`
	CreatedAt             string    `json:"created_at"`
	PerformedViaGithubApp *struct{} `json:"performed_via_github_app"`
}

// apiClosedEvent is apiIssueEvent plus the two fields only closed carries.
type apiClosedEvent struct {
	apiIssueEvent
	StateReason *string `json:"state_reason"`
	Intent      *string `json:"intent"`
}

// entry renders one timeline entry. A new kind is one more case here.
func (rn renderer) entry(p *PR, e *Entry) any {
	pullHTML := fmt.Sprintf("%s/pull/%d", rn.repoHTML(), p.Number)
	pullAPI := fmt.Sprintf("%s/pulls/%d", rn.repoURL(), p.Number)
	switch e.Kind {
	case KindCommitted:
		who := apiGitActor{Name: e.Actor, Email: e.Actor + "@users.noreply.example", Date: ts(e.At)}
		parents := make([]apiCommitRef, 0, len(e.Parents))
		for _, sha := range e.Parents {
			parents = append(parents, apiCommitRef{SHA: sha, URL: rn.repoURL() + "/git/commits/" + sha, HTMLURL: rn.repoHTML() + "/commit/" + sha})
		}
		tree := rn.s.treeSHA(e.SHA)
		return apiCommitted{
			SHA:          e.SHA,
			NodeID:       e.NodeID,
			URL:          rn.repoURL() + "/git/commits/" + e.SHA,
			HTMLURL:      rn.repoHTML() + "/commit/" + e.SHA,
			Author:       who,
			Committer:    who,
			Tree:         apiCommitRef{SHA: tree, URL: rn.repoURL() + "/git/trees/" + tree},
			Message:      e.Message,
			Parents:      parents,
			Verification: apiVerification{Reason: "unsigned"},
			Event:        e.Kind,
		}
	case KindCommented:
		api := fmt.Sprintf("%s/issues/comments/%d", rn.repoURL(), e.ID)
		u := rn.user(e.Actor)
		return apiCommented{
			URL:               api,
			HTMLURL:           fmt.Sprintf("%s#issuecomment-%d", pullHTML, e.ID),
			IssueURL:          fmt.Sprintf("%s/issues/%d", rn.repoURL(), p.Number),
			ID:                e.ID,
			NodeID:            e.NodeID,
			User:              u,
			CreatedAt:         ts(e.At),
			UpdatedAt:         ts(e.At),
			Body:              e.Body,
			AuthorAssociation: rn.association(e.Actor),
			Reactions:         apiReactions{URL: api + "/reactions"},
			Event:             e.Kind,
			Actor:             u,
		}
	case KindReviewed:
		html := fmt.Sprintf("%s#pullrequestreview-%d", pullHTML, e.ID)
		return apiReviewed{
			ID:                e.ID,
			NodeID:            e.NodeID,
			User:              rn.user(e.Actor),
			Body:              e.Body,
			CommitID:          e.SHA,
			State:             e.ReviewState,
			HTMLURL:           html,
			PullRequestURL:    pullAPI,
			Links:             apiReviewLinks{HTML: apiHref{html}, PullRequest: apiHref{pullAPI}},
			SubmittedAt:       ts(e.At),
			UpdatedAt:         ts(e.At),
			AuthorAssociation: rn.association(e.Actor),
			Event:             e.Kind,
		}
	}
	ev := apiIssueEvent{
		ID:        e.ID,
		NodeID:    e.NodeID,
		URL:       fmt.Sprintf("%s/issues/events/%d", rn.repoURL(), e.ID),
		Actor:     rn.user(e.Actor),
		Event:     e.Kind,
		CreatedAt: ts(e.At),
	}
	if e.SHA != "" {
		ev.CommitID = strPtr(e.SHA)
		ev.CommitURL = strPtr(rn.repoURL() + "/commits/" + e.SHA)
	}
	if e.Kind == KindClosed {
		return apiClosedEvent{apiIssueEvent: ev}
	}
	return ev
}
