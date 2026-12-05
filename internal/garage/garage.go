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
	"strings"
)

// Client reaches the admin API, and the S3 API to empty a bucket.
type Client struct {
	// URL is the admin API's base, http://<host>:3903.
	URL string
	// S3URL is the S3 API's base, http://<host>:3900, in Region.
	S3URL, Region string
	HTTP          *http.Client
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

// Buckets lists the names (global aliases) of the buckets that start with
// prefix.
func (c *Client) Buckets(ctx context.Context, token, prefix string) ([]string, error) {
	var all []struct {
		GlobalAliases []string `json:"globalAliases"`
	}
	if _, err := c.call(ctx, token, "ListBuckets", nil, nil, &all); err != nil {
		return nil, err
	}
	var out []string
	for _, b := range all {
		for _, a := range b.GlobalAliases {
			if strings.HasPrefix(a, prefix) {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// DropBucket deletes bucket with its objects and the keys named after it
// (EnsureBucket's). It empties a page of objects per call and reports
// done only once the bucket is gone; a bucket that is not there is done.
func (c *Client) DropBucket(ctx context.Context, token, bucket string) (bool, error) {
	var info struct {
		ID   string `json:"id"`
		Keys []struct {
			AccessKeyID string `json:"accessKeyId"`
			Name        string `json:"name"`
		} `json:"keys"`
	}
	code, err := c.call(ctx, token, "GetBucketInfo", url.Values{"globalAlias": {bucket}}, nil, &info)
	if code == http.StatusNotFound {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var ids []string
	for _, k := range info.Keys {
		if k.Name == bucket {
			ids = append(ids, k.AccessKeyID)
		}
	}
	// A key that reaches the bucket: the app's, or a new one when an
	// earlier pass deleted it before the bucket.
	var key struct {
		AccessKeyID     string `json:"accessKeyId"`
		SecretAccessKey string `json:"secretAccessKey"`
	}
	if len(ids) > 0 {
		_, err = c.call(ctx, token, "GetKeyInfo", url.Values{"id": {ids[0]}, "showSecretKey": {"true"}}, nil, &key)
	} else if _, err = c.call(ctx, token, "CreateKey", nil, map[string]any{"name": bucket}, &key); err == nil {
		ids = append(ids, key.AccessKeyID)
		_, err = c.call(ctx, token, "AllowBucketKey", nil, map[string]any{
			"bucketId": info.ID, "accessKeyId": key.AccessKeyID,
			"permissions": map[string]bool{"read": true, "write": true, "owner": false},
		}, nil)
	}
	if err != nil {
		return false, err
	}
	if more, err := c.emptyPage(ctx, bucket, key.AccessKeyID, key.SecretAccessKey); err != nil || more {
		return false, err
	}
	if _, err := c.call(ctx, token, "CleanupIncompleteUploads", nil, map[string]any{"bucketId": info.ID, "olderThanSecs": 0}, nil); err != nil {
		return false, err
	}
	for _, id := range ids {
		if code, err := c.call(ctx, token, "DeleteKey", url.Values{"id": {id}}, map[string]any{}, nil); err != nil && code != http.StatusNotFound {
			return false, err
		}
	}
	if _, err := c.call(ctx, token, "DeleteBucket", url.Values{"id": {info.ID}}, map[string]any{}, nil); err != nil {
		return false, err
	}
	return true, nil
}
