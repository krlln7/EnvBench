package neon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"envbench/internal/adapter"
)

const defaultAPIURL = "https://console.neon.tech/api/v2"

type Adapter struct {
	apiKey       string
	projectID    string
	parentBranch string
	database     string
	role         string
	apiURL       string
	httpClient   *http.Client
}

func init() {
	adapter.Register("neon", func() (adapter.DatabaseAdapter, error) {
		return New()
	})
}

func New() (*Adapter, error) {
	get := func(name string) (string, error) {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			return "", fmt.Errorf("environment variable %s is required", name)
		}
		return v, nil
	}

	apiKey, err := get("NEON_API_KEY")
	if err != nil {
		return nil, err
	}
	projectID, err := get("NEON_PROJECT_ID")
	if err != nil {
		return nil, err
	}
	database, err := get("NEON_DATABASE_NAME")
	if err != nil {
		return nil, err
	}
	role, err := get("NEON_ROLE_NAME")
	if err != nil {
		return nil, err
	}

	apiURL := strings.TrimRight(os.Getenv("NEON_API_URL"), "/")
	if apiURL == "" {
		apiURL = defaultAPIURL
	}

	return &Adapter{
		apiKey:       apiKey,
		projectID:    projectID,
		parentBranch: strings.TrimSpace(os.Getenv("NEON_PARENT_BRANCH_ID")),
		database:     database,
		role:         role,
		apiURL:       apiURL,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (a *Adapter) Name() string  { return "neon-postgres-branching" }
func (a *Adapter) Class() string { return "db-storage-CoW/opaque-managed-compute/managed" }

func (a *Adapter) sourceBranch(spec adapter.EnvSpec) (string, error) {
	if spec.State.Kind != "neon_branch" {
		return "", fmt.Errorf("Neon adapter requires state.kind=neon_branch, got %q", spec.State.Kind)
	}
	if spec.State.ID == "" {
		return "", fmt.Errorf("StateRef.ID (logical state identity) is required")
	}
	if spec.State.Locator != "" {
		return spec.State.Locator, nil
	}
	if a.parentBranch != "" {
		return a.parentBranch, nil
	}
	return "", fmt.Errorf("set state.locator or NEON_PARENT_BRANCH_ID to the immutable source branch")
}

// etalon
func (a *Adapter) Reference(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	branchID, err := a.sourceBranch(spec)
	if err != nil {
		return adapter.EnvHandle{}, err
	}
	dsn, err := a.connectionURI(ctx, branchID)
	if err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("get reference connection URI: %w", err)
	}
	return adapter.EnvHandle{
		ID:               "", // the source branch is not owned by this benchmark run
		ConnectionString: dsn,
		Class:            "db-storage-CoW/opaque-managed-compute/managed",
		CreatedAt:        time.Now(),
		StateRef:         spec.State,
		AdapterState: map[string]string{
			"branch_id":  branchID,
			"reference":  "true",
			"project_id": a.projectID,
		},
	}, nil
}

