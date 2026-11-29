/*
Copyright AppsCode Inc. and Contributors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package prometheus

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"

	"go.openviz.dev/apimachinery/apis/openviz"
	openvizapi "go.openviz.dev/apimachinery/apis/openviz/v1alpha1"

	"go.bytebuilders.dev/license-verifier/info"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/klog/v2"
	mona "kmodules.xyz/monitoring-agent-api/api/v1"
	"moul.io/http2curl/v2"
)

type GrafanaDatasourceResponse struct {
	Grafana             mona.GrafanaConfig `json:"grafana"`
	mona.GrafanaContext `json:",inline"`
}

type PersesDatasourceResponse struct {
	Perses             mona.PersesConfig `json:"perses"`
	mona.PersesContext `json:",inline,omitempty"`
}

type Client struct {
	baseURL string
	token   string
	caCert  []byte
	client  *http.Client
}

func NewClient(baseURL, token string, caCert []byte) (*Client, error) {
	c := &Client{
		baseURL: baseURL,
		token:   token,
		caCert:  caCert,
	}
	if len(caCert) == 0 {
		u, err := url.Parse(baseURL)
		if err != nil {
			return nil, err
		}
		// use InsecureSkipVerify, if IP address is used for baseURL host
		if ip := net.ParseIP(u.Hostname()); ip != nil && u.Scheme == "https" {
			customTransport := http.DefaultTransport.(*http.Transport).Clone()
			customTransport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			c.client = &http.Client{Transport: customTransport}
		} else {
			c.client = http.DefaultClient
		}
	} else {
		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)

		tlsConfig := &tls.Config{
			RootCAs: caCertPool,
		}
		transport := &http.Transport{TLSClientConfig: tlsConfig}
		c.client = &http.Client{Transport: transport}
	}
	return c, nil
}

const (
	registerAPIPath   = "api/v1/trickster/register"
	unregisterAPIPath = "api/v1/trickster/unregister"

	persesRegisterAPIPath   = "api/v1/trickster/perses/register"
	persesUnregisterAPIPath = "api/v1/trickster/perses/unregister"

	tricksterService                 = "api/v2/akp.monitoring.v2.TricksterService/"
	registerBackendProcedure         = tricksterService + "RegisterBackend"
	unregisterBackendProcedure       = tricksterService + "UnregisterBackend"
	registerPersesBackendProcedure   = tricksterService + "RegisterPersesBackend"
	unregisterPersesBackendProcedure = tricksterService + "UnregisterPersesBackend"
)

// The v2 types follow the protojson names of akp.monitoring.v2, which differ from mona's
// json tags (clusterUid vs clusterUID); int64 fields are JSON strings in protojson.
type prometheusContextV2 struct {
	ClusterUID  string `json:"clusterUid"`
	ProjectID   string `json:"projectId,omitempty"`
	Default     bool   `json:"default,omitempty"`
	IssueToken  bool   `json:"issueToken,omitempty"`
	HubUID      string `json:"hubUid,omitempty"`
	ClientOrgID string `json:"clientOrgId,omitempty"`
}

type tlsV2 struct {
	Ca                    string `json:"ca,omitempty"`
	Cert                  string `json:"cert,omitempty"`
	Key                   string `json:"key,omitempty"`
	ServerName            string `json:"serverName,omitempty"`
	InsecureSkipTLSVerify bool   `json:"insecureSkipTlsVerify,omitempty"`
}

type prometheusV2 struct {
	URL         string           `json:"url,omitempty"`
	Service     mona.ServiceSpec `json:"service"`
	BasicAuth   mona.BasicAuth   `json:"basicAuth"`
	BearerToken string           `json:"bearerToken,omitempty"`
	TLS         tlsV2            `json:"tls"`
}

type backendRequestV2 struct {
	Context    prometheusContextV2 `json:"context"`
	Prometheus *prometheusV2       `json:"prometheus,omitempty"`
}

type registerBackendResponseV2 struct {
	GrafanaURL  string `json:"grafanaUrl"`
	BearerToken string `json:"bearerToken"`
	Datasource  string `json:"datasource"`
	FolderID    int64  `json:"folderId,string"`
}

type registerPersesBackendResponseV2 struct {
	PersesURL   string `json:"persesUrl"`
	BearerToken string `json:"bearerToken"`
	Datasource  string `json:"datasource"`
	ProjectName string `json:"projectName"`
	ProjectID   int64  `json:"projectId,string"`
	FolderName  string `json:"folderName"`
	FolderID    int64  `json:"folderId,string"`
}

func backendRequest(ctx mona.PrometheusContext, cfg *mona.PrometheusConfig) backendRequestV2 {
	req := backendRequestV2{
		Context: prometheusContextV2{
			ClusterUID:  ctx.ClusterUID,
			ProjectID:   ctx.ProjectId,
			Default:     ctx.Default,
			IssueToken:  ctx.IssueToken,
			HubUID:      ctx.HubUID,
			ClientOrgID: ctx.ClientOrgID,
		},
	}
	if cfg != nil {
		req.Prometheus = &prometheusV2{
			URL:         cfg.URL,
			Service:     cfg.Service,
			BasicAuth:   cfg.BasicAuth,
			BearerToken: cfg.BearerToken,
			TLS: tlsV2{
				Ca:                    cfg.TLS.Ca,
				Cert:                  cfg.TLS.Cert,
				Key:                   cfg.TLS.Key,
				ServerName:            cfg.TLS.ServerName,
				InsecureSkipTLSVerify: cfg.TLS.InsecureSkipTLSVerify,
			},
		}
	}
	return req
}

// call posts to the v2 procedure, and to the v1 path when the platform answers 404: a platform
// without the v2 API. A platform in IAM v2_only mode has no v1 Trickster routes.
func (c *Client) call(procedure string, v2Req any, v1Path string, v1Req any, errMethod string) (body []byte, v2 bool, err error) {
	body, err = c.post(procedure, v2Req, errMethod)
	if !apierrors.IsNotFound(err) {
		return body, true, err
	}
	body, err = c.post(v1Path, v1Req, errMethod)
	return body, false, err
}

func (c *Client) post(apiPath string, in any, errMethod string) ([]byte, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	u.Path = path.Join(u.Path, apiPath)

	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// add authorization header to the req
	if c.token != "" {
		req.Header.Add("Authorization", "Bearer "+c.token)
	}
	if klog.V(8).Enabled() {
		command, _ := http2curl.GetCurlCommand(req)
		klog.V(8).Infoln(command.String())
	}

	resp, err := c.client.Do(req)
	if err != nil {
		var ce *tls.CertificateVerificationError
		if errors.As(err, &ce) {
			klog.ErrorS(err, "UnverifiedCertificates")
			for _, cert := range ce.UnverifiedCertificates {
				klog.Errorln(string(encodeCertPEM(cert)))
			}
		}
		return nil, err
	}
	defer resp.Body.Close() // nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, apierrors.NewGenericServerResponse(
			resp.StatusCode,
			errMethod,
			schema.GroupResource{Group: openviz.GroupName, Resource: openvizapi.ResourceGrafanaDatasources},
			"",
			string(body),
			0,
			false,
		)
	}
	return body, nil
}

func (c *Client) Register(ctx mona.PrometheusContext, cfg mona.PrometheusConfig) (*GrafanaDatasourceResponse, error) {
	v1Req := struct {
		mona.PrometheusContext `json:",inline"`
		Prometheus             mona.PrometheusConfig `json:"prometheus"`
	}{
		PrometheusContext: ctx,
		Prometheus:        cfg,
	}
	body, v2, err := c.call(registerBackendProcedure, backendRequest(ctx, &cfg), registerAPIPath, v1Req, http.MethodPost)
	if err != nil {
		return nil, err
	}

	if !v2 {
		var ds GrafanaDatasourceResponse
		if err = json.Unmarshal(body, &ds); err != nil {
			return nil, err
		}
		return &ds, nil
	}

	var out registerBackendResponseV2
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &GrafanaDatasourceResponse{
		Grafana: mona.GrafanaConfig{
			URL:         out.GrafanaURL,
			BearerToken: out.BearerToken,
			Dashboard: mona.DashboardSpec{
				Datasource: out.Datasource,
				FolderID:   int(out.FolderID),
			},
		},
		GrafanaContext: mona.GrafanaContext{
			FolderID:   &out.FolderID,
			Datasource: out.Datasource,
		},
	}, nil
}

func (c *Client) RegisterPerses(ctx mona.PrometheusContext, cfg mona.PrometheusConfig) (*PersesDatasourceResponse, error) {
	v1Req := struct {
		mona.PrometheusContext `json:",inline,omitempty"`
		Prometheus             mona.PrometheusConfig `json:"prometheus"`
	}{
		PrometheusContext: ctx,
		Prometheus:        cfg,
	}
	body, v2, err := c.call(registerPersesBackendProcedure, backendRequest(ctx, &cfg), persesRegisterAPIPath, v1Req, http.MethodPost)
	if err != nil {
		return nil, err
	}

	if !v2 {
		var ds PersesDatasourceResponse
		if err = json.Unmarshal(body, &ds); err != nil {
			return nil, err
		}
		return &ds, nil
	}

	var out registerPersesBackendResponseV2
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &PersesDatasourceResponse{
		Perses: mona.PersesConfig{
			URL:         out.PersesURL,
			BearerToken: out.BearerToken,
			Dashboard: mona.PersesDashboardSpec{
				ProjectName: out.ProjectName,
				FolderName:  out.FolderName,
				Datasource:  out.Datasource,
			},
		},
		PersesContext: mona.PersesContext{
			ProjectName: out.ProjectName,
			ProjectID:   out.ProjectID,
			FolderName:  out.FolderName,
			FolderID:    out.FolderID,
			Datasource:  out.Datasource,
		},
	}, nil
}

func (c *Client) Unregister(ctx mona.PrometheusContext) error {
	_, _, err := c.call(unregisterBackendProcedure, backendRequest(ctx, nil), unregisterAPIPath, ctx, http.MethodDelete)
	return err
}

func (c *Client) UnregisterPerses(ctx mona.PrometheusContext) error {
	_, _, err := c.call(unregisterPersesBackendProcedure, backendRequest(ctx, nil), persesUnregisterAPIPath, ctx, http.MethodDelete)
	return err
}

func (c *Client) CACert() []byte {
	return c.caCert
}

func encodeCertPEM(cert *x509.Certificate) []byte {
	block := pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	}
	return pem.EncodeToMemory(&block)
}
