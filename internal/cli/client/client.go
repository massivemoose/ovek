package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

const (
	defaultRequestTimeout   = 30 * time.Second
	defaultOperationTimeout = 10 * time.Minute
	maxJSONResponseBytes    = 4 << 20
	maxTextResponseBytes    = 16 << 20
	maxErrorResponseBytes   = 64 << 10
)

var ErrNotConfigured = errors.New("client is not configured")

type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (err *APIError) Error() string {
	if err == nil {
		return "<nil>"
	}
	if err.Code != "" && err.Message != "" {
		return fmt.Sprintf("%s: %s", err.Code, err.Message)
	}
	if err.Message != "" {
		return err.Message
	}
	if err.Code != "" {
		return err.Code
	}
	return fmt.Sprintf("unexpected API status %d", err.StatusCode)
}

type Client struct {
	baseURL         *url.URL
	apiKey          string
	reauthToken     string
	httpClient      *http.Client
	operationClient *http.Client
	streamClient    *http.Client
}

type Option func(*Client)

func WithHTTPClient(httpClient *http.Client) Option {
	return func(client *Client) {
		client.httpClient = httpClient
		client.operationClient = httpClient
	}
}

func WithStreamClient(httpClient *http.Client) Option {
	return func(client *Client) {
		client.streamClient = httpClient
	}
}

func New(baseURL string, apiKey string, options ...Option) (*Client, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil, ErrNotConfigured
	}

	parsedURL, err := url.Parse(baseURL)
	if err != nil || !parsedURL.IsAbs() || parsedURL.Hostname() == "" || parsedURL.User != nil || (strings.ToLower(parsedURL.Scheme) != "http" && strings.ToLower(parsedURL.Scheme) != "https") || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return nil, errors.New("Brain host must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	parsedURL.Scheme = strings.ToLower(parsedURL.Scheme)

	client := &Client{
		baseURL:         parsedURL,
		apiKey:          strings.TrimSpace(apiKey),
		httpClient:      &http.Client{Timeout: defaultRequestTimeout},
		operationClient: &http.Client{Timeout: defaultOperationTimeout},
		streamClient:    &http.Client{Timeout: 0},
	}
	for _, option := range options {
		if option != nil {
			option(client)
		}
	}

	client.httpClient = restrictRedirects(client.httpClient)
	if client.httpClient.Timeout <= 0 {
		client.httpClient.Timeout = defaultRequestTimeout
	}
	client.operationClient = restrictRedirects(client.operationClient)
	if client.operationClient.Timeout <= 0 {
		client.operationClient.Timeout = defaultOperationTimeout
	}
	client.streamClient = restrictRedirects(client.streamClient)

	return client, nil
}

func (client *Client) Ping(ctx context.Context) error {
	request, err := client.newRequest(ctx, http.MethodGet, "/v1/ping", nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return err
	}

	body, err := readResponseBytes(response.Body, maxJSONResponseBytes)
	if err != nil {
		return fmt.Errorf("read ping response: %w", err)
	}
	if strings.TrimSpace(string(body)) != "pong" {
		return fmt.Errorf("unexpected ping response %q", strings.TrimSpace(string(body)))
	}

	return nil
}

