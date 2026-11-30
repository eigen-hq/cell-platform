package authentik

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// The login policy lives in two objects of the identity: the second-factor
// stage of the default sign-in and the password rules that the invite, the
// password change and CreateUser check (the blueprints declare the rules).
const (
	signInSecondFactor = "default-authentication-mfa-validation"
	passwordRules      = "cell-password-rules"
)

// ErrWeakPassword is returned for a first password shorter than the rules.
var ErrWeakPassword = errors.New("the password is too short")

// LoginPolicy is how people sign in.
type LoginPolicy struct {
	// SecondFactorRequired: a person without one sets one up at the next
	// sign-in, before getting in.
	SecondFactorRequired bool `json:"secondFactorRequired"`
	// PasswordMinLength counts for every new password, not the ones set.
	PasswordMinLength int `json:"passwordMinLength"`
}

// named finds an object the blueprints declare; a missing one is a cell
// whose blueprints did not apply.
func (c *Client) named(ctx context.Context, path, name string) (map[string]any, error) {
	obj, err := c.find(ctx, path, url.Values{"name": {name}})
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("the identity has no %s %q: its blueprints did not apply", path, name)
	}
	return obj, nil
}

func (c *Client) passwordMinLength(ctx context.Context) (map[string]any, int, error) {
	rules, err := c.named(ctx, "policies/password/", passwordRules)
	if err != nil {
		return nil, 0, err
	}
	n, ok := rules["length_min"].(float64)
	if !ok {
		return nil, 0, fmt.Errorf("password rules without a length: %v", rules["length_min"])
	}
	return rules, int(n), nil
}

// pythonSpace is what Python's str.strip removes, which authentik applies
// to a password before it stores it: Go's spaces and U+001C to U+001F.
func pythonSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// checkPassword applies the length rule to a password set through the API,
// which runs no policy of the identity. authentik counts code points and
// stores the password without the spaces around it.
func (c *Client) checkPassword(ctx context.Context, password string) error {
	_, n, err := c.passwordMinLength(ctx)
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(strings.TrimFunc(password, pythonSpace)) < n {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, n)
	}
	return nil
}

// LoginPolicy reads the policy back from the identity.
func (c *Client) LoginPolicy(ctx context.Context) (LoginPolicy, error) {
	stage, err := c.named(ctx, "stages/authenticator/validate/", signInSecondFactor)
	if err != nil {
		return LoginPolicy{}, err
	}
	_, n, err := c.passwordMinLength(ctx)
	if err != nil {
		return LoginPolicy{}, err
	}
	return LoginPolicy{SecondFactorRequired: stage["not_configured_action"] != "skip", PasswordMinLength: n}, nil
}

// policyMu keeps two changes of the policy from mixing their two writes.
// ponytail: one lock per process, enough for the one API replica; more
// replicas need a lock in the identity or the platform DB.
var policyMu sync.Mutex

// SetLoginPolicy changes both. A required second factor is set up with the
// invite's own stages; without them it would lock out everyone who has
// none, so their absence changes nothing. The stage names them either way:
// that marks the policy as set, which EnsureLoginPolicy keeps.
func (c *Client) SetLoginPolicy(ctx context.Context, p LoginPolicy) (LoginPolicy, error) {
	policyMu.Lock()
	defer policyMu.Unlock()
	return c.setLoginPolicy(ctx, p)
}

func (c *Client) setLoginPolicy(ctx context.Context, p LoginPolicy) (LoginPolicy, error) {
	stage, err := c.named(ctx, "stages/authenticator/validate/", signInSecondFactor)
	if err != nil {
		return LoginPolicy{}, err
	}
	rules, _, err := c.passwordMinLength(ctx)
	if err != nil {
		return LoginPolicy{}, err
	}
	setup := []any{}
	for _, s := range [][2]string{{"stages/authenticator/totp/", "cell-invite-totp"}, {"stages/authenticator/webauthn/", "cell-invite-webauthn"}} {
		obj, err := c.named(ctx, s[0], s[1])
		if err != nil {
			return LoginPolicy{}, err
		}
		setup = append(setup, obj["pk"])
	}
	factor := map[string]any{"not_configured_action": "skip", "configuration_stages": setup}
	if p.SecondFactorRequired {
		factor["not_configured_action"] = "configure"
	}
	// authentik shows the message as it is when a password breaks a rule.
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("policies/password/%v/", rules["pk"]), map[string]any{
		"length_min": p.PasswordMinLength, "error_message": fmt.Sprintf("Use at least %d characters.", p.PasswordMinLength),
	}, nil); err != nil {
		return LoginPolicy{}, err
	}
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("stages/authenticator/validate/%v/", stage["pk"]), factor, nil); err != nil {
		return LoginPolicy{}, err
	}
	return p, nil
}

// EnsureLoginPolicy requires a second factor on a cell whose policy nobody
// has set yet: the identity's own sign-in stage names no setup stages until
// SetLoginPolicy writes them. A policy an admin set, on or off, stays.
func (c *Client) EnsureLoginPolicy(ctx context.Context) error {
	policyMu.Lock()
	defer policyMu.Unlock()
	stage, err := c.named(ctx, "stages/authenticator/validate/", signInSecondFactor)
	if err != nil {
		return err
	}
	if setup, _ := stage["configuration_stages"].([]any); len(setup) > 0 {
		return nil
	}
	_, n, err := c.passwordMinLength(ctx)
	if err != nil {
		return err
	}
	_, err = c.setLoginPolicy(ctx, LoginPolicy{SecondFactorRequired: true, PasswordMinLength: n})
	return err
}
