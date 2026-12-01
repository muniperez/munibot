package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
)

// issueState is the content, edit metadata and label snapshot read from
// GraphQL. REST has no body last-edit time.
type issueState struct {
	RepositoryID int64
	IssueID      int64
	Title        string
	Body         string
	State        string
	UpdatedAt    time.Time
	LastEditedAt *time.Time
	Labels       []string
}

func (s issueState) equal(o issueState) bool {
	if s.RepositoryID != o.RepositoryID || s.IssueID != o.IssueID || s.Title != o.Title || s.Body != o.Body || s.State != o.State || !s.UpdatedAt.Equal(o.UpdatedAt) {
		return false
	}
	if (s.LastEditedAt == nil) != (o.LastEditedAt == nil) || (s.LastEditedAt != nil && !s.LastEditedAt.Equal(*o.LastEditedAt)) {
		return false
	}
	return slices.Equal(s.Labels, o.Labels)
}

const issueQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){databaseId issue(number:$number){databaseId title body state updatedAt lastEditedAt labels(first:100){nodes{name}}}}}`

// graphqlURL derives the GraphQL endpoint from the REST base URL.
func graphqlURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if p := strings.TrimSuffix(u.Path, "/"); strings.HasSuffix(p, "/api/v3") {
		u.Path = strings.TrimSuffix(p, "/v3") + "/graphql"
	} else {
		u.Path = p + "/graphql"
	}
	return u.String(), nil
}

func (p *Poller) readIssueState(ctx context.Context, owner, name string, number int) (issueState, error) {
	endpoint, err := graphqlURL(p.o.GitHub.BaseURL())
	if err != nil {
		return issueState{}, err
	}
	payload := map[string]any{
		"query":     issueQuery,
		"variables": map[string]any{"owner": owner, "name": name, "number": number},
	}
	req, err := p.o.GitHub.NewRequest(ctx, "POST", endpoint, payload)
	if err != nil {
		return issueState{}, err
	}

	var out struct {
		Data struct {
			Repository *struct {
				DatabaseID int64 `json:"databaseId"`
				Issue      *struct {
					DatabaseID int64     `json:"databaseId"`
					Title      string    `json:"title"`
					Body       string    `json:"body"`
					State      string    `json:"state"`
					UpdatedAt  time.Time `json:"updatedAt"`
					// Raw so an absent field (no evidence) differs from an
					// explicit null (authoritative: never edited).
					LastEditedAt json.RawMessage `json:"lastEditedAt"`
					Labels       struct {
						Nodes []struct {
							Name string `json:"name"`
						} `json:"nodes"`
					} `json:"labels"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := p.o.GitHub.Do(req, &out); err != nil {
		return issueState{}, fmt.Errorf("graphql issue read: %w", err)
	}
	if len(out.Errors) > 0 {
		return issueState{}, fmt.Errorf("graphql issue read: %s", out.Errors[0].Message)
	}
	if out.Data.Repository == nil || out.Data.Repository.Issue == nil {
		return issueState{}, errors.New("graphql issue read: issue missing from response")
	}
	i := out.Data.Repository.Issue
	if len(i.LastEditedAt) == 0 {
		return issueState{}, errors.New("graphql issue read: lastEditedAt evidence missing")
	}
	s := issueState{RepositoryID: out.Data.Repository.DatabaseID, IssueID: i.DatabaseID,
		Title: i.Title, Body: i.Body, State: i.State, UpdatedAt: i.UpdatedAt}
	if string(i.LastEditedAt) != "null" {
		var at time.Time
		if err := json.Unmarshal(i.LastEditedAt, &at); err != nil || at.IsZero() {
			return issueState{}, fmt.Errorf("graphql issue read: invalid lastEditedAt: %v", err)
		}
		s.LastEditedAt = &at
	}
	for _, l := range i.Labels.Nodes {
		s.Labels = append(s.Labels, l.Name)
	}
	slices.Sort(s.Labels)
	return s, nil
}

// listTimeline reads every page of an issue's timeline.
func (p *Poller) listTimeline(ctx context.Context, owner, name string, number int) ([]*github.Timeline, error) {
	var all []*github.Timeline
	opts := &github.ListOptions{PerPage: 100}
	for {
		evs, resp, err := p.o.GitHub.Issues.ListIssueTimeline(ctx, owner, name, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list timeline: %w", err)
		}
		all = append(all, evs...)
		if resp.NextPage == 0 {
			return all, nil
		}
		opts.Page = resp.NextPage
	}
}
