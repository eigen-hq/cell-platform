// Package garage is the platform's one adapter to the cell's object storage
// (E-300). It speaks Garage's admin API v2 with the admin token; apps reach
// the store itself over S3 with keys of their own.
package garage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Client reaches the admin API.
type Client struct {
	// URL is the admin API's base, http://<host>:3903.
	URL  string
	HTTP *http.Client
}

// call posts body (GET when nil) to /v2/<op>?<query> and decodes the answer
// into out. It returns the HTTP status; an error status is an error too.
func (c *Client) call(ctx context.Context, token, op string, query url.Values, body, out any) (int, error) {
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		method, rd = http.MethodPost, bytes.NewReader(raw)
	}
	u := c.URL + "/v2/" + op
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("object storage: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("object storage: %s: %s: %s", op, resp.Status, bytes.TrimSpace(raw))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

// EnsureBucket makes bucket and the key keyID with secret, once each, and
// lets the key read and write that bucket; a key made for another bucket
// is refused. The key gets no other bucket
// and may create none; it is not the bucket's owner (no CORS, website or
// deletion). The caller keeps the key: a key Garage deleted never comes
// back under its id.
func (c *Client) EnsureBucket(ctx context.Context, token, bucket, keyID, secret string) error {
	var info struct {
		ID string `json:"id"`
	}
	code, err := c.call(ctx, token, "GetBucketInfo", url.Values{"globalAlias": {bucket}}, nil, &info)
	if code == http.StatusNotFound {
		_, err = c.call(ctx, token, "CreateBucket", nil, map[string]any{"globalAlias": bucket}, &info)
	}
	if err != nil {
		return err
	}
	// A key of another name is not this bucket's: its holder could read
	// the bucket once allowed.
	var key struct {
		Name string `json:"name"`
	}
	code, err = c.call(ctx, token, "GetKeyInfo", url.Values{"id": {keyID}}, nil, &key)
	if code == http.StatusNotFound {
		_, err = c.call(ctx, token, "ImportKey", nil, map[string]any{"accessKeyId": keyID, "secretAccessKey": secret, "name": bucket}, &key)
	}
	if err != nil {
		return err
	}
	if key.Name != bucket {
		return fmt.Errorf("object storage: key %s belongs to %q, not to bucket %s", keyID, key.Name, bucket)
	}
	_, err = c.call(ctx, token, "AllowBucketKey", nil, map[string]any{
		"bucketId": info.ID, "accessKeyId": keyID,
		"permissions": map[string]bool{"read": true, "write": true, "owner": false},
	}, nil)
	return err
}

// Snapshot copies the metadata database of every node next to it, the
// point a newer version's start migrates from (Garage keeps the two
// newest).
func (c *Client) Snapshot(ctx context.Context, token string) error {
	_, err := c.call(ctx, token, "CreateMetadataSnapshot", url.Values{"node": {"*"}}, map[string]any{}, nil)
	return err
}
