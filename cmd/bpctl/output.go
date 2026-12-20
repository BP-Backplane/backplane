package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// bpctlStdin 是可注入的标准输入源（bmc power --password-stdin 读取密码），
// 测试可替换。
var bpctlStdin io.Reader = os.Stdin

// apiURL joins the base URL with the given path.
func (c *cli) apiURL(path string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return c.baseURL + path
}

// doRequest issues a request with Bearer auth and returns the raw body bytes.
func (c *cli) doRequest(method, path string, body any) ([]byte, int, error) {
	return c.doRequestContext(context.Background(), method, path, body)
}

// doRequestContext issues a context-aware request with Bearer auth and returns
// the raw body bytes. Polling loops use it so cancellation and per-request
// deadlines are honored independently of the shared http.Client timeout.
func (c *cli) doRequestContext(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	return c.doRequestContextWith(ctx, c.client, method, path, body)
}

// doRequestNoRedirect issues a request that never follows redirects
// (301/302/303/307/308 are returned as-is). It shares the shared client's
// transport and timeout. BMC power dispatch uses it: on 307/308 net/http
// replays the replayable GetBody (strings.Reader) and issues a second POST,
// breaking the exactly-once power POST contract (R12-P1-02).
func (c *cli) doRequestNoRedirect(method, path string, body any) ([]byte, int, error) {
	rc := *c.client
	rc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.doRequestContextWith(context.Background(), &rc, method, path, body)
}

// doRequestContextWith issues a context-aware request through the given client.
func (c *cli) doRequestContextWith(ctx context.Context, client *http.Client, method, path string, body any) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiURL(path), rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// doStream issues a request and hands the raw response body to fn without
// buffering it first, so NDJSON can be consumed line-by-line as it arrives.
func (c *cli) doStream(method, path string, body any, fn func(io.Reader) error) (int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, c.apiURL(path), rdr)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, &httpError{status: resp.StatusCode, body: data}
	}
	return resp.StatusCode, fn(resp.Body)
}

type httpError struct {
	status int
	body   []byte
}

func (e *httpError) Error() string {
	msg := strings.TrimSpace(string(e.body))
	if msg == "" {
		msg = "HTTP " + http.StatusText(e.status)
	}
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(e.body, &env) == nil && env.Error != "" {
		msg = env.Error
	}
	return msg
}

// failExit prints a server error and returns exit code 1.
func (c *cli) failExit(status int, data []byte) int {
	msg := strings.TrimSpace(string(data))
	if msg == "" {
		msg = "HTTP " + http.StatusText(status)
	} else {
		var env struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &env) == nil && env.Error != "" {
			msg = env.Error
		}
	}
	_, _ = fmt.Fprintf(c.stderr, "error: %s (HTTP %d)\n", msg, status)
	return 1
}

// jsonWrite writes compact JSON + newline to stdout.
func (c *cli) jsonWrite(v any) error {
	enc := json.NewEncoder(c.stdout)
	return enc.Encode(v)
}

// getJSON GETs path and returns decoded body, exiting on failure.
func (c *cli) getJSON(path string, out any) int {
	data, status, err := c.doRequest(http.MethodGet, path, nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
			return 1
		}
	}
	return 0
}

// postJSON POSTs body to path and returns decoded body, exiting on failure.
func (c *cli) postJSON(path string, body, out any) int {
	data, status, err := c.doRequest(http.MethodPost, path, body)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
			return 1
		}
	}
	return 0
}

// emit writes v compactly in JSON mode, and pretty JSON otherwise.
func (c *cli) emit(v any) int {
	if c.jsonOut {
		if err := c.jsonWrite(v); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(c.stdout, string(b))
	return 0
}
