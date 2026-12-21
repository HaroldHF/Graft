package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/githubauth"
)

const (
	githubAcceptHeader        = "application/vnd.github+json"
	githubAPIVersion          = "2022-11-28"
	githubUserAgent           = "graft-worker"
	maxGitHubResponseBytes    = 1 << 20 // 1 MiB response cap.
	maxGitHubHeaderBytes      = 64 * 1024
	maxGitHubTimeout          = 5 * time.Minute
	maxGitHubTCPPort          = 65535
	maxWorkflowJobsPerPage    = 30
	maxPRTitleBytes           = 256
	maxPRBodyBytes            = 32 * 1024
	maxGitHubCommentBodyBytes = 32 * 1024
)

// GitHubClientOption customizes a RESTGitHubClient instance.
type GitHubClientOption func(*githubClientOptions)

type githubClientOptions struct {
	baseURL       string
	httpClient    *http.Client
	httpClientSet bool
	timeout       time.Duration
}

// WithGitHubBaseURL overrides the default GitHub REST API base URL (https://api.github.com).
func WithGitHubBaseURL(rawURL string) GitHubClientOption {
	return func(o *githubClientOptions) {
		o.baseURL = rawURL
	}
}

// WithGitHubHTTPClient injects a custom *http.Client (primarily for httptest servers).
// A shallow copy is taken and CheckRedirect is unconditionally hardened to block
// redirects so Installation Access Tokens can never leak across hops (T-03).
func WithGitHubHTTPClient(hc *http.Client) GitHubClientOption {
	return func(o *githubClientOptions) {
		o.httpClient = hc
		o.httpClientSet = true
	}
}

// WithGitHubTimeout sets the per-request HTTP timeout for GitHub REST calls.
func WithGitHubTimeout(d time.Duration) GitHubClientOption {
	return func(o *githubClientOptions) {
		o.timeout = d
	}
}

// RESTGitHubClient implements GitHubClient using stdlib net/http and
// githubauth.DoWithRetry (single 401 cache invalidation + retry, ADR-005).
type RESTGitHubClient struct {
	tokens     githubauth.TokenManager
	baseURL    string
	httpClient *http.Client
	timeout    time.Duration
}

var _ GitHubClient = (*RESTGitHubClient)(nil)

// NewGitHubClient constructs a hardened GitHub REST API client for Worker Host use.
func NewGitHubClient(tokens githubauth.TokenManager, opts ...GitHubClientOption) (*RESTGitHubClient, error) {
	if tokens == nil {
		return nil, fmt.Errorf("%w: token manager is required", ErrInvalidConfig)
	}
	cfg := githubClientOptions{
		baseURL: DefaultGitHubAPIBaseURL,
		timeout: DefaultGitHubTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	baseURL, err := validateBaseURL(cfg.baseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: base URL: %w", ErrInvalidConfig, err)
	}
	if cfg.timeout <= 0 || cfg.timeout > maxGitHubTimeout {
		return nil, fmt.Errorf("%w: timeout must be > 0 and <= %s", ErrInvalidConfig, maxGitHubTimeout)
	}

	var hc *http.Client
	if cfg.httpClientSet {
		if cfg.httpClient == nil {
			return nil, fmt.Errorf("%w: http client must not be nil", ErrInvalidConfig)
		}
		copied := *cfg.httpClient
		copied.CheckRedirect = blockRedirects
		hc = &copied
	} else {
		var transport *http.Transport
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			transport = base.Clone()
		} else {
			transport = &http.Transport{}
		}
		transport.MaxResponseHeaderBytes = maxGitHubHeaderBytes
		hc = &http.Client{
			Transport:     transport,
			CheckRedirect: blockRedirects,
		}
	}

	return &RESTGitHubClient{
		tokens:     tokens,
		baseURL:    baseURL,
		httpClient: hc,
		timeout:    cfg.timeout,
	}, nil
}

// String implements fmt.Stringer without exposing tokens or credentials (T-03).
func (c *RESTGitHubClient) String() string {
	if c == nil {
		return "<nil>"
	}
	return fmt.Sprintf("agent.RESTGitHubClient{base_url:%s timeout:%s}", c.baseURL, c.timeout)
}

