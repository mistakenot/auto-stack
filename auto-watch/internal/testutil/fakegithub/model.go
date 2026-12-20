package fakegithub

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PR states, as the REST API spells them.
const (
	StateOpen   = "open"
	StateClosed = "closed"
)

// Review states a review can be left with.
const (
	ReviewApproved         = "approved"
	ReviewChangesRequested = "changes_requested"
	ReviewCommented        = "commented"
)

// Timeline entry kinds, as the `event` field of the timeline API spells them.
const (
	KindCommitted      = "committed"
	KindCommented      = "commented"
	KindReviewed       = "reviewed"
	KindMerged         = "merged"
	KindClosed         = "closed"
	KindReopened       = "reopened"
	KindHeadRefDeleted = "head_ref_deleted"
)

// Errors the verbs return; test with errors.Is. The control API maps them to
// 404, 409 and 400.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid")
)

// User is a GitHub account. Users are created on first mention of a login; a
// login ending in "[bot]" is a Bot.
type User struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

// Repo is a snapshot of one repository.
type Repo struct {
	ID            int64     `json:"id"`
	Owner         string    `json:"owner"`
	Name          string    `json:"name"`
	DefaultBranch string    `json:"default_branch"`
	CreatedAt     time.Time `json:"created_at"`
}

// PR is a snapshot of one pull request, including its timeline.
type PR struct {
	ID             int64      `json:"id"`
	Number         int        `json:"number"`
	State          string     `json:"state"`
	Draft          bool       `json:"draft"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	Author         string     `json:"author"`
	HeadRef        string     `json:"head_ref"`
	HeadSHA        string     `json:"head_sha"`
	HeadRefDeleted bool       `json:"head_ref_deleted"`
	BaseRef        string     `json:"base_ref"`
	BaseSHA        string     `json:"base_sha"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at"`
	MergedAt       *time.Time `json:"merged_at"`
	Merged         bool       `json:"merged"`
	MergedBy       string     `json:"merged_by,omitempty"`
	MergeCommitSHA string     `json:"merge_commit_sha,omitempty"`
	Timeline       []Entry    `json:"timeline"`
}

// Entry is one timeline entry of a PR. NodeID is the stable unique key for
// every kind; ID is zero for a committed entry, which the real API keys by SHA.
type Entry struct {
	Kind   string    `json:"kind"`
	ID     int64     `json:"id,omitempty"`
	NodeID string    `json:"node_id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	// SHA is the commit of a committed entry, the reviewed commit of a
	// reviewed entry, and the merge commit of a merged entry.
	SHA string `json:"sha,omitempty"`
	// Parents are the parent commits of a committed entry.
	Parents []string `json:"parents,omitempty"`
	// Message is the commit message of a committed entry.
	Message string `json:"message,omitempty"`
	// Body is the text of a commented or reviewed entry.
	Body string `json:"body,omitempty"`
	// ReviewState is the state of a reviewed entry.
	ReviewState string `json:"review_state,omitempty"`
}

type repoState struct {
	Repo
	nextNumber int
	prs        map[int]*PR
}

func repoKey(owner, name string) string {
	return strings.ToLower(owner) + "/" + strings.ToLower(name)
}

func (p *PR) snapshot() PR {
	out := *p
	if p.ClosedAt != nil {
		t := *p.ClosedAt
		out.ClosedAt = &t
	}
	if p.MergedAt != nil {
		t := *p.MergedAt
		out.MergedAt = &t
	}
	out.Timeline = make([]Entry, len(p.Timeline))
	for i := range p.Timeline {
		out.Timeline[i] = p.Timeline[i]
		out.Timeline[i].Parents = append([]string(nil), p.Timeline[i].Parents...)
	}
	return out
}

func (p *PR) count(kind string) int {
	n := 0
	for i := range p.Timeline {
		if p.Timeline[i].Kind == kind {
			n++
		}
	}
	return n
}

// clock is the settable time source. In fixed mode it only moves when told to,
// or by step after each stamp; in real mode it follows the wall clock.
type clock struct {
	real bool
	now  time.Time
	step time.Duration
}

func (c *clock) read() time.Time {
	if c.real {
		return time.Now().UTC().Truncate(time.Second)
	}
	return c.now
}

// stamp returns the time a verb happens at and then moves a fixed clock on by
// one step, so consecutive verbs get distinct, ordered timestamps.
func (c *clock) stamp() time.Time {
	t := c.read()
	if !c.real {
		c.now = c.now.Add(c.step)
	}
	return t
}

// nextID hands out ids unique across every kind of object.
func (s *Server) nextID() int64 {
	s.idSeq++
	return s.idSeq
}

// newSHA derives a deterministic 40-hex commit id.
func (s *Server) newSHA(parts ...any) string {
	sum := sha1.Sum(fmt.Append(nil, append(parts, s.nextID())...))
	return hex.EncodeToString(sum[:])
}

func (s *Server) user(login string) *User {
	if u, ok := s.users[login]; ok {
		return u
	}
	u := &User{Login: login, ID: s.nextID(), Type: "User"}
	if strings.HasSuffix(login, "[bot]") {
		u.Type = "Bot"
	}
	s.users[login] = u
	return u
}