func (a *Adapter) CreateEnv(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	parentID, err := a.sourceBranch(spec)
	if err != nil {
		return adapter.EnvHandle{}, err
	}

	body := map[string]any{
		"branch": map[string]any{
			"parent_id": parentID,
			"name":      fmt.Sprintf("envbench-%d", time.Now().UnixNano()),
		},
		"endpoints": []map[string]any{{"type": "read_write"}},
	}

	var created struct {
		Branch struct {
			ID string `json:"id"`
		} `json:"branch"`
		Endpoints []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"endpoints"`
	}
	path := "/projects/" + url.PathEscape(a.projectID) + "/branches"
	if err := a.request(ctx, http.MethodPost, path, body, &created); err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("create Neon branch: %w", err)
	}
	if created.Branch.ID == "" {
		return adapter.EnvHandle{}, fmt.Errorf("create Neon branch: response has no branch.id")
	}

	dsn, err := a.connectionURI(ctx, created.Branch.ID)
	if err != nil {
		_ = a.deleteBranch(context.Background(), created.Branch.ID)
		return adapter.EnvHandle{}, fmt.Errorf("get Neon branch connection URI: %w", err)
	}

	endpointID := ""
	for _, endpoint := range created.Endpoints {
		if endpoint.Type == "read_write" {
			endpointID = endpoint.ID
			break
		}
	}
	if endpointID == "" {
		endpointID, err = a.readWriteEndpointID(ctx, created.Branch.ID)
		if err != nil {
			_ = a.deleteBranch(context.Background(), created.Branch.ID)
			return adapter.EnvHandle{}, fmt.Errorf("get Neon read-write endpoint ID: %w", err)
		}
	}

	return adapter.EnvHandle{
		ID:               created.Branch.ID,
		ConnectionString: dsn,
		Class:            "db-storage-CoW/opaque-managed-compute/managed",
		CreatedAt:        time.Now(),
		StateRef:         spec.State,
		AdapterState: map[string]string{
			"branch_id":   created.Branch.ID,
			"endpoint_id": endpointID,
			"parent_id":   parentID,
			"project_id":  a.projectID,
		},
	}, nil
}

func (a *Adapter) DeleteEnv(ctx context.Context, h adapter.EnvHandle) error {
	if h.ID == "" || h.AdapterState["reference"] == "true" {
		return nil
	}
	return a.deleteBranch(ctx, h.ID)
}

// RestartEnv restarts the Neon compute endpoint attached to this branch.
// Neon suspends and starts the compute; branch data remains on the same timeline.
func (a *Adapter) RestartEnv(ctx context.Context, h adapter.EnvHandle) error {
	if h.ID == "" {
		return fmt.Errorf("Neon restart requires a branch ID")
	}
	endpointID := strings.TrimSpace(h.AdapterState["endpoint_id"])
	if endpointID == "" {
		var err error
		endpointID, err = a.readWriteEndpointID(ctx, h.ID)
		if err != nil {
			return fmt.Errorf("resolve endpoint for branch %s: %w", h.ID, err)
		}
	}
	path := "/projects/" + url.PathEscape(a.projectID) + "/endpoints/" + url.PathEscape(endpointID) + "/restart"
	var response struct {
		Operations []operationRef `json:"operations"`
	}
	if err := a.request(ctx, http.MethodPost, path, nil, &response); err != nil {
		return fmt.Errorf("request Neon endpoint restart: %w", err)
	}
	return a.waitForRestartOperations(ctx, response.Operations)
}

type operationRef struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

func (a *Adapter) waitForRestartOperations(ctx context.Context, operations []operationRef) error {
	// The Neon restart endpoint may return two operation records (suspend and
	// start). Wait for each unique operation to finish before probing PostgreSQL.
	seen := make(map[string]struct{}, len(operations))
	for _, operation := range operations {
		operationID := strings.TrimSpace(operation.ID)
		if operationID == "" {
			continue
		}
		if _, exists := seen[operationID]; exists {
			continue
		}
		seen[operationID] = struct{}{}
		if err := a.waitForOperation(ctx, operationID); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) waitForOperation(ctx context.Context, operationID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	path := "/projects/" + url.PathEscape(a.projectID) + "/operations/" + url.PathEscape(operationID)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	lastStatus := ""

	for {
		var response struct {
			Operation operationRef `json:"operation"`
		}
		if err := a.request(waitCtx, http.MethodGet, path, nil, &response); err != nil {
			return fmt.Errorf("read Neon restart operation %s: %w", operationID, err)
		}
		lastStatus = strings.ToLower(strings.TrimSpace(response.Operation.Status))
		switch lastStatus {
		case "finished", "skipped":
			return nil
		case "failed", "error", "cancelled":
			return fmt.Errorf("Neon restart operation %s ended with status %q: %s", operationID, lastStatus, response.Operation.Error)
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("wait for Neon restart operation %s (last status %q): %w", operationID, lastStatus, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (a *Adapter) readWriteEndpointID(ctx context.Context, branchID string) (string, error) {
	var response struct {
		Endpoints []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"endpoints"`
	}
	path := "/projects/" + url.PathEscape(a.projectID) + "/branches/" + url.PathEscape(branchID) + "/endpoints"
	if err := a.request(ctx, http.MethodGet, path, nil, &response); err != nil {
		return "", err
	}
	for _, endpoint := range response.Endpoints {
		if endpoint.Type == "read_write" && endpoint.ID != "" {
			return endpoint.ID, nil
		}
	}
	return "", fmt.Errorf("branch %s has no read-write compute endpoint", branchID)
}

// snapshot marks the current branch as the next immutable logical state.
// the branch itself must be kept alive while child branches exist
func (a *Adapter) Snapshot(_ context.Context, h adapter.EnvHandle, id string) (adapter.StateRef, error) {
	if h.ID == "" {
		return adapter.StateRef{}, fmt.Errorf("cannot snapshot an empty branch handle")
	}
	return adapter.StateRef{ID: id, Kind: "neon_branch", Locator: h.ID}, nil
}

func (a *Adapter) connectionURI(ctx context.Context, branchID string) (string, error) {
	q := url.Values{}
	q.Set("branch_id", branchID)
	q.Set("database_name", a.database)
	q.Set("role_name", a.role)
	q.Set("pooled", "false") // use a direct PostgreSQL connection for benchmark consistency

	path := "/projects/" + url.PathEscape(a.projectID) + "/connection_uri?" + q.Encode()
	var response struct {
		URI string `json:"uri"`
	}
	if err := a.request(ctx, http.MethodGet, path, nil, &response); err != nil {
		return "", err
	}
	if response.URI == "" {
		return "", fmt.Errorf("connection URI response is empty")
	}
	return response.URI, nil
}

func (a *Adapter) deleteBranch(ctx context.Context, branchID string) error {
	path := "/projects/" + url.PathEscape(a.projectID) + "/branches/" + url.PathEscape(branchID)
	return a.request(ctx, http.MethodDelete, path, nil, nil)
}

// http client
func (a *Adapter) request(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound && method == http.MethodDelete {
		return nil // make cleanup idempotent
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return fmt.Errorf("Neon API %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode Neon API response: %w", err)
	}
	return nil
}

func (a *Adapter) ReuseDescription(spec adapter.EnvSpec) adapter.ReuseDescription {
	return adapter.ReuseDescription{
		Retained: []string{
			"one prepared parent branch containing the logical dataset (created before the S6 measurement by run-pilot.sh)",
			"Neon project, branch metadata service, and managed storage service",
		},
		PerCycle: []string{
			"create a new child branch from the same prepared parent; data pages are inherited through Neon branching",
			"provision/activate a new read-write compute endpoint and request its connection URI",
			"wait for PostgreSQL client readiness; no per-cycle pg_dump/restore is run",
		},
		Caveats: []string{
			"the child branch and compute endpoint are new every cycle; only the prepared parent branch and managed service are retained",
			"provider-side compute suspension, caches, and storage optimizations are outside EnvBench control; the ratio is descriptive and does not isolate a caching effect",
			"the cold/warm mode label is not enforced by this adapter",
		},
	}
}
