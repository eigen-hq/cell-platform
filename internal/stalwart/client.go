// Package stalwart is the platform's one adapter to the cell's own mail
// server (E-120). It speaks Stalwart's management API, JMAP with Stalwart's
// own method names, as the server's recovery admin.
package stalwart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

var (
	// ErrNotFound: no such mailbox or app password.
	ErrNotFound = errors.New("not found")
	// ErrExists: a mailbox of that name is there already.
	ErrExists = errors.New("exists already")
	// ErrNotReady: the server is not set up yet (no domain).
	ErrNotReady = errors.New("the mail server is not set up yet; try again in a minute")
)

// Client reaches the mail server's management API.
type Client struct {
	// URL is the management API's base, http://<host>:8080.
	URL string
	// Password is the recovery admin's (Secret cell-mail-admin).
	Password string
	// Domain is the cell's mail domain.
	Domain string
	HTTP   *http.Client

	// settled: the server reloaded its settings after this client's last
	// change to them. Until then every Setup reloads, also after a reload
	// that failed or a restart of the API. Only Setup uses it.
	settled bool
}

// call runs one JMAP method and decodes its result into out.
func (c *Client) call(ctx context.Context, method string, args, out any) error {
	body, err := json.Marshal(map[string]any{
		"using":       []string{"urn:ietf:params:jmap:core", "urn:stalwart:jmap"},
		"methodCalls": []any{[]any{method, args, "0"}},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/jmap/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth("admin", c.Password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("mail server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("mail server: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mail server: %s %s: %s", method, resp.Status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	var r struct {
		MethodResponses [][3]json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("mail server: %s: %w", method, err)
	}
	if len(r.MethodResponses) != 1 {
		return fmt.Errorf("mail server: %s: %d answers", method, len(r.MethodResponses))
	}
	var name string
	if err := json.Unmarshal(r.MethodResponses[0][0], &name); err != nil {
		return fmt.Errorf("mail server: %s: %w", method, err)
	}
	if name == "error" {
		var e setError
		_ = json.Unmarshal(r.MethodResponses[0][1], &e)
		return fmt.Errorf("mail server: %s: %s", method, e)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(r.MethodResponses[0][1], out)
}

type setError struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Properties  []string `json:"properties"`
}

func (e setError) String() string {
	s := e.Type
	if e.Description != "" {
		s += ": " + e.Description
	}
	if len(e.Properties) > 0 {
		s += " (" + strings.Join(e.Properties, ", ") + ")"
	}
	return s
}

func (e setError) err() error {
	switch e.Type {
	case "notFound":
		return ErrNotFound
	case "primaryKeyViolation":
		return ErrExists
	}
	return errors.New(e.String())
}

type setResult struct {
	Created      map[string]json.RawMessage `json:"created"`
	NotCreated   map[string]setError        `json:"notCreated"`
	NotUpdated   map[string]setError        `json:"notUpdated"`
	NotDestroyed map[string]setError        `json:"notDestroyed"`
}

// set runs <typ>/set and fails on any object it did not take.
func (c *Client) set(ctx context.Context, typ string, args map[string]any) (setResult, error) {
	var r setResult
	if err := c.call(ctx, "x:"+typ+"/set", args, &r); err != nil {
		return r, err
	}
	for _, m := range []map[string]setError{r.NotCreated, r.NotUpdated, r.NotDestroyed} {
		for _, e := range m {
			return r, fmt.Errorf("mail server: %s: %w", typ, e.err())
		}
	}
	return r, nil
}

// create makes one object and returns its id.
func (c *Client) create(ctx context.Context, typ string, obj map[string]any) (string, error) {
	args := map[string]any{"create": map[string]any{"n": obj}}
	r, err := c.set(ctx, typ, args)
	if err != nil {
		return "", err
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(r.Created["n"], &made); err != nil || made.ID == "" {
		return "", fmt.Errorf("mail server: %s: created without an id", typ)
	}
	return made.ID, nil
}

// list runs <typ>/get for all objects (or the given ids) into list.
func (c *Client) list(ctx context.Context, typ string, args map[string]any, list any) error {
	if args == nil {
		args = map[string]any{}
	}
	if _, ok := args["ids"]; !ok {
		args["ids"] = nil
	}
	var r struct {
		List json.RawMessage `json:"list"`
	}
	if err := c.call(ctx, "x:"+typ+"/get", args, &r); err != nil {
		return err
	}
	return json.Unmarshal(r.List, list)
}

// singleton reads the properties of a settings object such as
// SystemSettings into out.
func (c *Client) singleton(ctx context.Context, typ string, props []string, out any) error {
	var list []json.RawMessage
	if err := c.list(ctx, typ, map[string]any{"ids": []string{"singleton"}, "properties": props}, &list); err != nil {
		return err
	}
	if len(list) != 1 {
		return fmt.Errorf("mail server: %s: no settings", typ)
	}
	return json.Unmarshal(list[0], out)
}

func (c *Client) update(ctx context.Context, typ string, patch map[string]any) error {
	_, err := c.set(ctx, typ, map[string]any{"update": map[string]any{"singleton": patch}})
	return err
}

func (c *Client) action(ctx context.Context, kind string) error {
	_, err := c.set(ctx, "Action", map[string]any{"create": map[string]any{"a": map[string]any{"@type": kind}}})
	return err
}

// domainID is the id of the cell's mail domain, "" before setup made it.
func (c *Client) domainID(ctx context.Context) (string, error) {
	ds, err := c.domains(ctx)
	return ds.id(c.Domain), err
}

type domains []struct{ ID, Name string }

func (c *Client) domains(ctx context.Context) (domains, error) {
	var ds domains
	err := c.list(ctx, "Domain", map[string]any{"properties": []string{"name"}}, &ds)
	return ds, err
}

// id is the id of the domain name, "" if there is none.
func (ds domains) id(name string) string {
	for _, d := range ds {
		if strings.EqualFold(d.Name, name) {
			return d.ID
		}
	}
	return ""
}
