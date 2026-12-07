// Package mlflow reads what an MLflow model registry has promoted under an
// alias, over MLflow's REST API.
//
// It tells two failures apart on purpose. The registry answering "there is
// nothing here" (ErrNothingPromoted) is a state a controller reports and waits
// on; the registry not answering (ErrUnavailable) is an outage. Only the two
// error codes with which MLflow answers a missing alias or model mean
// "nothing promoted"; any other answer, including an HTTP 404 from a proxy
// with no MLflow error body, is an outage.
package mlflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNothingPromoted means the registry answered and there is nothing to serve.
var ErrNothingPromoted = errors.New("nothing promoted")

// ErrUnavailable means the registry could not answer.
var ErrUnavailable = errors.New("registry unavailable")

// ReservedAlias is resolved by MLflow, in any letter case, to the newest
// registered version rather than to a promotion (mlflow 3.15.1,
// utils/validation.py:57), so it is refused.
const ReservedAlias = "latest"

// Error codes with which MLflow answers a missing alias (INVALID_PARAMETER_VALUE,
// HTTP 400) and a missing model (RESOURCE_DOES_NOT_EXIST, HTTP 404); recorded
// from mlflow 3.15.1 in testdata/.
var nothingToServe = map[string]bool{
	"INVALID_PARAMETER_VALUE": true,
	"RESOURCE_DOES_NOT_EXIST": true,
}

// Promoted is what an alias points at, with what is needed to serve it.
type Promoted struct {
	Name     string
	Alias    string
	Version  string
	Source   string
	Revision string
}

// HFRepo is the Hugging Face repo id: the source without its hf:// scheme.
func (p Promoted) HFRepo() string { return strings.TrimPrefix(p.Source, "hf://") }

// Credentials for the registry; empty means none.
type Credentials struct {
	Token    string
	Username string
	Password string
}

// Client reads one MLflow tracking server.
type Client struct {
	BaseURL     string
	Credentials Credentials
	HTTP        *http.Client
}

// NewClient returns a client with a bounded timeout: a registry that hangs is
// an outage, not a reason to hold a reconcile worker.
func NewClient(baseURL string, creds Credentials) *Client {
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		Credentials: creds,
		HTTP:        &http.Client{Timeout: 10 * time.Second},
	}
}

type modelVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Source  string `json:"source"`
	Tags    []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"tags"`
}

type apiError struct {
	ErrorCode string `json:"error_code"`
	Message   string `json:"message"`
}

// Resolve returns the version the alias points at and the revision in its
// revisionTag. A missing alias, model or revision tag is ErrNothingPromoted;
// a promoted version without a pin is never served from a default branch.
func (c *Client) Resolve(ctx context.Context, model, alias, revisionTag string) (Promoted, error) {
	if strings.EqualFold(alias, ReservedAlias) {
		return Promoted{}, fmt.Errorf("%w: alias %q is reserved, MLflow resolves it to the newest registered version, not to a promotion", ErrNothingPromoted, alias)
	}
	q := url.Values{"name": {model}, "alias": {alias}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.BaseURL+"/api/2.0/mlflow/registered-models/alias?"+q.Encode(), nil)
	if err != nil {
		return Promoted{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	switch {
	case c.Credentials.Token != "":
		req.Header.Set("Authorization", "Bearer "+c.Credentials.Token)
	case c.Credentials.Username != "":
		req.SetBasicAuth(c.Credentials.Username, c.Credentials.Password)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Promoted{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Promoted{}, fmt.Errorf("%w: reading answer: %w", ErrUnavailable, err)
	}

	if resp.StatusCode != http.StatusOK {
		var e apiError
		if json.Unmarshal(body, &e) == nil && nothingToServe[e.ErrorCode] {
			return Promoted{}, fmt.Errorf("%w: no alias %q on model %q (%s: %s)", ErrNothingPromoted, alias, model, e.ErrorCode, e.Message)
		}
		return Promoted{}, fmt.Errorf("%w: HTTP %d for %s@%s (error_code %q)", ErrUnavailable, resp.StatusCode, model, alias, e.ErrorCode)
	}

	var ok struct {
		ModelVersion *modelVersion `json:"model_version"`
	}
	if err := json.Unmarshal(body, &ok); err != nil || ok.ModelVersion == nil {
		return Promoted{}, fmt.Errorf("%w: HTTP 200 without a model_version for %s@%s", ErrUnavailable, model, alias)
	}
	mv := ok.ModelVersion
	var revision string
	for _, t := range mv.Tags {
		if t.Key == revisionTag {
			revision = t.Value
		}
	}
	if revision == "" {
		return Promoted{}, fmt.Errorf("%w: %s@%s is version %s but carries no %q tag; refusing to serve it without a pin", ErrNothingPromoted, model, alias, mv.Version, revisionTag)
	}
	return Promoted{Name: model, Alias: alias, Version: mv.Version, Source: mv.Source, Revision: revision}, nil
}
