// Package kube lit l'API de Kubernetes et le kubelet de chaque nœud. Il ne sait faire que des GET.
//
// Il se passe de client-go : quelques lectures suffisent, et décoder seulement les champs utiles garde
// l'agent petit et hors de portée de ce qu'il ne doit pas voir (variables d'environnement, journaux).
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Emplacements donnés par Kubernetes à chaque pod.
const (
	DefaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

	defaultKubeletPort = 10250
	// Une réponse plus grosse que cela n'est pas celle d'un cluster que l'agent peut suivre.
	maxResponse = 512 << 20
)

// Client lit un cluster avec le jeton du compte de service de l'agent.
type Client struct {
	BaseURL   string
	TokenFile string
	API       *http.Client
	Kubelet   *http.Client
}

// Options dit où se trouve le cluster. Les valeurs vides prennent celles que Kubernetes donne à chaque pod.
type Options struct {
	Server    string
	TokenFile string
	CAFile    string
	// InsecureKubelet accepte un kubelet dont le certificat n'est pas signé par le cluster.
	InsecureKubelet bool
	Getenv          func(string) string
}

// New prépare un client.
func New(o Options) (*Client, error) {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Server == "" {
		host, port := o.Getenv("KUBERNETES_SERVICE_HOST"), o.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("not running in a Kubernetes cluster: KUBERNETES_SERVICE_HOST is not set")
		}
		o.Server = "https://" + net.JoinHostPort(host, port)
	}
	if o.TokenFile == "" {
		o.TokenFile = DefaultTokenFile
	}
	if o.CAFile == "" {
		o.CAFile = DefaultCAFile
	}
	pem, err := os.ReadFile(o.CAFile)
	if err != nil {
		return nil, fmt.Errorf("cannot read the cluster certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no certificate found", o.CAFile)
	}
	return &Client{
		BaseURL:   strings.TrimRight(o.Server, "/"),
		TokenFile: o.TokenFile,
		API:       httpClient(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, time.Minute),
		Kubelet: httpClient(&tls.Config{
			RootCAs: roots, MinVersion: tls.VersionTLS12, InsecureSkipVerify: o.InsecureKubelet,
		}, 15*time.Second),
	}, nil
}

// httpClient refuse les redirections (le jeton ne part jamais ailleurs), ignore les proxys (tout est dans le
// cluster) et ne demande pas de compression : elle coûterait plus de processeur au cluster que de réseau.
func httpClient(conf *tls.Config, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: conf, DisableCompression: true, ForceAttemptHTTP2: true,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConnsPerHost: 2,
			// Les nœuds sont lus toutes les 5 minutes : garder leurs connexions ne sert à rien.
			IdleConnTimeout: 90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// StatusError est une réponse autre que 200.
type StatusError struct {
	Path   string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", e.Path, e.Status)
}

func (c *Client) get(ctx context.Context, hc *http.Client, base, path string) (io.ReadCloser, error) {
	// Kubernetes renouvelle ce jeton chaque heure : il est relu à chaque appel.
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("cannot read the service account token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "monitaroo-kubernetes-agent")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &StatusError{Path: strings.SplitN(path, "?", 2)[0], Status: resp.StatusCode}
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, maxResponse), resp.Body}, nil
}

// Get lit un objet de l'API.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	body, err := c.get(ctx, c.API, c.BaseURL, path)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(body).Decode(out)
}

// List lit une liste de l'API, un objet à la fois : la mémoire ne dépend pas de la taille du cluster entier.
// resourceVersion=0 demande la copie que l'API garde en mémoire, sans solliciter etcd.
func List[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	body, err := c.get(ctx, c.API, c.BaseURL, path+"?resourceVersion=0")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	items, err := decodeItems[T](body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return items, nil
}

func decodeItems[T any](r io.Reader) ([]T, error) {
	dec := json.NewDecoder(r)
	if err := expect(dec, '{'); err != nil {
		return nil, err
	}
	out, found := []T{}, false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key != "items" {
			var skipped json.RawMessage
			if err := dec.Decode(&skipped); err != nil {
				return nil, err
			}
			continue
		}
		found = true
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if t == nil { // « items: null », une liste vide
			continue
		}
		if t != json.Delim('[') {
			return nil, fmt.Errorf("unexpected items: %v", t)
		}
		for dec.More() {
			var item T
			if err := dec.Decode(&item); err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		if err := expect(dec, ']'); err != nil {
			return nil, err
		}
	}
	// L'accolade finale prouve que la réponse est complète : une liste coupée ne doit pas passer pour un cluster vide.
	if err := expect(dec, '}'); err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("not a list")
	}
	return out, nil
}

func expect(dec *json.Decoder, want json.Delim) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if t != want {
		return fmt.Errorf("unexpected JSON: %v instead of %v", t, want)
	}
	return nil
}

// Summary lit la consommation d'un nœud et de ses pods auprès de son kubelet. Le droit nodes/stats suffit.
// Ne jamais passer par le relais de l'API (nodes/proxy) : ce droit-là permet d'exécuter des commandes.
func (c *Client) Summary(ctx context.Context, n *Node) (*Summary, error) {
	address := ""
	for _, a := range n.Status.Addresses {
		if a.Type == "InternalIP" {
			address = a.Address
			break
		}
	}
	if address == "" {
		return nil, errors.New("no internal address")
	}
	port := n.Status.DaemonEndpoints.Kubelet.Port
	if port == 0 {
		port = defaultKubeletPort
	}
	base := (&url.URL{Scheme: "https", Host: net.JoinHostPort(address, strconv.Itoa(port))}).String()
	body, err := c.get(ctx, c.Kubelet, base, "/stats/summary")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var s Summary
	if err := json.NewDecoder(body).Decode(&s); err != nil {
		return nil, fmt.Errorf("/stats/summary: %w", err)
	}
	return &s, nil
}

// Raisons d'un échec de lecture, envoyées à Monitaroo.
const (
	ReasonForbidden   = "forbidden"
	ReasonCertificate = "certificate"
	ReasonUnreachable = "unreachable"
)

// Reason classe une erreur : droit refusé, certificat non reconnu, ou pas de réponse exploitable.
func Reason(err error) string {
	var status *StatusError
	if errors.As(err, &status) && (status.Status == http.StatusForbidden || status.Status == http.StatusUnauthorized) {
		return ReasonForbidden
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return ReasonCertificate
	}
	return ReasonUnreachable
}

// RunningJobs compte les tâches en cours : une liste pour un CronJob, un nombre pour un Job.
type RunningJobs int

// UnmarshalJSON lit les deux formes.
func (r *RunningJobs) UnmarshalJSON(data []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		var refs []struct{}
		if err := json.Unmarshal(data, &refs); err != nil {
			return err
		}
		*r = RunningJobs(len(refs))
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*r = RunningJobs(n)
	return nil
}