func (client *Client) Bootstrap(ctx context.Context, requestBody brainapi.BootstrapAuthRequest) (brainapi.BootstrapAuthResponse, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.BootstrapAuthResponse{}, fmt.Errorf("marshal bootstrap request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, "/v1/auth/bootstrap", bytes.NewReader(payload))
	if err != nil {
		return brainapi.BootstrapAuthResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.BootstrapAuthResponse{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.BootstrapAuthResponse{}, err
	}

	var bootstrapResponse brainapi.BootstrapAuthResponse
	if err := decodeJSONResponse(response.Body, &bootstrapResponse); err != nil {
		return brainapi.BootstrapAuthResponse{}, fmt.Errorf("decode bootstrap response: %w", err)
	}

	return bootstrapResponse, nil
}

func (client *Client) Reauth(ctx context.Context, password string) (brainapi.ReauthResponse, error) {
	payload, err := json.Marshal(brainapi.ReauthRequest{Password: password})
	if err != nil {
		return brainapi.ReauthResponse{}, fmt.Errorf("marshal reauth request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, "/v1/auth/reauth", bytes.NewReader(payload))
	if err != nil {
		return brainapi.ReauthResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.ReauthResponse{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.ReauthResponse{}, err
	}

	var reauthResponse brainapi.ReauthResponse
	if err := decodeJSONResponse(response.Body, &reauthResponse); err != nil {
		return brainapi.ReauthResponse{}, fmt.Errorf("decode reauth response: %w", err)
	}

	return reauthResponse, nil
}

func (client *Client) ListAPIKeys(ctx context.Context) ([]brainapi.APIKeySummary, error) {
	responseBody, err := client.getJSON(ctx, "/v1/auth/api-keys")
	if err != nil {
		return nil, err
	}

	var keys []brainapi.APIKeySummary
	if err := json.Unmarshal(responseBody, &keys); err != nil {
		return nil, fmt.Errorf("decode API keys response: %w", err)
	}

	return keys, nil
}

func (client *Client) CreateAPIKey(ctx context.Context, requestBody brainapi.CreateAPIKeyRequest) (brainapi.CreateAPIKeyResponse, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.CreateAPIKeyResponse{}, fmt.Errorf("marshal API key request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, "/v1/auth/api-keys", bytes.NewReader(payload))
	if err != nil {
		return brainapi.CreateAPIKeyResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.CreateAPIKeyResponse{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.CreateAPIKeyResponse{}, err
	}

	var apiKeyResponse brainapi.CreateAPIKeyResponse
	if err := decodeJSONResponse(response.Body, &apiKeyResponse); err != nil {
		return brainapi.CreateAPIKeyResponse{}, fmt.Errorf("decode API key response: %w", err)
	}

	return apiKeyResponse, nil
}

func (client *Client) RevokeAPIKey(ctx context.Context, keyID string) error {
	request, err := client.newRequest(ctx, http.MethodDelete, "/v1/auth/api-keys/"+url.PathEscape(strings.TrimSpace(keyID)), nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) ChangePassword(ctx context.Context, requestBody brainapi.ChangePasswordRequest) error {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("marshal password change request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, "/v1/auth/password", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) ListRegistryCredentials(ctx context.Context) ([]brainapi.RegistryCredential, error) {
	responseBody, err := client.getJSON(ctx, "/v1/registry/credentials")
	if err != nil {
		return nil, err
	}

	var credentials []brainapi.RegistryCredential
	if err := json.Unmarshal(responseBody, &credentials); err != nil {
		return nil, fmt.Errorf("decode registry credentials response: %w", err)
	}

	return credentials, nil
}

func (client *Client) UpsertRegistryCredential(ctx context.Context, host string, requestBody brainapi.UpsertRegistryCredentialRequest) (brainapi.RegistryCredential, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.RegistryCredential{}, fmt.Errorf("marshal registry credential request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPut, "/v1/registry/credentials/"+url.PathEscape(strings.TrimSpace(host)), bytes.NewReader(payload))
	if err != nil {
		return brainapi.RegistryCredential{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.RegistryCredential{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.RegistryCredential{}, err
	}

	var credential brainapi.RegistryCredential
	if err := decodeJSONResponse(response.Body, &credential); err != nil {
		return brainapi.RegistryCredential{}, fmt.Errorf("decode registry credential response: %w", err)
	}

	return credential, nil
}

func (client *Client) DeleteRegistryCredential(ctx context.Context, host string) error {
	request, err := client.newRequest(ctx, http.MethodDelete, "/v1/registry/credentials/"+url.PathEscape(strings.TrimSpace(host)), nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) GetProjects(ctx context.Context, limit int) ([]brainapi.ProjectSummary, error) {
	responseBody, err := client.getJSON(ctx, withLimit("/v1/projects", limit))
	if err != nil {
		return nil, err
	}

	var projects []brainapi.ProjectSummary
	if err := json.Unmarshal(responseBody, &projects); err != nil {
		return nil, fmt.Errorf("decode projects response: %w", err)
	}

	return projects, nil
}

func (client *Client) GetProject(ctx context.Context, projectName string) (brainapi.ProjectSummary, error) {
	responseBody, err := client.getJSON(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName)))
	if err != nil {
		return brainapi.ProjectSummary{}, err
	}

	var project brainapi.ProjectSummary
	if err := json.Unmarshal(responseBody, &project); err != nil {
		return brainapi.ProjectSummary{}, fmt.Errorf("decode project response: %w", err)
	}

	return project, nil
}

func (client *Client) GetProjectDeployments(ctx context.Context, projectName string, limit int) ([]brainapi.Deployment, error) {
	responseBody, err := client.getJSON(ctx, withLimit("/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/deployments", limit))
	if err != nil {
		return nil, err
	}

	var deployments []brainapi.Deployment
	if err := json.Unmarshal(responseBody, &deployments); err != nil {
		return nil, fmt.Errorf("decode deployments response: %w", err)
	}

	return deployments, nil
}

func (client *Client) GetProjectJobs(ctx context.Context, projectName string, limit int) ([]brainapi.Job, error) {
	responseBody, err := client.getJSON(ctx, withLimit("/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/jobs", limit))
	if err != nil {
		return nil, err
	}

	var jobs []brainapi.Job
	if err := json.Unmarshal(responseBody, &jobs); err != nil {
		return nil, fmt.Errorf("decode jobs response: %w", err)
	}

	return jobs, nil
}

func (client *Client) GetProjectRuntime(ctx context.Context, projectName string) (brainapi.ProjectRuntime, error) {
	responseBody, err := client.getJSON(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/runtime")
	if err != nil {
		return brainapi.ProjectRuntime{}, err
	}

	var runtime brainapi.ProjectRuntime
	if err := json.Unmarshal(responseBody, &runtime); err != nil {
		return brainapi.ProjectRuntime{}, fmt.Errorf("decode runtime response: %w", err)
	}

	return runtime, nil
}

func (client *Client) StartProjectRuntime(ctx context.Context, projectName string) (brainapi.ProjectRuntime, error) {
	return client.postProjectRuntimeMutation(ctx, projectName, "start")
}

func (client *Client) StopProjectRuntime(ctx context.Context, projectName string) (brainapi.ProjectRuntime, error) {
	return client.postProjectRuntimeMutation(ctx, projectName, "stop")
}

func (client *Client) RestartProjectRuntime(ctx context.Context, projectName string) (brainapi.ProjectRuntime, error) {
	return client.postProjectRuntimeMutation(ctx, projectName, "restart")
}

func (client *Client) RemoveProjectRuntime(ctx context.Context, projectName string, removeDatabase bool, deleteDatabaseData bool) error {
	requestPath := "/v1/projects/" + url.PathEscape(strings.TrimSpace(projectName)) + "/runtime/app"
	query := url.Values{}
	if removeDatabase {
		query.Set("removeDatabase", "true")
	}
	if deleteDatabaseData {
		query.Set("deleteDatabaseData", "true")
	}
	if encodedQuery := query.Encode(); encodedQuery != "" {
		requestPath += "?" + encodedQuery
	}

	request, err := client.newRequest(ctx, http.MethodDelete, requestPath, nil)
	if err != nil {
		return err
	}

	response, err := client.operationClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) postProjectRuntimeMutation(ctx context.Context, projectName string, action string) (brainapi.ProjectRuntime, error) {
	request, err := client.newRequest(
		ctx,
		http.MethodPost,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/runtime/"+url.PathEscape(strings.TrimSpace(action)),
		nil,
	)
	if err != nil {
		return brainapi.ProjectRuntime{}, err
	}

	response, err := client.operationClient.Do(request)
	if err != nil {
		return brainapi.ProjectRuntime{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.ProjectRuntime{}, err
	}

	var runtime brainapi.ProjectRuntime
	if err := decodeJSONResponse(response.Body, &runtime); err != nil {
		return brainapi.ProjectRuntime{}, fmt.Errorf("decode runtime response: %w", err)
	}

	return runtime, nil
}

func (client *Client) GetProjectEnvironment(ctx context.Context, projectName string) ([]brainapi.ProjectEnvironmentEntry, error) {
	responseBody, err := client.getJSON(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/env")
	if err != nil {
		return nil, err
	}

	var entries []brainapi.ProjectEnvironmentEntry
	if err := json.Unmarshal(responseBody, &entries); err != nil {
		return nil, fmt.Errorf("decode environment response: %w", err)
	}

	return entries, nil
}

func (client *Client) SetProjectEnvironment(ctx context.Context, projectName string, name string, requestBody brainapi.SetProjectEnvironmentRequest) (brainapi.ProjectEnvironmentMutation, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.ProjectEnvironmentMutation{}, fmt.Errorf("marshal environment request: %w", err)
	}

	request, err := client.newRequest(
		ctx,
		http.MethodPut,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/env/"+url.PathEscape(strings.TrimSpace(name)),
		bytes.NewReader(payload),
	)
	if err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}

	var mutation brainapi.ProjectEnvironmentMutation
	if err := decodeJSONResponse(response.Body, &mutation); err != nil {
		return brainapi.ProjectEnvironmentMutation{}, fmt.Errorf("decode environment mutation response: %w", err)
	}

	return mutation, nil
}

func (client *Client) DeleteProjectEnvironment(ctx context.Context, projectName string, name string) (brainapi.ProjectEnvironmentMutation, error) {
	request, err := client.newRequest(
		ctx,
		http.MethodDelete,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/env/"+url.PathEscape(strings.TrimSpace(name)),
		nil,
	)
	if err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.ProjectEnvironmentMutation{}, err
	}

	var mutation brainapi.ProjectEnvironmentMutation
	if err := decodeJSONResponse(response.Body, &mutation); err != nil {
		return brainapi.ProjectEnvironmentMutation{}, fmt.Errorf("decode environment mutation response: %w", err)
	}

	return mutation, nil
}

func (client *Client) GetProjectPocketBase(ctx context.Context, projectName string) (brainapi.ProjectPocketBaseStatus, error) {
	responseBody, err := client.getJSON(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/pocketbase")
	if err != nil {
		return brainapi.ProjectPocketBaseStatus{}, err
	}

	var status brainapi.ProjectPocketBaseStatus
	if err := json.Unmarshal(responseBody, &status); err != nil {
		return brainapi.ProjectPocketBaseStatus{}, fmt.Errorf("decode PocketBase status response: %w", err)
	}

	return status, nil
}

func (client *Client) InitProjectPocketBase(ctx context.Context, projectName string, requestBody brainapi.InitProjectPocketBaseRequest) (brainapi.ProjectPocketBaseStatus, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.ProjectPocketBaseStatus{}, fmt.Errorf("marshal PocketBase init request: %w", err)
	}

	request, err := client.newRequest(
		ctx,
		http.MethodPost,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/pocketbase/init",
		bytes.NewReader(payload),
	)
	if err != nil {
		return brainapi.ProjectPocketBaseStatus{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.operationClient.Do(request)
	if err != nil {
		return brainapi.ProjectPocketBaseStatus{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.ProjectPocketBaseStatus{}, err
	}

	var status brainapi.ProjectPocketBaseStatus
	if err := decodeJSONResponse(response.Body, &status); err != nil {
		return brainapi.ProjectPocketBaseStatus{}, fmt.Errorf("decode PocketBase init response: %w", err)
	}

	return status, nil
}

func (client *Client) ProxyProjectPocketBase(ctx context.Context, projectName string, source *http.Request) (*http.Response, error) {
	target := "/"
	if source != nil && source.URL != nil {
		target = source.URL.RequestURI()
	}
	requestPath := "/v1/projects/" + url.PathEscape(strings.TrimSpace(projectName)) + "/pocketbase/proxy?target=" + url.QueryEscape(target)

	var body io.Reader
	if source != nil {
		body = source.Body
	}
	method := http.MethodGet
	if source != nil && source.Method != "" {
		method = source.Method
	}
	request, err := client.newRequest(ctx, method, requestPath, body)
	if err != nil {
		return nil, err
	}
	if source != nil {
		copyProxyHeaders(request.Header, source.Header)
	}

	// Let the browser follow PocketBase redirects through the local tunnel.
	proxyClient := *client.streamClient
	proxyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return proxyClient.Do(request)
}

func (client *Client) CreateDeployment(ctx context.Context, projectName string, requestBody brainapi.CreateDeploymentRequest) (brainapi.Job, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.Job{}, fmt.Errorf("marshal deployment request: %w", err)
	}

	request, err := client.newRequest(
		ctx,
		http.MethodPost,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/deployments",
		bytes.NewReader(payload),
	)
	if err != nil {
		return brainapi.Job{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.Job{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.Job{}, err
	}

	var job brainapi.Job
	if err := decodeJSONResponse(response.Body, &job); err != nil {
		return brainapi.Job{}, fmt.Errorf("decode deployment response: %w", err)
	}

	return job, nil
}

func (client *Client) CreateRun(ctx context.Context, projectName string, requestBody brainapi.CreateRunRequest) (brainapi.Job, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.Job{}, fmt.Errorf("marshal run request: %w", err)
	}

	request, err := client.newRequest(
		ctx,
		http.MethodPost,
		"/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/runs",
		bytes.NewReader(payload),
	)
	if err != nil {
		return brainapi.Job{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.Job{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.Job{}, err
	}

	var job brainapi.Job
	if err := decodeJSONResponse(response.Body, &job); err != nil {
		return brainapi.Job{}, fmt.Errorf("decode run response: %w", err)
	}

	return job, nil
}

func (client *Client) ListWorkflows(ctx context.Context, projectName string) ([]brainapi.Workflow, error) {
	responseBody, err := client.getJSON(ctx, brainapi.ProjectWorkflowsPath(strings.TrimSpace(projectName)))
	if err != nil {
		return nil, err
	}

	var workflows []brainapi.Workflow
	if err := json.Unmarshal(responseBody, &workflows); err != nil {
		return nil, fmt.Errorf("decode workflows response: %w", err)
	}

	return workflows, nil
}

func (client *Client) UpsertWorkflow(ctx context.Context, projectName string, workflowName string, requestBody brainapi.UpsertWorkflowRequest) (brainapi.Workflow, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.Workflow{}, fmt.Errorf("marshal workflow request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPut, brainapi.ProjectWorkflowPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName)), bytes.NewReader(payload))
	if err != nil {
		return brainapi.Workflow{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.operationClient.Do(request)
	if err != nil {
		return brainapi.Workflow{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.Workflow{}, err
	}

	var workflow brainapi.Workflow
	if err := decodeJSONResponse(response.Body, &workflow); err != nil {
		return brainapi.Workflow{}, fmt.Errorf("decode workflow response: %w", err)
	}

	return workflow, nil
}

func (client *Client) DeleteWorkflow(ctx context.Context, projectName string, workflowName string) error {
	request, err := client.newRequest(ctx, http.MethodDelete, brainapi.ProjectWorkflowPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName)), nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) CreateWorkflowTriggerToken(ctx context.Context, projectName string, workflowName string, requestBody brainapi.CreateWorkflowTriggerTokenRequest) (brainapi.CreateWorkflowTriggerTokenResponse, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.CreateWorkflowTriggerTokenResponse{}, fmt.Errorf("marshal workflow trigger token request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, brainapi.ProjectWorkflowTriggerTokensPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName)), bytes.NewReader(payload))
	if err != nil {
		return brainapi.CreateWorkflowTriggerTokenResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.CreateWorkflowTriggerTokenResponse{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.CreateWorkflowTriggerTokenResponse{}, err
	}

	var token brainapi.CreateWorkflowTriggerTokenResponse
	if err := decodeJSONResponse(response.Body, &token); err != nil {
		return brainapi.CreateWorkflowTriggerTokenResponse{}, fmt.Errorf("decode workflow trigger token response: %w", err)
	}

	return token, nil
}

func (client *Client) ListWorkflowTriggerTokens(ctx context.Context, projectName string, workflowName string) ([]brainapi.WorkflowTriggerTokenSummary, error) {
	responseBody, err := client.getJSON(ctx, brainapi.ProjectWorkflowTriggerTokensPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName)))
	if err != nil {
		return nil, err
	}

	var tokens []brainapi.WorkflowTriggerTokenSummary
	if err := json.Unmarshal(responseBody, &tokens); err != nil {
		return nil, fmt.Errorf("decode workflow trigger tokens response: %w", err)
	}

	return tokens, nil
}

func (client *Client) DeleteWorkflowTriggerToken(ctx context.Context, projectName string, workflowName string, tokenID string) error {
	request, err := client.newRequest(ctx, http.MethodDelete, brainapi.ProjectWorkflowTriggerTokenPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName), strings.TrimSpace(tokenID)), nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}

func (client *Client) CreateWorkflowRun(ctx context.Context, projectName string, workflowName string, requestBody brainapi.CreateWorkflowRunRequest) (brainapi.WorkflowRun, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.WorkflowRun{}, fmt.Errorf("marshal workflow run request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, brainapi.ProjectWorkflowDefinitionRunsPath(strings.TrimSpace(projectName), strings.TrimSpace(workflowName)), bytes.NewReader(payload))
	if err != nil {
		return brainapi.WorkflowRun{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.WorkflowRun{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.WorkflowRun{}, err
	}

	var run brainapi.WorkflowRun
	if err := decodeJSONResponse(response.Body, &run); err != nil {
		return brainapi.WorkflowRun{}, fmt.Errorf("decode workflow run response: %w", err)
	}

	return run, nil
}

func (client *Client) ListWorkflowRuns(ctx context.Context, projectName string, limit int) ([]brainapi.WorkflowRun, error) {
	responseBody, err := client.getJSON(ctx, withLimit(brainapi.ProjectWorkflowRunsPath(strings.TrimSpace(projectName)), limit))
	if err != nil {
		return nil, err
	}

	var runs []brainapi.WorkflowRun
	if err := json.Unmarshal(responseBody, &runs); err != nil {
		return nil, fmt.Errorf("decode workflow runs response: %w", err)
	}

	return runs, nil
}

func (client *Client) GetWorkflowRun(ctx context.Context, projectName string, runID string) (brainapi.WorkflowRun, error) {
	responseBody, err := client.getJSON(ctx, brainapi.ProjectWorkflowRunPath(strings.TrimSpace(projectName), strings.TrimSpace(runID)))
	if err != nil {
		return brainapi.WorkflowRun{}, err
	}

	var run brainapi.WorkflowRun
	if err := json.Unmarshal(responseBody, &run); err != nil {
		return brainapi.WorkflowRun{}, fmt.Errorf("decode workflow run response: %w", err)
	}

	return run, nil
}

func (client *Client) GetWorkflowRunLogs(ctx context.Context, projectName string, runID string) ([]byte, error) {
	return client.getText(ctx, brainapi.ProjectWorkflowRunLogsPath(strings.TrimSpace(projectName), strings.TrimSpace(runID)))
}

func (client *Client) StreamWorkflowRunLogs(ctx context.Context, projectName string, runID string) (io.ReadCloser, error) {
	return client.openStream(ctx, brainapi.ProjectWorkflowRunLogsStreamPath(strings.TrimSpace(projectName), strings.TrimSpace(runID)))
}

func (client *Client) GetJob(ctx context.Context, jobID string) (brainapi.Job, error) {
	responseBody, err := client.getJSON(ctx, brainapi.JobPath(strings.TrimSpace(jobID)))
	if err != nil {
		return brainapi.Job{}, err
	}

	var job brainapi.Job
	if err := json.Unmarshal(responseBody, &job); err != nil {
		return brainapi.Job{}, fmt.Errorf("decode job response: %w", err)
	}

	return job, nil
}

func (client *Client) GetJobLogs(ctx context.Context, jobID string) ([]byte, error) {
	return client.getText(ctx, brainapi.JobLogsPath(strings.TrimSpace(jobID)))
}

func (client *Client) StreamJobLogs(ctx context.Context, jobID string) (io.ReadCloser, error) {
	return client.openStream(ctx, brainapi.JobLogsStreamPath(strings.TrimSpace(jobID)))
}

func (client *Client) GetRuntimeLogs(ctx context.Context, projectName string) ([]byte, error) {
	return client.getText(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/runtime/logs")
}

func (client *Client) StreamRuntimeLogs(ctx context.Context, projectName string) (io.ReadCloser, error) {
	return client.openStream(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(projectName))+"/runtime/logs/stream")
}

func ReadSSEData(logs io.Reader, emit func(string) error) error {
	scanner := bufio.NewScanner(logs)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		if err := emit(strings.TrimPrefix(line, "data: ")); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read SSE stream: %w", err)
	}

	return nil
}

func (client *Client) getJSON(ctx context.Context, requestPath string) ([]byte, error) {
	request, err := client.newRequest(ctx, http.MethodGet, requestPath, nil)
	if err != nil {
		return nil, err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return nil, err
	}

	responseBody, err := readResponseBytes(response.Body, maxJSONResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("read JSON response: %w", err)
	}

	return responseBody, nil
}

func (client *Client) getText(ctx context.Context, requestPath string) ([]byte, error) {
	request, err := client.newRequest(ctx, http.MethodGet, requestPath, nil)
	if err != nil {
		return nil, err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return nil, err
	}

	responseBody, err := readResponseBytes(response.Body, maxTextResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("read text response: %w", err)
	}

	return responseBody, nil
}

func (client *Client) openStream(ctx context.Context, requestPath string) (io.ReadCloser, error) {
	request, err := client.newRequest(ctx, http.MethodGet, requestPath, nil)
	if err != nil {
		return nil, err
	}

	response, err := client.streamClient.Do(request)
	if err != nil {
		return nil, err
	}

	if err := decodeAPIError(response); err != nil {
		response.Body.Close()
		return nil, err
	}

	return response.Body, nil
}

func (client *Client) newRequest(ctx context.Context, method string, requestPath string, body io.Reader) (*http.Request, error) {
	if client == nil || client.baseURL == nil {
		return nil, ErrNotConfigured
	}

	relativeURL, err := url.Parse(requestPath)
	if err != nil {
		return nil, fmt.Errorf("parse request path: %w", err)
	}
	requestURL := client.baseURL.ResolveReference(relativeURL)
	if requestURL.User != nil || !sameOrigin(requestURL, client.baseURL) {
		return nil, errors.New("request must use the configured Brain origin without URL credentials")
	}

	request, err := http.NewRequestWithContext(ctx, method, requestURL.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	if client.apiKey != "" {
		request.Header.Set("X-API-Key", client.apiKey)
	}
	if client.reauthToken != "" {
		request.Header.Set("X-Ovek-Reauth-Token", client.reauthToken)
	}

	return request, nil
}

func (client *Client) SetReauthToken(token string) {
	client.reauthToken = strings.TrimSpace(token)
}

func decodeAPIError(response *http.Response) error {
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	responseBody, err := readResponseBytes(response.Body, maxErrorResponseBytes)
	if err != nil {
		return fmt.Errorf("read API error response: %w", err)
	}

	var apiError brainapi.APIError
	if err := json.Unmarshal(responseBody, &apiError); err != nil {
		return &APIError{
			StatusCode: response.StatusCode,
			Message:    strings.TrimSpace(string(responseBody)),
		}
	}

	return &APIError{
		StatusCode: response.StatusCode,
		Code:       apiError.Code,
		Message:    apiError.Message,
	}
}

func withLimit(requestPath string, limit int) string {
	if limit <= 0 {
		return requestPath
	}
	return fmt.Sprintf("%s?limit=%d", requestPath, limit)
}

func copyProxyHeaders(dst http.Header, src http.Header) {
	for key, values := range src {
		if strings.EqualFold(key, "Host") {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func readResponseBytes(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

func decodeJSONResponse(body io.Reader, target any) error {
	data, err := readResponseBytes(body, maxJSONResponseBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func restrictRedirects(original *http.Client) *http.Client {
	if original == nil {
		original = &http.Client{}
	}
	// Copy the client so caller-owned timeout/redirect settings are not mutated.
	configured := *original
	policy := original.CheckRedirect
	configured.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if request.URL.User != nil || (len(via) > 0 && !sameOrigin(request.URL, via[0].URL)) {
			return errors.New("refusing redirect outside the configured Brain origin or to URL credentials")
		}
		if policy != nil {
			return policy(request, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &configured
}

func (client *Client) GetProjectSettings(ctx context.Context, project string) (brainapi.ProjectSettings, error) {
	data, err := client.getJSON(ctx, "/v1/projects/"+url.PathEscape(strings.TrimSpace(project))+"/settings")
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	var settings brainapi.ProjectSettings
	err = json.Unmarshal(data, &settings)
	return settings, err
}

func (client *Client) SetProjectSettings(ctx context.Context, project string, body brainapi.SetProjectSettingsRequest) (brainapi.ProjectSettings, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	request, err := client.newRequest(ctx, http.MethodPut, "/v1/projects/"+url.PathEscape(strings.TrimSpace(project))+"/settings", bytes.NewReader(payload))
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.operationClient.Do(request)
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	defer response.Body.Close()
	if err := decodeAPIError(response); err != nil {
		return brainapi.ProjectSettings{}, err
	}
	var settings brainapi.ProjectSettings
	err = decodeJSONResponse(response.Body, &settings)
	return settings, err
}

func (client *Client) CreateProjectToken(ctx context.Context, projectName string, requestBody brainapi.CreateProjectTokenRequest) (brainapi.CreateProjectTokenResponse, error) {
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return brainapi.CreateProjectTokenResponse{}, fmt.Errorf("marshal project token request: %w", err)
	}

	request, err := client.newRequest(ctx, http.MethodPost, brainapi.ProjectTokensPath(projectName), bytes.NewReader(payload))
	if err != nil {
		return brainapi.CreateProjectTokenResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return brainapi.CreateProjectTokenResponse{}, err
	}
	defer response.Body.Close()

	if err := decodeAPIError(response); err != nil {
		return brainapi.CreateProjectTokenResponse{}, err
	}

	var token brainapi.CreateProjectTokenResponse
	if err := decodeJSONResponse(response.Body, &token); err != nil {
		return brainapi.CreateProjectTokenResponse{}, fmt.Errorf("decode project token response: %w", err)
	}

	return token, nil
}

func (client *Client) ListProjectTokens(ctx context.Context, projectName string) ([]brainapi.ProjectTokenSummary, error) {
	responseBody, err := client.getJSON(ctx, brainapi.ProjectTokensPath(projectName))
	if err != nil {
		return nil, err
	}

	var tokens []brainapi.ProjectTokenSummary
	if err := json.Unmarshal(responseBody, &tokens); err != nil {
		return nil, fmt.Errorf("decode project tokens response: %w", err)
	}

	return tokens, nil
}

func (client *Client) DeleteProjectToken(ctx context.Context, projectName string, tokenID string) error {
	request, err := client.newRequest(ctx, http.MethodDelete, brainapi.ProjectTokenPath(projectName, tokenID), nil)
	if err != nil {
		return err
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	return decodeAPIError(response)
}