// GoString implements fmt.GoStringer without exposing tokens or credentials (T-03).
func (c *RESTGitHubClient) GoString() string {
	if c == nil {
		return "(*agent.RESTGitHubClient)(nil)"
	}
	return c.String()
}

// LogValue implements slog.LogValuer without exposing credentials (T-03).
func (c *RESTGitHubClient) LogValue() slog.Value {
	if c == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("base_url", c.baseURL),
		slog.Duration("timeout", c.timeout),
	)
}

// MarshalText implements encoding.TextMarshaler without exposing credentials (T-03).
func (c *RESTGitHubClient) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

// GetIssue fetches issue metadata (title, body, labels) from GitHub REST API.
func (c *RESTGitHubClient) GetIssue(ctx context.Context, repoFullName string, installationID, issueNumber int64) (IssueContext, error) {
	owner, repo, err := splitRepoFullName(repoFullName)
	if err != nil {
		return IssueContext{}, err
	}
	if issueNumber <= 0 {
		return IssueContext{}, fmt.Errorf("%w: issue_number must be > 0", ErrInvalidInput)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.baseURL, owner, repo, issueNumber)
	var resp struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := c.doJSON(ctx, installationID, http.MethodGet, endpoint, nil, http.StatusOK, &resp); err != nil {
		return IssueContext{}, fmt.Errorf("get github issue #%d: %w", issueNumber, err)
	}

	labels := make([]string, 0, len(resp.Labels))
	for _, l := range resp.Labels {
		if trimmed := strings.TrimSpace(SanitizeUTF8(l.Name)); trimmed != "" {
			labels = append(labels, trimmed)
		}
	}
	num := resp.Number
	if num <= 0 {
		num = issueNumber
	}
	return IssueContext{
		Number: num,
		Title:  SanitizeUTF8(resp.Title),
		Body:   SanitizeUTF8(resp.Body),
		Labels: labels,
		URL:    SanitizeUTF8(resp.HTMLURL),
	}, nil
}

// GetWorkflowRun fetches workflow run metadata and failed jobs/steps from GitHub REST API.
func (c *RESTGitHubClient) GetWorkflowRun(ctx context.Context, repoFullName string, installationID, runID int64) (WorkflowRunContext, error) {
	owner, repo, err := splitRepoFullName(repoFullName)
	if err != nil {
		return WorkflowRunContext{}, err
	}
	if runID <= 0 {
		return WorkflowRunContext{}, fmt.Errorf("%w: workflow_run_id must be > 0", ErrInvalidInput)
	}

	runEndpoint := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d", c.baseURL, owner, repo, runID)
	var runResp struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Path       string `json:"path"`
		HeadBranch string `json:"head_branch"`
		HeadSHA    string `json:"head_sha"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
	}
	if err := c.doJSON(ctx, installationID, http.MethodGet, runEndpoint, nil, http.StatusOK, &runResp); err != nil {
		return WorkflowRunContext{}, fmt.Errorf("get github workflow run %d: %w", runID, err)
	}

	jobsEndpoint := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/jobs?per_page=%d", c.baseURL, owner, repo, runID, maxWorkflowJobsPerPage)
	var jobsResp struct {
		Jobs []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Steps      []struct {
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
				Number     int    `json:"number"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	var failedJobs []WorkflowJobFailure
	if err := c.doJSON(ctx, installationID, http.MethodGet, jobsEndpoint, nil, http.StatusOK, &jobsResp); err == nil {
		for _, j := range jobsResp.Jobs {
			if j.Conclusion == "" || strings.EqualFold(j.Conclusion, "success") || strings.EqualFold(j.Conclusion, "skipped") {
				continue
			}
			jf := WorkflowJobFailure{
				Name:       SanitizeUTF8(j.Name),
				Conclusion: SanitizeUTF8(j.Conclusion),
			}
			for _, st := range j.Steps {
				if st.Conclusion == "" || strings.EqualFold(st.Conclusion, "success") || strings.EqualFold(st.Conclusion, "skipped") {
					continue
				}
				jf.FailedSteps = append(jf.FailedSteps, WorkflowStepFailure{
					Name:       SanitizeUTF8(st.Name),
					Conclusion: SanitizeUTF8(st.Conclusion),
					Number:     st.Number,
				})
			}
			failedJobs = append(failedJobs, jf)
		}
	}

	id := runResp.ID
	if id <= 0 {
		id = runID
	}
	return WorkflowRunContext{
		ID:         id,
		Name:       SanitizeUTF8(runResp.Name),
		Path:       SanitizeUTF8(runResp.Path),
		HeadBranch: SanitizeUTF8(runResp.HeadBranch),
		HeadSHA:    SanitizeUTF8(runResp.HeadSHA),
		Conclusion: SanitizeUTF8(runResp.Conclusion),
		URL:        SanitizeUTF8(runResp.HTMLURL),
		FailedJobs: failedJobs,
	}, nil
}

