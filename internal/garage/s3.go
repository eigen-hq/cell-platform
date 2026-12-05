package garage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" // S3 asks for Content-MD5 on DeleteObjects
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// The few S3 calls the platform makes itself: emptying a bucket before it
// is deleted, and its CORS rule. Requests are signed with AWS Signature Version 4.

// emptyPage deletes up to 1000 objects of bucket and tells whether any
// were left to delete.
func (c *Client) emptyPage(ctx context.Context, bucket, keyID, secret string) (bool, error) {
	var list struct {
		Keys []string `xml:"Contents>Key"`
	}
	if err := c.s3(ctx, http.MethodGet, bucket, url.Values{"list-type": {"2"}, "max-keys": {"1000"}}, nil, keyID, secret, &list); err != nil {
		return false, err
	}
	if len(list.Keys) == 0 {
		return false, nil
	}
	type object struct {
		Key string `xml:"Key"`
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool     `xml:"Quiet"`
		Objects []object `xml:"Object"`
	}{Quiet: true, Objects: func() []object {
		out := make([]object, len(list.Keys))
		for i, k := range list.Keys {
			out[i] = object{k}
		}
		return out
	}()})
	if err != nil {
		return false, err
	}
	var result struct {
		Errors []struct {
			Key     string `xml:"Key"`
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
	}
	if err := c.s3(ctx, http.MethodPost, bucket, url.Values{"delete": {""}}, body, keyID, secret, &result); err != nil {
		return false, err
	}
	if len(result.Errors) > 0 {
		e := result.Errors[0]
		return false, fmt.Errorf("object storage: delete %s/%s: %s %s (%d failed)", bucket, e.Key, e.Code, e.Message, len(result.Errors))
	}
	return true, nil
}

// s3 sends one signed request to the bucket and decodes the XML answer.
func (c *Client) s3(ctx context.Context, method, bucket string, query url.Values, body []byte, keyID, secret string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.S3URL+"/"+bucket+"?"+query.Encode(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		sum := md5.Sum(body)
		req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
	}
	sign(req, body, keyID, secret, c.Region, time.Now())
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("object storage: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("object storage: %s %s: %s: %s", method, bucket, resp.Status, bytes.TrimSpace(raw))
	}
	if out == nil {
		return nil
	}
	return xml.Unmarshal(raw, out)
}

// sign adds the date, the payload hash and the Authorization header of
// Signature Version 4, signing the host and every header set so far.
func sign(req *http.Request, body []byte, keyID, secret, region string, now time.Time) {
	now = now.UTC()
	date, stamp := now.Format("20060102"), now.Format("20060102T150405Z")
	payload := sha256.Sum256(body)
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(payload[:]))
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		headers[strings.ToLower(k)] = strings.TrimSpace(strings.Join(v, ","))
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canon strings.Builder
	for _, k := range names {
		canon.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	// url.Values.Encode sorts by key and escapes all but unreserved
	// characters, as the canonical query wants; S3 wants %20, not +.
	query := strings.ReplaceAll(req.URL.Query().Encode(), "+", "%20")
	req.URL.RawQuery = query
	request := strings.Join([]string{req.Method, path, query, canon.String(), signed, hex.EncodeToString(payload[:])}, "\n")
	scope := date + "/" + region + "/s3/aws4_request"
	hashed := sha256.Sum256([]byte(request))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(hashed[:])
	key := []byte("AWS4" + secret)
	for _, part := range []string{date, region, "s3", "aws4_request"} {
		key = hmacSHA256(key, part)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x",
		keyID, scope, signed, hmacSHA256(key, toSign)))
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
