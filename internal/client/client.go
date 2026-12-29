// Package client parle à l'API de Monitaroo. Il n'exploite que le code HTTP des réponses,
// sauf le nom du cluster et de la Team renvoyés à l'inscription.
package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// DefaultBaseURL est l'adresse de l'API de Monitaroo.
const DefaultBaseURL = "https://api.monitaroo.com"

const maxResponse = 64 << 10

// Client envoie les requêtes de l'agent.
type Client struct {
	BaseURL string
	Version string
	HTTP    *http.Client
}

// New prépare un client pour l'API située à baseURL. Les redirections sont refusées pour que le jeton ne parte
// jamais ailleurs.
func New(baseURL, version string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Version: version,
		HTTP: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// CheckURL vérifie l'adresse de l'API de Monitaroo.
func CheckURL(s string) error {
	if u, err := url.Parse(s); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("invalid address: %q", s)
	}
	return nil
}

// ClusterReport envoie un rapport et renvoie le code HTTP.
func (c *Client) ClusterReport(ctx context.Context, token string, r protocol.ClusterReport) (int, error) {
	resp, err := c.post(ctx, "/cluster/report", token, r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	return resp.StatusCode, nil
}

// ClusterRegister inscrit le cluster auprès de la Team du jeton teamToken.
func (c *Client) ClusterRegister(ctx context.Context, teamToken string, r protocol.ClusterRegister) (int, *protocol.ClusterRegisterResponse, error) {
	resp, err := c.post(ctx, "/cluster/register", teamToken, r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return resp.StatusCode, nil, nil
	}
	out := new(protocol.ClusterRegisterResponse)
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(out); err != nil {
		return resp.StatusCode, nil, fmt.Errorf("cannot parse the registration response: %w", err)
	}
	return resp.StatusCode, out, nil
}

// post envoie un corps compressé : un grand cluster dépasserait sinon la taille qu'accepte le serveur.
func (c *Client) post(ctx context.Context, path, token string, body any) (*http.Response, error) {
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/agent/v1"+path, &packed)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "monitaroo-kubernetes-agent/"+c.Version)
	req.Header.Set("X-Agent-Protocol", strconv.Itoa(protocol.Version))
	return c.HTTP.Do(req)
}
