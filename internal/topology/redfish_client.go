package topology

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// redfishClient wraps HTTPS-only Redfish access with the auth chain shared by
// read-only probing (ProbeRedfish) and power control (ResetRedfishPower):
// it first attempts a Redfish session login (X-Auth-Token, required by many
// Huawei iBMC & Inspur ISBMC firmwares when BasicAuth is disabled), then falls
// back to HTTP Basic Auth, cleaning up created sessions on release.
type redfishClient struct {
	base   *url.URL
	client *http.Client

	sessionToken string
	sessionLoc   string

	// sessionAuthCode records the HTTP status of a failed session login so
	// downstream 401/403/5xx responses can be normalized to auth errors.
	sessionAuthCode int

	// releaseSession, when set, deletes the created Redfish session (best effort).
	releaseSession func()
}

// newRedfishClient builds the HTTPS-only Redfish client for a BMC address.
// Redfish requires HTTPS; plaintext downgrade is never allowed because BMC
// credentials must not travel in clear text.
func newRedfishClient(targetIP string, timeout time.Duration) (*redfishClient, error) {
	if strings.TrimSpace(targetIP) == "" {
		return nil, errors.New("请提供目标 IP 地址")
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			// Disable HTTP/2 ALPN to prevent stalls on embedded BMC web servers, keeping HTTP/1.1 Keep-Alive.
			TLSNextProto: make(map[string]func(string, *tls.Conn) http.RoundTripper),
		},
	}
	host := strings.TrimSpace(targetIP)
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		host = "[" + host + "]"
	}
	baseURL := &url.URL{Scheme: "https", Host: host}
	return &redfishClient{base: baseURL, client: client}, nil
}

// resolveRef resolves a Redfish path/Location reference against the base URL,
// forcing HTTPS so a malicious/buggy Location can never downgrade the scheme.
func (c *redfishClient) resolveRef(ref string) (string, error) {
	return resolveRedfishURL(c.base, ref)
}

// do performs a Redfish request. When useToken is true and a session token
// exists it uses X-Auth-Token, otherwise it falls back to HTTP Basic Auth.
func (c *redfishClient) do(reqCtx context.Context, username, password, method, path string, bodyPayload []byte, useToken bool) (*http.Response, error) {
	var bodyReader io.Reader
	if bodyPayload != nil {
		bodyReader = bytes.NewReader(bodyPayload)
	}
	targetURL, err := c.resolveRef(path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bodyPayload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if useToken && c.sessionToken != "" {
		req.Header.Set("X-Auth-Token", c.sessionToken)
	} else if username != "" {
		req.SetBasicAuth(username, password)
	}
	return c.client.Do(req)
}

// getJSON fetches a Redfish resource as a JSON document with a per-request timeout.
func (c *redfishClient) getJSON(ctx context.Context, username, password, path string, timeout time.Duration) (map[string]any, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do(reqCtx, username, password, http.MethodGet, path, nil, true)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return out, resp.StatusCode, nil
}

// post sends a JSON payload to a Redfish endpoint with a per-request timeout.
func (c *redfishClient) post(ctx context.Context, username, password, path string, bodyPayload []byte, timeout time.Duration) (*http.Response, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.do(reqCtx, username, password, http.MethodPost, path, bodyPayload, true)
}

// loginSession attempts a Redfish session login when credentials are provided
// (required by Inspur/Huawei/Enginetech when BasicAuth is disabled). On success
// it records the session token/location and arranges cleanup via release.
func (c *redfishClient) loginSession(ctx context.Context, username, password, rootPath string, rootDoc map[string]any) {
	if username == "" || password == "" {
		return
	}
	loginBody, _ := json.Marshal(map[string]string{
		"UserName": username,
		"Password": password,
	})
	sessionsPath := odataLink(rootDoc, "SessionService")
	if sessionsPath != "" {
		sessionsPath = strings.TrimRight(sessionsPath, "/") + "/Sessions"
	} else {
		sessionsPath = "/redfish/v1/SessionService/Sessions"
	}
	resp, err := c.post(ctx, username, password, sessionsPath, loginBody, 12*time.Second)
	if err != nil {
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.sessionToken = resp.Header.Get("X-Auth-Token")
		c.sessionLoc = resp.Header.Get("Location")
		if c.sessionLoc == "" {
			var sdoc map[string]any
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
			if json.Unmarshal(b, &sdoc) == nil {
				c.sessionLoc, _ = sdoc["@odata.id"].(string)
			}
		}
	} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.sessionAuthCode = resp.StatusCode
	}
	_ = resp.Body.Close()
	if c.sessionToken != "" && c.sessionLoc != "" {
		client := c.client
		token := c.sessionToken
		loc := c.sessionLoc
		base := c.base
		c.releaseSession = func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			delURL, uerr := resolveRedfishURL(base, loc)
			if uerr != nil {
				return
			}
			delReq, err := http.NewRequestWithContext(cleanCtx, http.MethodDelete, delURL, nil)
			if err != nil {
				return
			}
			delReq.Header.Set("X-Auth-Token", token)
			if dr, err := client.Do(delReq); err == nil {
				_ = dr.Body.Close()
			}
		}
	}
}

// release deletes the created Redfish session (best effort, safe to call twice).
func (c *redfishClient) release() {
	if c.releaseSession != nil {
		fn := c.releaseSession
		c.releaseSession = nil
		fn()
	}
}

// authFailureMessage normalizes an HTTP status into a 401/403-style auth error,
// preferring the recorded session-login failure code when the status is 5xx and
// session auth was already rejected (firmware quirk: some BMCs answer 500 for
// wrong credentials once the session login 401'd).
func (c *redfishClient) authFailureMessage(status int) string {
	code := status
	if status >= 500 && c.sessionAuthCode != 0 {
		code = c.sessionAuthCode
	}
	return formatRedfishAuthFailure(code)
}

// formatRedfishAuthFailure renders the shared Chinese auth-error message so both
// probe and power-control paths classify identically (401/403 -> BmcErrorAuth).
func formatRedfishAuthFailure(code int) string {
	return fmt.Sprintf("Redfish 认证失败 (HTTP %d)：请检查 BMC 用户名/密码", code)
}
