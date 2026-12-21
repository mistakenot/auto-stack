package fakegithub

import (
	"fmt"
	"time"
)

// OpenPROptions describes a PR to open. Title and Head are required.
type OpenPROptions struct {
	Title  string `json:"title"`
	Author string `json:"author"` // default: the repo owner
	Head   string `json:"head"`   // head branch
	Base   string `json:"base"`   // default: the repo's default branch
	Draft  bool   `json:"draft"`
	Body   string `json:"body"`
	// Message is the message of the PR's first commit; default: Title.
	Message string `json:"message"`
}

// CommitOptions describes a commit pushed to a PR's head branch.
type CommitOptions struct {
	Message string `json:"message"` // default: "commit"
	Author  string `json:"author"`  // default: the PR author
}

// ReviewOptions describes a review. State is one of the Review* constants.
type ReviewOptions struct {
	Author string `json:"author"` // required
	State  string `json:"state"`
	Body   string `json:"body"`
}

// CommentOptions describes an issue comment on a PR.
type CommentOptions struct {
	Author string `json:"author"` // required
	Body   string `json:"body"`
}

// CreateRepo creates owner/name with default branch "main".
func (s *Server) CreateRepo(owner, name string) (Repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner == "" || name == "" {
		return Repo{}, fmt.Errorf("%w: a repo needs an owner and a name", ErrInvalid)
	}
	key := repoKey(owner, name)
	if _, ok := s.repos[key]; ok {
		return Repo{}, fmt.Errorf("%w: repo %s/%s already exists; reset the fake or pick another name", ErrConflict, owner, name)
	}
	s.user(owner)
	r := &repoState{
		Repo:       Repo{ID: s.nextID(), Owner: owner, Name: name, DefaultBranch: "main", CreatedAt: s.clock.stamp()},
		nextNumber: 1,
		prs:        map[int]*PR{},
	}
	s.repos[key] = r
	return r.Repo, nil
}

// OpenPR opens a PR with one commit on its head branch.
func (s *Server) OpenPR(owner, repo string, o OpenPROptions) (PR, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.repo(owner, repo)
	if err != nil {
		return PR{}, err
	}
	if o.Title == "" || o.Head == "" {
		return PR{}, fmt.Errorf("%w: a PR needs a title and a head branch", ErrInvalid)
	}
	if o.Author == "" {
		o.Author = r.Owner
	}
	if o.Base == "" {
		o.Base = r.DefaultBranch
	}
	if o.Message == "" {
		o.Message = o.Title
	}
	for _, other := range r.prs {
		if other.State == StateOpen && other.HeadRef == o.Head && other.BaseRef == o.Base {
			return PR{}, fmt.Errorf("%w: PR #%d is already open for %s into %s", ErrConflict, other.Number, o.Head, o.Base)
		}
	}
	now := s.clock.stamp()
	s.user(o.Author)
	p := &PR{
		ID:        s.nextID(),
		Number:    r.nextNumber,
		State:     StateOpen,
		Draft:     o.Draft,
		Title:     o.Title,
		Body:      o.Body,
		Author:    o.Author,
		HeadRef:   o.Head,
		BaseRef:   o.Base,
		BaseSHA:   s.newSHA("base", owner, repo, o.Base),
		CreatedAt: now,
		UpdatedAt: now,
	}
	r.nextNumber++
	r.prs[p.Number] = p
	s.commit(p, o.Author, o.Message, p.BaseSHA, now)
	return p.snapshot(), nil
}

// PushCommit pushes one commit to the PR's head branch. Like GitHub, a closed
// PR does not follow its branch, so this is a conflict unless the PR is open.
func (s *Server) PushCommit(owner, repo string, number int, o CommitOptions) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		if p.State != StateOpen {
			return fmt.Errorf("%w: PR #%d is %s; reopen it before pushing", ErrConflict, number, p.State)
		}
		if o.Author == "" {
			o.Author = p.Author
		}
		if o.Message == "" {
			o.Message = "commit"
		}
		s.commit(p, o.Author, o.Message, p.HeadSHA, now)
		return nil
	})
}

// Review leaves a review on the PR's current head commit.
func (s *Server) Review(owner, repo string, number int, o ReviewOptions) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		switch o.State {
		case ReviewApproved, ReviewChangesRequested, ReviewCommented:
		default:
			return fmt.Errorf("%w: review state %q; use approved, changes_requested or commented", ErrInvalid, o.State)
		}
		if o.Author == "" {
			return fmt.Errorf("%w: a review needs an author", ErrInvalid)
		}
		s.append(p, Entry{Kind: KindReviewed, Actor: o.Author, SHA: p.HeadSHA, Body: o.Body, ReviewState: o.State}, "PRR", now)
		return nil
	})
}

// Comment leaves an issue comment on the PR.
func (s *Server) Comment(owner, repo string, number int, o CommentOptions) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		if o.Author == "" {
			return fmt.Errorf("%w: a comment needs an author", ErrInvalid)
		}
		s.append(p, Entry{Kind: KindCommented, Actor: o.Author, Body: o.Body}, "IC", now)
		return nil
	})
}

