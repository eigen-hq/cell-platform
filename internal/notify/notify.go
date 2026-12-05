// Package notify sends the cell's warnings to channels besides mail (E-267):
// chat, push and incident services such as Slack, Teams, Discord, Telegram,
// ntfy or PagerDuty. It is the one place that knows shoutrrr (guardrail 9).
package notify

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nicholas-fedor/shoutrrr"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Secret is the Secret in cell.SystemNamespace with the cell's channels:
// one key per channel name, its value the channel's service URL. Only the
// API writes it.
const Secret = "cell-channels"

// Read gives the cell's channels, service URLs by name; none without the
// Secret.
func Read(ctx context.Context, rd client.Reader) (map[string]string, error) {
	var s corev1.Secret
	err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: Secret}, &s)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, v := range s.Data {
		out[name] = string(v)
	}
	return out, nil
}

// URL turns what an admin pasted into a channel's service URL: the webhook
// URL Slack, Discord, Google Chat, Teams (a workflow) or ntfy.sh gives,
// any other https URL as a webhook that takes JSON, or a service URL such as
// telegram://TOKEN@telegram?chats=@channel as it is.
func URL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Scheme == "http" || len(raw) > 4096 {
		return "", errors.New("an https webhook URL or a service URL such as telegram://TOKEN@telegram?chats=@channel")
	}
	if u.Scheme == "https" {
		p := strings.Split(strings.Trim(u.Path, "/"), "/")
		// Teams' workflow URLs name the port.
		switch host := u.Hostname(); {
		case host == "hooks.slack.com" && len(p) == 4 && p[0] == "services":
			raw = "slack://hook:" + strings.Join(p[1:], "-") + "@webhook"
		case (host == "discord.com" || host == "discordapp.com") && len(p) == 4 && p[0] == "api" && p[1] == "webhooks":
			raw = "discord://" + p[3] + "@" + p[2]
		case host == "chat.googleapis.com":
			raw = "googlechat" + strings.TrimPrefix(raw, "https")
		case strings.HasSuffix(host, ".powerplatform.com") || strings.HasSuffix(host, ".logic.azure.com"):
			raw = "teams://?host=" + url.QueryEscape(raw)
		case host == "ntfy.sh" && len(p) == 1 && p[0] != "":
			raw = "ntfy://ntfy.sh/" + p[0]
		default:
			// Title and message as JSON, the shape most webhooks take.
			raw = "generic+" + raw + map[bool]string{false: "?", true: "&"}[u.RawQuery != ""] + "template=json"
		}
	}
	return raw, nil
}

// Service names the service of a channel's URL, such as slack or generic.
func Service(u string) string {
	scheme, _, _ := strings.Cut(u, ":")
	scheme, _, _ = strings.Cut(scheme, "+")
	return strings.ToLower(scheme)
}

// Send sends a warning to one channel. Its error never holds the URL.
func Send(ctx context.Context, u, title, body string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	params := types.Params{}
	params.SetTitle(title)
	return shoutrrr.SendContext(ctx, u, body, &params)
}

// All sends a warning to every channel, in the order of their names. It
// returns how many took it and an error naming each that did not.
func All(ctx context.Context, channels map[string]string, title, body string) (int, error) {
	sent := 0
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(channels)) {
		if err := Send(ctx, channels[name], title, body); err != nil {
			errs = append(errs, fmt.Errorf("channel %s: %w", name, err))
			continue
		}
		sent++
	}
	return sent, errors.Join(errs...)
}
