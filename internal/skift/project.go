package skift

import (
	"context"
	"errors"
	"fmt"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
)

// The project verbs the worker's reconciliation sweep uses (docs/sandbox.md
// §"External state"): what the configured skift holds, and how a scratch
// project the acceptance suite left behind is taken out of it. They are on
// the same client as everything else, against the same socket, because the
// sweep must reach exactly the skift the worker was configured for and no
// other (mill#49).

// GetProject reads this client's project in full: the slug a bare reference
// resolves in, and the repository it delivers to.
func (c *Client) GetProject(ctx context.Context) (*skiftv1.Project, error) {
	res, err := c.graph.GetProject(ctx, &skiftv1.GetProjectRequest{Project: c.project})
	if err != nil {
		return nil, wrap("skift: get project "+c.project, err)
	}
	return res.GetProject(), nil
}

// ProjectNamed reads one project by slug, whichever project this client
// resolves bare references in. The stranded-run sweep reads it: a run's
// node reference is stored qualified, and the repository its branch is
// closed on is that project's, not the worker's (docs/ledger.md §Sweep).
func (c *Client) ProjectNamed(ctx context.Context, slug string) (*skiftv1.Project, error) {
	res, err := c.graph.GetProject(ctx, &skiftv1.GetProjectRequest{Project: slug})
	if err != nil {
		return nil, wrap("skift: get project "+slug, err)
	}
	return res.GetProject(), nil
}

// ListProjects is every active project the principal can see, across every
// page. Archived projects are not listed: they are already swept.
func (c *Client) ListProjects(ctx context.Context) ([]*skiftv1.Project, error) {
	var projects []*skiftv1.Project
	var token string
	for {
		res, err := c.graph.ListProjects(ctx, &skiftv1.ListProjectsRequest{PageToken: token})
		if err != nil {
			return nil, fmt.Errorf("skift: list projects: %w", err)
		}
		projects = append(projects, res.GetProjects()...)
		token = res.GetNextPageToken()
		if token == "" {
			return projects, nil
		}
	}
}

// ArchiveProject makes a project read-only, under a request id that begins
// `mill-` like every other write mill makes.
func (c *Client) ArchiveProject(ctx context.Context, slug string) (*skiftv1.Project, error) {
	res, err := c.graph.ArchiveProject(ctx, &skiftv1.ArchiveProjectRequest{
		RequestId: nonce("archive-" + slug),
		Project:   slug,
	})
	if err != nil {
		return nil, fmt.Errorf("skift: archive project %s: %w", slug, err)
	}
	return res.GetProject(), nil
}

// ErrNoProjectDelete is what DeleteProject answers while skift offers no
// such verb: the skift.v1 contract has ArchiveProject and nothing that
// removes a project. The sweep archives instead and says so. When skift's
// project-delete lands, the pinned contract gains the RPC and this becomes
// a call; nothing above it changes.
var ErrNoProjectDelete = fmt.Errorf("%w: skift offers no project delete; archive is the most a sweep can do", errors.ErrUnsupported)

// DeleteProject removes a project when the service offers a delete. It
// does not today: the answer is [ErrNoProjectDelete], which a caller tests
// with errors.Is(err, errors.ErrUnsupported) before falling back to
// [Client.ArchiveProject].
func (c *Client) DeleteProject(context.Context, string) error {
	return ErrNoProjectDelete
}
