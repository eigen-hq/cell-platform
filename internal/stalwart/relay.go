package stalwart

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
)

// Relay is the admin's outside mail server (E-79): while the cell sends its
// own mail through it, apps' mail goes there too (E-341). The server keeps
// the password in its store, which shows it masked, so the route's
// description carries a hash of it to tell a new one.
type Relay struct {
	Host     string
	Port     int
	Username string
	Password string
	// TLS from the start (465); false: STARTTLS.
	TLS bool
}

// relayRoute names the route to the relay.
const relayRoute = "provider"

// SetRelay sets the relay for apps' mail, nil for none; the next Setup
// takes it.
func (c *Client) SetRelay(r *Relay) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.relay = r
}

// strategy picks the route of each recipient: local mail stays, mail that
// came in on the apps' port goes to the relay while there is one, the rest
// to the receivers' MX.
func strategy(relay bool) map[string]any {
	match := map[string]any{"0": map[string]any{"if": "is_local_domain(rcpt_domain)", "then": "'local'"}}
	if relay {
		match["1"] = map[string]any{"if": fmt.Sprintf("received_via_port == %d", AppsPort), "then": "'" + relayRoute + "'"}
	}
	return map[string]any{"match": match, "else": "'mx'"}
}

// ensureRelay keeps the route to the relay and the strategy that uses it as
// SetRelay says; it marks the settings for a reload when it changes them.
func (c *Client) ensureRelay(ctx context.Context) error {
	c.mu.Lock()
	r := c.relay
	c.mu.Unlock()
	var routes []map[string]any
	if err := c.list(ctx, "MtaRoute", nil, &routes); err != nil {
		return err
	}
	var id string
	var cur map[string]any
	for _, x := range routes {
		if x["name"] == relayRoute {
			id, _ = x["id"].(string)
			cur = x
		}
	}
	var want map[string]any
	if r != nil {
		sum := sha256.Sum256([]byte(r.Username + "\x00" + r.Password))
		want = map[string]any{"@type": "Relay", "name": relayRoute, "host": r.Host, "port": r.Port, "implicitTls": r.TLS,
			"description": "The admin's mail server, login " + hex.EncodeToString(sum[:6])}
		if r.Username != "" {
			want["auth"] = map[string]any{"@type": "Basic", "username": r.Username,
				"secret": map[string]any{"@type": "Value", "secret": r.Password}}
		}
	}
	// The route goes before the strategy names it, and after it no longer
	// does.
	if want != nil && !sameRoute(cur, want) {
		if id == "" {
			if _, err := c.create(ctx, "MtaRoute", want); err != nil {
				return err
			}
		} else if _, err := c.set(ctx, "MtaRoute", map[string]any{"update": map[string]any{id: want}}); err != nil {
			return err
		}
		c.settled = false
	}
	var st map[string]any
	if err := c.singleton(ctx, "MtaOutboundStrategy", []string{"route"}, &st); err != nil {
		return err
	}
	if s := strategy(r != nil); !sameJSON(st["route"], s) {
		if err := c.update(ctx, "MtaOutboundStrategy", map[string]any{"route": s}); err != nil {
			return err
		}
		c.settled = false
	}
	if want == nil && id != "" {
		if _, err := c.set(ctx, "MtaRoute", map[string]any{"destroy": []string{id}}); err != nil {
			return err
		}
		c.settled = false
	}
	return nil
}

// sameRoute is whether the server's route has every field of want, the
// masked password aside: the description tells a new one.
func sameRoute(cur, want map[string]any) bool {
	if cur == nil {
		return false
	}
	for k, v := range want {
		if k == "auth" {
			a, _ := cur["auth"].(map[string]any)
			if a == nil || a["username"] != v.(map[string]any)["username"] {
				return false
			}
			continue
		}
		if !sameJSON(cur[k], v) {
			return false
		}
	}
	_, auth := want["auth"]
	return auth || cur["auth"] == nil
}

// sameJSON compares a value as the server gave it with one of ours.
func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var u, v any
	_ = json.Unmarshal(x, &u)
	_ = json.Unmarshal(y, &v)
	return reflect.DeepEqual(u, v)
}