// CreatePullRequest opens a Pull Request on GitHub and validates the returned https:// html_url.
func (c *RESTGitHubClient) CreatePullRequest(ctx context.Context, repoFullName string, installationID int64, req CreatePRRequest) (PullRequest, error) {
	owner, repo, err := splitRepoFullName(repoFullName)
	if err != nil {
		return PullRequest{}, err
	}
	title := strings.TrimSpace(RedactAndTruncate(req.Title, maxPRTitleBytes))
	head := strings.TrimSpace(SanitizeUTF8(req.Head))
	base := strings.TrimSpace(SanitizeUTF8(req.Base))
	if title == "" || head == "" || base == "" {
		return PullRequest{}, fmt.Errorf("%w: pull request title, head, and base are required", ErrInvalidInput)
	}

	payload := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
	}{
		Title: title,
		Body:  RedactAndTruncate(req.Body, maxPRBodyBytes),
		Head:  head,
		Base:  base,
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", c.baseURL, owner, repo)
	var resp struct {
		Number  int64  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := c.doJSON(ctx, installationID, http.MethodPost, endpoint, payload, http.StatusCreated, &resp); err != nil {
		return PullRequest{}, fmt.Errorf("create github pull request: %w", err)
	}
	if err := validateReturnedHTTPSURL(resp.HTMLURL); err != nil {
		return PullRequest{}, fmt.Errorf("%w: invalid pull request html_url in response", ErrGitHubAPI)
	}
	return PullRequest{
		Number: resp.Number,
		URL:    strings.TrimSpace(resp.HTMLURL),
	}, nil
}

// CreateIssueComment posts a redacted diagnostic comment on a GitHub issue.
func (c *RESTGitHubClient) CreateIssueComment(ctx context.Context, repoFullName string, installationID, issueNumber int64, body string) error {
	owner, repo, err := splitRepoFullName(repoFullName)
	if err != nil {
		return err
	}
	if issueNumber <= 0 {
		return fmt.Errorf("%w: issue_number must be > 0", ErrInvalidInput)
	}
	cleanBody := strings.TrimSpace(RedactAndTruncate(body, maxGitHubCommentBodyBytes))
	if cleanBody == "" {
		return fmt.Errorf("%w: comment body is required", ErrInvalidInput)
	}

	payload := struct {
		Body string `json:"body"`
	}{
		Body: cleanBody,
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.baseURL, owner, repo, issueNumber)
	if err := c.doJSON(ctx, installationID, http.MethodPost, endpoint, payload, http.StatusCreated, nil); err != nil {
		return fmt.Errorf("create github issue #%d comment: %w", issueNumber, err)
	}
	return nil
}

func (c *RESTGitHubClient) doJSON(
	ctx context.Context,
	installationID int64,
	method, endpoint string,
	reqBody any,
	wantStatus int,
	dst any,
) error {
	if c == nil {
		return fmt.Errorf("%w: nil github client", ErrInvalidConfig)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidInput)
	}
	if installationID <= 0 {
		return fmt.Errorf("%w: installation_id must be > 0", ErrInvalidInput)
	}

	var rawReq []byte
	if reqBody != nil {
		var err error
		rawReq, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("%w: marshal request payload: %w", ErrInvalidInput, err)
		}
	}

	return githubauth.DoWithRetry(ctx, c.tokens, installationID, func(callCtx context.Context, token string) error {
		reqCtx, cancel := context.WithTimeout(callCtx, c.timeout)
		defer cancel()

		var bodyReader io.Reader = http.NoBody
		if rawReq != nil {
			bodyReader = bytes.NewReader(rawReq)
		}

		req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bodyReader)
		if err != nil {
			return sanitizeGitHubTransportErr(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", githubAcceptHeader)
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		req.Header.Set("User-Agent", githubUserAgent)
		if rawReq != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return sanitizeGitHubTransportErr(err)
		}
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxGitHubResponseBytes))
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != wantStatus {
			switch {
			case resp.StatusCode == http.StatusUnauthorized:
				return fmt.Errorf("%w: github returned HTTP 401: %w", ErrGitHubAPI, githubauth.ErrUnauthorized)
			case resp.StatusCode >= 300 && resp.StatusCode < 400:
				return fmt.Errorf("%w: redirect blocked (HTTP %d)", ErrGitHubAPI, resp.StatusCode)
			default:
				return fmt.Errorf("%w: unexpected HTTP status %d", ErrGitHubAPI, resp.StatusCode)
			}
		}

		if dst == nil {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseBytes+1))
		if err != nil {
			return sanitizeGitHubTransportErr(err)
		}
		if len(body) > maxGitHubResponseBytes {
			return fmt.Errorf("%w: response body exceeds %d byte limit", ErrGitHubAPI, maxGitHubResponseBytes)
		}
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("%w: invalid JSON response", ErrGitHubAPI)
		}
		return nil
	})
}

func blockRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func sanitizeGitHubTransportErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: request canceled: %w", ErrGitHubAPI, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: request timed out: %w", ErrGitHubAPI, context.DeadlineExceeded)
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Timeout() {
		return fmt.Errorf("%w: transport timed out", ErrGitHubAPI)
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return fmt.Errorf("%w: transport timed out", ErrGitHubAPI)
	}
	return fmt.Errorf("%w: transport request failed", ErrGitHubAPI)
}

func splitRepoFullName(fullName string) (owner, repo string, err error) {
	trimmed := strings.TrimSpace(fullName)
	if trimmed == "" || strings.IndexByte(trimmed, 0) >= 0 {
		return "", "", fmt.Errorf("%w: repo_full_name is required", ErrInvalidInput)
	}
	owner, repo, ok := strings.Cut(trimmed, "/")
	if !ok || !isValidGitHubSegment(owner, 39, false) || !isValidGitHubSegment(repo, 100, true) {
		return "", "", fmt.Errorf("%w: repo_full_name must be valid owner/repo", ErrInvalidInput)
	}
	return owner, repo, nil
}

func isValidGitHubSegment(s string, maxLen int, allowDotUnderscore bool) bool {
	if len(s) == 0 || len(s) > maxLen || s == "." || s == ".." || s[0] == '-' {
		return false
	}
	for i := range len(s) {
		b := s[i]
		alnum := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
		if alnum || b == '-' {
			continue
		}
		if allowDotUnderscore && (b == '.' || b == '_') {
			continue
		}
		return false
	}
	return true
}

func validateBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("base URL is required")
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return "", errors.New("base URL must not contain whitespace, control, or non-ASCII characters")
		}
	}
	if strings.Contains(raw, "#") {
		return "", errors.New("base URL must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("base URL must be a valid HTTP/HTTPS URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return "", errors.New("base URL must use http:// or https:// scheme with a non-empty host")
	}
	if u.User != nil {
		return "", errors.New("base URL must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("base URL must not contain query parameters")
	}
	if strings.Contains(u.Host, "@") || strings.Contains(u.Path, "@") {
		return "", errors.New("base URL must not contain '@'")
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return "", errors.New("base URL path must not contain dot segments")
		}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("base URL has empty port")
	}
	if portRaw := u.Port(); portRaw != "" {
		port, err := strconv.Atoi(portRaw)
		if err != nil || port < 1 || port > maxGitHubTCPPort {
			return "", fmt.Errorf("base URL port must be an integer between 1 and %d", maxGitHubTCPPort)
		}
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func validateReturnedHTTPSURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil || strings.ToLower(u.Scheme) != "https" || u.Hostname() == "" || u.Opaque != "" || u.User != nil {
		return errors.New("must be a valid https:// URL without credentials")
	}
	return nil
}