// Merge merges an open, non-draft PR: a merged entry, then a closed one.
func (s *Server) Merge(owner, repo string, number int, actor string) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		if p.State != StateOpen {
			return fmt.Errorf("%w: PR #%d is %s; only an open PR can be merged", ErrConflict, number, p.State)
		}
		if p.Draft {
			return fmt.Errorf("%w: PR #%d is a draft; open it without draft to merge it", ErrConflict, number)
		}
		actor = s.actor(p, actor)
		p.State = StateClosed
		p.Merged = true
		p.MergedBy = actor
		p.MergeCommitSHA = s.newSHA("merge", owner, repo, number)
		p.MergedAt = &now
		p.ClosedAt = &now
		s.append(p, Entry{Kind: KindMerged, Actor: actor, SHA: p.MergeCommitSHA}, "ME", now)
		s.append(p, Entry{Kind: KindClosed, Actor: actor}, "CE", now)
		return nil
	})
}

// Close closes an open PR without merging it.
func (s *Server) Close(owner, repo string, number int, actor string) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		if p.State != StateOpen {
			return fmt.Errorf("%w: PR #%d is already closed", ErrConflict, number)
		}
		s.close(p, s.actor(p, actor), now)
		return nil
	})
}

// Reopen reopens a closed PR. Like GitHub, a merged PR or one whose head
// branch is gone cannot be reopened.
func (s *Server) Reopen(owner, repo string, number int, actor string) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		switch {
		case p.State == StateOpen:
			return fmt.Errorf("%w: PR #%d is already open", ErrConflict, number)
		case p.Merged:
			return fmt.Errorf("%w: PR #%d is merged; open a new PR instead", ErrConflict, number)
		case p.HeadRefDeleted:
			return fmt.Errorf("%w: the head branch of PR #%d is deleted; open a new PR instead", ErrConflict, number)
		}
		p.State = StateOpen
		p.ClosedAt = nil
		s.append(p, Entry{Kind: KindReopened, Actor: s.actor(p, actor)}, "RE", now)
		return nil
	})
}

// DeleteHeadBranch deletes the PR's head branch. Like GitHub, deleting the
// branch of an open PR closes the PR first.
func (s *Server) DeleteHeadBranch(owner, repo string, number int, actor string) (PR, error) {
	return s.change(owner, repo, number, func(p *PR, now time.Time) error {
		if p.HeadRefDeleted {
			return fmt.Errorf("%w: the head branch of PR #%d is already deleted", ErrConflict, number)
		}
		actor = s.actor(p, actor)
		if p.State == StateOpen {
			s.close(p, actor, now)
		}
		p.HeadRefDeleted = true
		s.append(p, Entry{Kind: KindHeadRefDeleted, Actor: actor}, "HRDE", now)
		return nil
	})
}

// GetPR returns a snapshot of one PR.
func (s *Server) GetPR(owner, repo string, number int) (PR, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.pr(owner, repo, number)
	if err != nil {
		return PR{}, err
	}
	return p.snapshot(), nil
}

// change is the shape of every verb on an existing PR: find it, stamp the
// time, apply fn, and move updated_at, which every PR activity does on GitHub.
// A new verb is one call to change; see the README.
func (s *Server) change(owner, repo string, number int, fn func(p *PR, now time.Time) error) (PR, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.pr(owner, repo, number)
	if err != nil {
		return PR{}, err
	}
	// Read first and stamp only on success, so a rejected verb leaves the
	// clock alone as well as the PR.
	now := s.clock.read()
	if err := fn(p, now); err != nil {
		return PR{}, err
	}
	s.clock.stamp()
	p.UpdatedAt = now
	return p.snapshot(), nil
}

func (s *Server) repo(owner, name string) (*repoState, error) {
	r, ok := s.repos[repoKey(owner, name)]
	if !ok {
		return nil, fmt.Errorf("%w: repo %s/%s; create it first (CreateRepo, or POST %s/repos)", ErrNotFound, owner, name, ControlPrefix)
	}
	return r, nil
}

func (s *Server) pr(owner, repo string, number int) (*PR, error) {
	r, err := s.repo(owner, repo)
	if err != nil {
		return nil, err
	}
	p, ok := r.prs[number]
	if !ok {
		return nil, fmt.Errorf("%w: PR #%d in %s/%s; open it first (OpenPR, or POST %s/repos/%s/%s/pulls)", ErrNotFound, number, owner, repo, ControlPrefix, owner, repo)
	}
	return p, nil
}

func (s *Server) actor(p *PR, login string) string {
	if login == "" {
		login = p.Author
	}
	s.user(login)
	return login
}

// append adds a non-commit timeline entry with a fresh id.
func (s *Server) append(p *PR, e Entry, nodePrefix string, now time.Time) {
	s.user(e.Actor)
	e.ID = s.nextID()
	e.NodeID = fmt.Sprintf("FAKE_%s_%d", nodePrefix, e.ID)
	e.At = now
	p.Timeline = append(p.Timeline, e)
}

// commit adds a committed entry and moves the head. Like the real API the
// entry has no numeric id; its SHA and node id identify it.
func (s *Server) commit(p *PR, author, message, parent string, now time.Time) {
	s.user(author)
	sha := s.newSHA("commit", p.ID, len(p.Timeline), message)
	p.HeadSHA = sha
	p.Timeline = append(p.Timeline, Entry{
		Kind:    KindCommitted,
		NodeID:  "FAKE_C_" + sha,
		At:      now,
		Actor:   author,
		SHA:     sha,
		Parents: []string{parent},
		Message: message,
	})
}

func (s *Server) close(p *PR, actor string, now time.Time) {
	p.State = StateClosed
	p.ClosedAt = &now
	s.append(p, Entry{Kind: KindClosed, Actor: actor}, "CE", now)
}
