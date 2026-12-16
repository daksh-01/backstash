package secrets

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Kube reads a Kubernetes Secret through the API with the pod's ServiceAccount, so the pod needs no
// cloud credential and no kubeconfig. A path is "namespace/name", or just "name" for the pod's own
// namespace. The ServiceAccount needs `get` on that Secret.
type Kube struct {
	APIURL        string // https://host:port
	Token         func() (string, error)
	DefaultNS     func() (string, error)
	HTTP          *http.Client
	CACertificate []byte
}

// KubeFromPod builds a client from the in-cluster environment and the mounted ServiceAccount.
func KubeFromPod() (*Kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("kubernetes secrets provider: not running in a pod (KUBERNETES_SERVICE_HOST is unset)")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("kubernetes secrets provider: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("kubernetes secrets provider: ca.crt holds no certificate")
	}
	return &Kube{
		APIURL:    "https://" + net.JoinHostPort(host, port),
		Token:     func() (string, error) { return readTrimmed(saDir + "/token") },
		DefaultNS: func() (string, error) { return readTrimmed(saDir + "/namespace") },
		HTTP: &http.Client{Timeout: timeout, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

func readTrimmed(path string) (string, error) {
	raw, err := os.ReadFile(path)
	return strings.TrimSpace(string(raw)), err
}

type kubeSecret struct {
	Data map[string]string `json:"data"`
}

// Read implements Source.
func (client *Kube) Read(ctx context.Context, path string) (map[string]string, error) {
	ns, name, ok := strings.Cut(path, "/")
	if !ok {
		ns, name = "", path
	}
	if ns == "" {
		var err error
		if ns, err = client.DefaultNS(); err != nil {
			return nil, fmt.Errorf("kubernetes secret %q: no namespace given and none found: %w", path, err)
		}
	}
	token, err := client.Token() // re-read every time: the projected token rotates
	if err != nil {
		return nil, fmt.Errorf("kubernetes secret: read service account token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		client.APIURL+"/api/v1/namespaces/"+url.PathEscape(ns)+"/secrets/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kubernetes secret %s/%s: %w", ns, name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("kubernetes secret %s/%s: forbidden; the pod's ServiceAccount needs `get` on that Secret", ns, name)
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("kubernetes secret %s/%s: not found", ns, name)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("kubernetes secret %s/%s: HTTP %d", ns, name, resp.StatusCode)
	}
	var parsed kubeSecret
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("kubernetes secret %s/%s: bad response: %w", ns, name, err)
	}
	out := make(map[string]string, len(parsed.Data))
	for key, enc := range parsed.Data {
		val, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return nil, fmt.Errorf("kubernetes secret %s/%s: key %s is not base64", ns, name, key)
		}
		out[key] = string(val)
	}
	return out, nil
}
