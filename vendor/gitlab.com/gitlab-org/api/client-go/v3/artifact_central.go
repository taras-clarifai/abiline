package gitlab

import (
	"errors"
	"slices"
	"strconv"
	"time"
)

type (
	// ArtifactCentralServiceInterface defines all the API methods for the
	// ArtifactCentralService.
	//
	// GitLab API docs:
	// https://docs.gitlab.com/api/graphql/reference/objects/#artifactcentral
	//
	// Experimental: Artifact Central's GraphQL API is an experiment and may
	// introduce breaking changes even between minor versions.
	ArtifactCentralServiceInterface interface {
		// GetArtifactCentral gets the Artifact Central an organization is
		// activated for.
		//
		// GitLab Enterprise Edition only. GitLab 19.7 or later.
		//
		// GitLab API docs:
		// https://docs.gitlab.com/api/graphql/reference/objects/#artifactcentral
		//
		// Experimental: Artifact Central's GraphQL API is an experiment and
		// may introduce breaking changes even between minor versions.
		GetArtifactCentral(organizationID int64, options ...RequestOptionFunc) (*ArtifactCentral, *Response, error)
	}

	// ArtifactCentralService handles communication with the Artifact Central
	// related methods of the GitLab GraphQL API.
	//
	// GitLab API docs:
	// https://docs.gitlab.com/api/graphql/reference/objects/#artifactcentral
	//
	// Experimental: Artifact Central's GraphQL API is an experiment and may
	// introduce breaking changes even between minor versions.
	ArtifactCentralService struct {
		client *Client
	}
)

var _ ArtifactCentralServiceInterface = (*ArtifactCentralService)(nil)

// ArtifactCentralOrganizationHeader names the organization an Artifact
// Central request acts on. Artifact Central mutations take the organization
// from this header. GetArtifactCentral and the Artifact Central mutations
// need GitLab 19.7 or later, which answers 404 when the header matches no
// organization.
//
// GitLab API docs:
// https://docs.gitlab.com/api/graphql/reference/mutations/#artifactcentralactivate
const ArtifactCentralOrganizationHeader = "X-GitLab-Organization-ID"

// ErrArtifactCentralNotAvailable is returned when the organization exists
// but has no Artifact Central the token can read: it is not activated, the
// feature is off, or the user holds no Artifact Central role.
var ErrArtifactCentralNotAvailable = errors.New("artifact central is not available for this organization")

// ArtifactCentral represents the Artifact Central an organization is
// activated for.
//
// GitLab API docs:
// https://docs.gitlab.com/api/graphql/reference/objects/#artifactcentral
//
// Experimental: Artifact Central's GraphQL API is an experiment and may
// introduce breaking changes even between minor versions.
type ArtifactCentral struct {
	// CreatedAt is when the registry was provisioned. It is nil when Status
	// is unknown.
	CreatedAt *time.Time `json:"createdAt"`

	// ID is Artifact Central's UUID for the namespace mapped to the
	// organization. It is not a GitLab global ID.
	ID string `json:"id"`

	// Slug is Artifact Central's immutable identifier for the namespace. It
	// is nil when Status is unknown.
	Slug *string `json:"slug"`

	// Status is one of active, suspended, limit_blocked, disabled, blocked,
	// deleted, purged, or unknown. GitLab keeps it a string so new statuses
	// reach the caller.
	Status string `json:"status"`
}

// GetArtifactCentral gets the Artifact Central an organization is activated
// for. It sends ArtifactCentralOrganizationHeader with organizationID.
//
// It returns an error matching ErrNotFound when the organization does not
// exist or the token cannot read it, and ErrArtifactCentralNotAvailable when
// the organization has no Artifact Central the token can read.
//
// GitLab Enterprise Edition only: Community Edition rejects the query with
// a GraphQLResponseError. GitLab 19.7 or later.
//
// GitLab API docs:
// https://docs.gitlab.com/api/graphql/reference/objects/#artifactcentral
//
// Experimental: Artifact Central's GraphQL API is an experiment and may
// introduce breaking changes even between minor versions.
func (s *ArtifactCentralService) GetArtifactCentral(organizationID int64, options ...RequestOptionFunc) (*ArtifactCentral, *Response, error) {
	organizationGID := gidGQL{Type: "Organizations::Organization", Int64: organizationID}

	query := GraphQLQuery{
		Query: `
			query GetArtifactCentral($id: OrganizationsOrganizationID!) {
				organization(id: $id) {
					id
					artifactCentral {
						createdAt
						id
						slug
						status
					}
				}
			}
		`,
		Variables: map[string]any{
			"id": organizationGID.String(),
		},
	}

	var result struct {
		Data *struct {
			Organization *struct {
				ID              gidGQL           `json:"id"`
				ArtifactCentral *ArtifactCentral `json:"artifactCentral"`
			} `json:"organization"`
		} `json:"data"`
		GenericGraphQLErrors
	}

	// Set the header last, so it always names the organization queried.
	options = append(slices.Clip(options), WithHeader(
		ArtifactCentralOrganizationHeader,
		strconv.FormatInt(organizationID, 10),
	))

	resp, err := s.client.GraphQL.Do(query, &result, options...)
	if err != nil {
		return nil, resp, err
	}
	if len(result.Errors) != 0 {
		gqlErr := &GraphQLResponseError{
			Err:    errors.New("query.organization.artifactCentral failed"),
			Errors: result.GenericGraphQLErrors,
		}
		// GitLab refuses an organization the token cannot read with a null
		// organization and an error, not a null alone.
		if result.Data != nil && result.Data.Organization == nil {
			return nil, resp, &notFoundGraphQLResponseError{err: gqlErr}
		}
		return nil, resp, gqlErr
	}
	if result.Data == nil || result.Data.Organization == nil ||
		result.Data.Organization.ID != organizationGID {
		return nil, resp, ErrNotFound
	}

	organization := result.Data.Organization
	if organization.ArtifactCentral == nil {
		return nil, resp, ErrArtifactCentralNotAvailable
	}

	return organization.ArtifactCentral, resp, nil
}
