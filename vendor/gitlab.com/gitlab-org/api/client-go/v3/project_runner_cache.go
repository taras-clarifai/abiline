package gitlab

import (
	"errors"
	"fmt"
)

// ClearRunnerCache clears the CI/CD runner cache for a project.
//
// GitLab API docs: https://docs.gitlab.com/api/graphql/reference/mutations/#runnercacheclear
func (s *ProjectsService) ClearRunnerCache(pid int64, options ...RequestOptionFunc) (*Response, error) {
	projectGID := gidGQL{Type: "Project", Int64: pid}
	mutation := GraphQLQuery{
		Query: `
			mutation ClearRunnerCache($input: RunnerCacheClearInput!) {
				runnerCacheClear(input: $input) {
					errors
				}
			}
		`,
		Variables: map[string]any{
			"input": map[string]any{"projectId": projectGID.String()},
		},
	}

	var result struct {
		Data struct {
			RunnerCacheClear *struct {
				Errors []string `json:"errors"`
			} `json:"runnerCacheClear"`
		} `json:"data"`
		GenericGraphQLErrors
	}

	resp, err := s.client.GraphQL.Do(mutation, &result, options...)
	if err != nil {
		return resp, err
	}
	if err := graphQLErrors(result.GenericGraphQLErrors); err != nil {
		return resp, err
	}
	if result.Data.RunnerCacheClear == nil {
		return resp, errors.New("runnerCacheClear response did not include the mutation result")
	}
	if len(result.Data.RunnerCacheClear.Errors) > 0 {
		return resp, fmt.Errorf("runnerCacheClear mutation errors: %v", result.Data.RunnerCacheClear.Errors)
	}
	return resp, nil
}
