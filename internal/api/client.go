package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kstrlai/agent/internal/config"
)

// Client talks to a running server.
type Client struct {
	Base   string
	HTTP   *http.Client
	Header http.Header // added to every request
}

func NewClient() *Client {
	// The server is local or explicitly configured; never route it via a proxy.
	return &Client{Base: config.ClientURL(), HTTP: &http.Client{Transport: &http.Transport{Proxy: nil}}, Header: http.Header{}}
}

// StatusError is a non-2xx reply.
type StatusError struct {
	Code    int
	Message string
}

func (e StatusError) Error() string { return e.Message }

// IsNotFound reports whether err is a 404 reply.
func IsNotFound(err error) bool {
	var s StatusError
	return errors.As(err, &s) && s.Code == http.StatusNotFound
}

// Send issues a request and returns the open response, or an error for a
// non-2xx status.
func (c *Client) Send(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		r = b
	default:
		j, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(j)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "corral-cli/"+config.Version)
	for h, v := range c.Header {
		req.Header[h] = v
	}
	if k := config.APIKey(); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		if e.Error == "" {
			e.Error = resp.Status
		}
		return nil, StatusError{resp.StatusCode, e.Error}
	}
	return resp, nil
}

// Do sends a request and decodes one JSON reply into out, when out is non-nil.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.Send(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Stream sends a request and calls fn for each NDJSON object in the reply.
func Stream[T any](ctx context.Context, c *Client, path string, body any, fn func(T) error) error {
	resp, err := c.Send(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for sc.Scan() {
		var e struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return fmt.Errorf("bad reply from server: %w", err)
		}
		if e.Error != "" {
			return errors.New(e.Error)
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return err
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	return sc.Err()
}

// Ping reports whether a server is answering.
func (c *Client) Ping(ctx context.Context) error {
	return c.Do(ctx, http.MethodGet, "/api/version", nil, nil)
}
