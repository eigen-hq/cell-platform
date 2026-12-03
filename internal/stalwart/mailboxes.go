package stalwart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"time"
)

// Mailbox is one person's mailbox on the cell's domain.
type Mailbox struct {
	Name        string     `json:"name"`
	Address     string     `json:"address"`
	Description string     `json:"description"`
	Created     time.Time  `json:"created"`
	Used        int64      `json:"used"`
	Passwords   []Password `json:"passwords"`
	// Owner is the fixed id of the person a mailbox made by upstream's image
	// was kept for (externalId, which our build refuses, E-208); empty on
	// ours.
	Owner string `json:"-"`
}

// Password is an app password a mail client logs in with. Its secret is
// shown only when it is made.
type Password struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Created     time.Time `json:"created"`
}

type account struct {
	ID          string    `json:"id"`
	Type        string    `json:"@type"`
	Name        string    `json:"name"`
	DomainID    string    `json:"domainId"`
	Description string    `json:"description"`
	Created     time.Time `json:"createdAt"`
	Used        int64     `json:"usedDiskQuota"`
	Address     string    `json:"emailAddress"`
	ExternalID  *string   `json:"externalId"`
	Credentials map[string]struct {
		ID          string    `json:"credentialId"`
		Type        string    `json:"@type"`
		Description string    `json:"description"`
		Created     time.Time `json:"createdAt"`
	} `json:"credentials"`
}

func (a account) mailbox() Mailbox {
	m := Mailbox{Name: a.Name, Address: a.Address, Description: a.Description, Created: a.Created, Used: a.Used, Passwords: []Password{}}
	if a.ExternalID != nil {
		m.Owner = *a.ExternalID
	}
	for _, c := range a.Credentials {
		if c.Type == "AppPassword" {
			m.Passwords = append(m.Passwords, Password{ID: c.ID, Description: c.Description, Created: c.Created})
		}
	}
	sort.Slice(m.Passwords, func(i, j int) bool { return m.Passwords[i].Created.Before(m.Passwords[j].Created) })
	return m
}

// accounts are the people's accounts on the cell's domain.
func (c *Client) accounts(ctx context.Context) ([]account, error) {
	domain, err := c.domainID(ctx)
	if err != nil || domain == "" {
		return nil, err
	}
	var all []account
	if err := c.list(ctx, "Account", nil, &all); err != nil {
		return nil, err
	}
	var out []account
	for _, a := range all {
		if a.Type == "User" && a.DomainID == domain {
			out = append(out, a)
		}
	}
	return out, nil
}

func (c *Client) account(ctx context.Context, name string) (account, error) {
	as, err := c.accounts(ctx)
	if err != nil {
		return account{}, err
	}
	for _, a := range as {
		if a.Name == name {
			return a, nil
		}
	}
	return account{}, ErrNotFound
}

// List returns the mailboxes by name.
func (c *Client) List(ctx context.Context) ([]Mailbox, error) {
	as, err := c.accounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Mailbox, 0, len(as))
	for _, a := range as {
		out = append(out, a.mailbox())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Create makes the mailbox <name>@<domain>; description is the person's
// name. It has no password until AddPassword.
func (c *Client) Create(ctx context.Context, name, description string) (Mailbox, error) {
	domain, err := c.domainID(ctx)
	if err != nil {
		return Mailbox{}, err
	}
	if domain == "" {
		return Mailbox{}, ErrNotReady
	}
	id, err := c.create(ctx, "Account", map[string]any{"@type": "User", "name": name, "domainId": domain, "description": description})
	if err != nil {
		return Mailbox{}, err
	}
	a, err := c.account(ctx, name)
	if err != nil {
		// The caller cannot note a mailbox it never saw: take it back.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, rerr := c.set(ctx, "Account", map[string]any{"destroy": []string{id}}); rerr != nil {
			err = fmt.Errorf("%w; the new mailbox stays: %v", err, rerr)
		}
		return Mailbox{}, err
	}
	return a.mailbox(), nil
}

// Remove deletes the mailbox and the mail in it.
func (c *Client) Remove(ctx context.Context, name string) error {
	a, err := c.account(ctx, name)
	if err != nil {
		return err
	}
	_, err = c.set(ctx, "Account", map[string]any{"destroy": []string{a.ID}})
	return err
}

// AddPassword makes an app password for the mailbox and returns its secret,
// which the server shows only this once.
func (c *Client) AddPassword(ctx context.Context, name, description string) (Password, string, error) {
	a, err := c.account(ctx, name)
	if err != nil {
		return Password{}, "", err
	}
	r, err := c.set(ctx, "AppPassword", map[string]any{"accountId": a.ID, "create": map[string]any{"p": map[string]any{"description": description}}})
	if err != nil {
		return Password{}, "", err
	}
	var made struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(r.Created["p"], &made); err != nil || made.ID == "" || made.Secret == "" {
		return Password{}, "", errors.New("mail server: AppPassword: created without an id or secret")
	}
	return Password{ID: made.ID, Description: description, Created: time.Now().UTC().Truncate(time.Second)}, made.Secret, nil
}

// RemovePassword takes one app password away.
func (c *Client) RemovePassword(ctx context.Context, name, id string) error {
	a, err := c.account(ctx, name)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(a.mailbox().Passwords, func(p Password) bool { return p.ID == id }) {
		return ErrNotFound
	}
	_, err = c.set(ctx, "AppPassword", map[string]any{"accountId": a.ID, "destroy": []string{id}})
	return err
}

// RevokePasswords takes all app passwords of the mailboxes names away, so
// no mail client gets in; the mail stays. A name without a mailbox has
// nothing to revoke. It reads the accounts once for all names and revokes
// at most revokeAtOnce mailboxes at a time, so a mailbox that does not
// answer holds up only its own slot. It returns the names it could not
// revoke, each with its error.
func (c *Client) RevokePasswords(ctx context.Context, names ...string) map[string]error {
	failed := map[string]error{}
	as, err := c.accounts(ctx)
	if err != nil {
		for _, name := range names {
			failed[name] = err
		}
		return failed
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		slot = make(chan struct{}, revokeAtOnce)
	)
	// A new order each call: mailboxes that do not answer cannot keep the
	// same others from a slot call after call.
	names = slices.Clone(names)
	rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	for _, name := range names {
		i := slices.IndexFunc(as, func(a account) bool { return a.Name == name })
		if i < 0 {
			continue
		}
		ids := []string{}
		for _, p := range as[i].mailbox().Passwords {
			ids = append(ids, p.ID)
		}
		if len(ids) == 0 {
			continue
		}
		slot <- struct{}{}
		wg.Go(func() {
			defer func() { <-slot }()
			if _, err := c.set(ctx, "AppPassword", map[string]any{"accountId": as[i].ID, "destroy": ids}); err != nil {
				mu.Lock()
				defer mu.Unlock()
				failed[name] = fmt.Errorf("revoking the mail passwords of %s: %w", name, err)
			}
		})
	}
	wg.Wait()
	return failed
}

// revokeAtOnce is how many mailboxes RevokePasswords revokes at a time.
const revokeAtOnce = 4
