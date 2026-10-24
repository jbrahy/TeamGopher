// Package embed is an HTTP client for an OpenAI-compatible embeddings server
// such as llama-server running a nomic-embed model.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/TeamGopher/burrow/catalog"
)

// Variables so tests can shorten them.
var (
	dialTimeout = 5 * time.Second
	callTimeout = defaultTimeout
)

const (
	defaultTimeout = 30 * time.Second
	maxTextBytes   = 64 << 10
	maxBodyBytes   = 1 << 20
	maxErrBody     = 200
)

// Client embeds text through a remote server. Build one with New.
type Client struct {
	url   string
	model string
	http  *http.Client
	limit time.Duration
}

// New returns a Client for the server at rawURL (http or https) using model,
// which must satisfy the catalog model-name rule. A URL with a query string is
// rejected.
func New(rawURL, model string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("embed url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("embed url scheme %q must be http or https", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("embed url has no host")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("embed url must not have a query string")
	}
	if !catalog.ValidModel(model) {
		return nil, fmt.Errorf("embed model %q is not a valid model name", model)
	}
	return &Client{
		url:   strings.TrimRight(rawURL, "/"),
		model: model,
		limit: callTimeout,
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
				ResponseHeaderTimeout: callTimeout,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Model returns the embedding model name sent with every request.
func (c *Client) Model() string { return c.model }

// Embed returns the embedding of text for role. The model's task prefix for
// the role is added here. It makes one attempt and does not cache.
func (c *Client) Embed(ctx context.Context, text string, role catalog.Role) ([]float32, error) {
	var prefix string
	switch role {
	case catalog.RoleDocument:
		prefix = "search_document: "
	case catalog.RoleQuery:
		prefix = "search_query: "
	default:
		return nil, fmt.Errorf("embed: unknown role %d", role)
	}
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("embed: empty text")
	}
	if len(text) > maxTextBytes {
		return nil, fmt.Errorf("embed: text is %d bytes, limit %d", len(text), maxTextBytes)
	}
	payload, err := json.Marshal(struct {
		Input string `json:"input"`
		Model string `json:"model"`
	}{prefix + text, c.model})
	if err != nil {
		return nil, fmt.Errorf("embed request: %w", err)
	}
	// The per-call limit always applies; a longer caller deadline does not extend it.
	ctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("embed request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		return nil, fmt.Errorf("embed: status %d: %s", resp.StatusCode, sanitize(snippet))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("embed read: %w", err)
	}
	if len(body) > maxBodyBytes {
		return nil, errors.New("embed: response too large")
	}
	return decode(body)
}

func decode(body []byte) ([]float32, error) {
	var out struct {
		Data []struct {
			Embedding []*float64 `json:"embedding"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("embed decode: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("embed decode: trailing data after response")
	}
	if len(out.Data) != 1 {
		return nil, fmt.Errorf("embed: response has %d data elements, want exactly one", len(out.Data))
	}
	raw := out.Data[0].Embedding
	if len(raw) != catalog.EmbeddingDim {
		return nil, fmt.Errorf("embed: embedding length %d, want %d", len(raw), catalog.EmbeddingDim)
	}
	v := make([]float32, len(raw))
	for i, p := range raw {
		if p == nil {
			return nil, fmt.Errorf("embed: embedding value %d is null", i)
		}
		f := float32(*p)
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, fmt.Errorf("embed: embedding value %d is not finite", i)
		}
		v[i] = f
	}
	return v, nil
}

func sanitize(b []byte) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(b))
}
