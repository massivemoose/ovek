package brainapi

import (
	"errors"
	"regexp"
	"sort"
	"strings"
)

type ProjectTokenSummary struct {
	ID          string   `json:"id"`
	ProjectName string   `json:"projectName"`
	Label       string   `json:"label"`
	Scopes      []string `json:"scopes"`
	CreatedAt   string   `json:"createdAt"`
	LastUsedAt  string   `json:"lastUsedAt,omitempty"`
	RevokedAt   string   `json:"revokedAt,omitempty"`
}

type CreateProjectTokenRequest struct {
	Label  string   `json:"label"`
	Scopes []string `json:"scopes"`
}

type CreateProjectTokenResponse struct {
	ProjectTokenSummary
	Token string `json:"token"`
}

var workflowRunScope = regexp.MustCompile(`^workflow:run:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func NormalizeProjectTokenScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 || len(scopes) > 64 {
		return nil, errors.New("provide 1 to 64 explicit workflow scopes")
	}
	set := make(map[string]bool)
	for _, scope := range scopes {
		if scope != "workflow:read" && !workflowRunScope.MatchString(scope) {
			return nil, errors.New("scope must be workflow:read or workflow:run:<workflow-name>; wildcards are not supported")
		}
		set[scope] = true
	}
	result := make([]string, 0, len(set))
	for scope := range set {
		result = append(result, scope)
	}
	sort.Strings(result)
	return result, nil
}

func ProjectTokensPath(project string) string {
	return "/v1/projects/" + strings.TrimSpace(project) + "/tokens"
}
func ProjectTokenPath(project, id string) string {
	return ProjectTokensPath(project) + "/" + strings.TrimSpace(id)
}
