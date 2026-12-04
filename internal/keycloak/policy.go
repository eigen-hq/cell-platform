package keycloak

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// The login policy lives in the realm: its password policy (length(N)) and
// the step "has a second factor" of every sign-in flow (cell-*). That step
// makes the second factor optional: disabled, everyone but agents must set
// one up and use it.

// ErrWeakPassword is returned for a password shorter than the rules.
var ErrWeakPassword = errors.New("the password is too short")

// LoginPolicy is how people sign in.
type LoginPolicy struct {
	// SecondFactorRequired: a person without one sets one up at the next
	// sign-in, before getting in.
	SecondFactorRequired bool `json:"secondFactorRequired"`
	// PasswordMinLength counts for every new password, not the ones set.
	PasswordMinLength int `json:"passwordMinLength"`
}

// hasFactor is the condition "the account has a second factor".
const hasFactor = "conditional-user-configured"

var lengthRule = regexp.MustCompile(`length\((\d+)\)`)

// passwordPolicy returns the realm's password policy and its minimum length.
func (c *Client) passwordPolicy(ctx context.Context) (string, int, error) {
	var realm struct {
		PasswordPolicy string `json:"passwordPolicy"`
	}
	if err := c.do(ctx, http.MethodGet, "", nil, &realm); err != nil {
		return "", 0, err
	}
	m := lengthRule.FindStringSubmatch(realm.PasswordPolicy)
	if m == nil {
		return "", 0, fmt.Errorf("keycloak: the password policy %q has no length", realm.PasswordPolicy)
	}
	n, err := strconv.Atoi(m[1])
	return realm.PasswordPolicy, n, err
}

// signInFlows are the platform's top-level sign-in flows: the template
// ones and every app's copy.
func (c *Client) signInFlows(ctx context.Context) ([]string, error) {
	var fs []struct {
		Alias string `json:"alias"`
	}
	if err := c.do(ctx, http.MethodGet, "authentication/flows", nil, &fs); err != nil {
		return nil, err
	}
	var out []string
	for _, f := range fs {
		if strings.HasPrefix(f.Alias, "cell-") {
			out = append(out, f.Alias)
		}
	}
	return out, nil
}

// factorSteps are a flow's "has a second factor" steps, whole: an update
// of a step writes every field of it (its priority among them).
func (c *Client) factorSteps(ctx context.Context, flow string) ([]map[string]any, error) {
	var es []map[string]any
	if err := c.do(ctx, http.MethodGet, "authentication/flows/"+esc(flow)+"/executions", nil, &es); err != nil {
		return nil, err
	}
	out := es[:0]
	for _, e := range es {
		if e["providerId"] == hasFactor {
			out = append(out, e)
		}
	}
	return out, nil
}

// LoginPolicy reads the policy back from the realm.
func (c *Client) LoginPolicy(ctx context.Context) (LoginPolicy, error) {
	_, n, err := c.passwordPolicy(ctx)
	if err != nil {
		return LoginPolicy{}, err
	}
	es, err := c.factorSteps(ctx, "cell-browser")
	if err != nil {
		return LoginPolicy{}, err
	}
	if len(es) == 0 {
		return LoginPolicy{}, errors.New("keycloak: the flow cell-browser has no second-factor step")
	}
	return LoginPolicy{SecondFactorRequired: es[0]["requirement"] == "DISABLED", PasswordMinLength: n}, nil
}

// policyMu keeps two changes of the policy from mixing their writes.
// ponytail: one lock per process, enough for the one API pod.
var policyMu sync.Mutex

// SetLoginPolicy changes both.
func (c *Client) SetLoginPolicy(ctx context.Context, p LoginPolicy) (LoginPolicy, error) {
	policyMu.Lock()
	defer policyMu.Unlock()
	req := "REQUIRED"
	if p.SecondFactorRequired {
		req = "DISABLED"
	}
	flows, err := c.signInFlows(ctx)
	if err != nil {
		return LoginPolicy{}, err
	}
	for _, f := range flows {
		es, err := c.factorSteps(ctx, f)
		if err != nil {
			return LoginPolicy{}, err
		}
		for _, e := range es {
			if e["requirement"] == req {
				continue
			}
			e["requirement"] = req
			if err := c.do(ctx, http.MethodPut, "authentication/flows/"+esc(f)+"/executions", e, nil); err != nil {
				return LoginPolicy{}, err
			}
		}
	}
	policy, _, err := c.passwordPolicy(ctx)
	if err != nil {
		return LoginPolicy{}, err
	}
	policy = lengthRule.ReplaceAllString(policy, fmt.Sprintf("length(%d)", p.PasswordMinLength))
	if err := c.do(ctx, http.MethodPut, "", map[string]string{"passwordPolicy": policy}, nil); err != nil {
		return LoginPolicy{}, err
	}
	return p, nil
}
