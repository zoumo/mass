package exporter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type CoreClient struct {
	BaseURL string
	HTTP    *http.Client
}

type PullRequest struct {
	CanonicalURL string `json:"canonicalUrl"`
}

type Topic struct {
	ID           string        `json:"id"`
	Title        string        `json:"title"`
	Description  string        `json:"description,omitempty"`
	Goal         string        `json:"goal,omitempty"`
	Status       string        `json:"status"`
	CreatedAt    string        `json:"createdAt"`
	UpdatedAt    string        `json:"updatedAt"`
	PullRequests []PullRequest `json:"pullRequests,omitempty"`
}

type changePage[T any] struct {
	Items          []T    `json:"items"`
	NextCursor     string `json:"nextCursor"`
	UpdatedThrough string `json:"updatedThrough"`
}

func NewCoreClient(baseURL string) *CoreClient {
	return &CoreClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (c *CoreClient) ListTopics(ctx context.Context, updatedSince, cursor string, limit int) (changePage[Topic], error) {
	var page changePage[Topic]
	query := url.Values{"updatedSince": {updatedSince}, "limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	err := c.get(ctx, "/apis/core/v1/topics", query, &page)
	return page, err
}

func (c *CoreClient) Topic(ctx context.Context, id string) (Topic, error) {
	var topic Topic
	err := c.get(ctx, "/apis/core/v1/topics/"+url.PathEscape(id), nil, &topic)
	return topic, err
}

func (c *CoreClient) get(ctx context.Context, path string, query url.Values, out any) error {
	target := c.BaseURL + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return err
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("read Core %s: %w", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("read Core %s: HTTP status %d", path, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("read Core %s: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode Core %s: %w", path, err)
	}
	return nil
}
