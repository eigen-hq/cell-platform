package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/oci"
)

// A2A push notifications (E-238). A caller keeps push configs for a run
// that has not ended, and the cell posts each new state of the run to
// their URLs. The configs live in an annotation of the task: they survive
// a restart of the API and go with the task. The run's end drops them.

// pushAnnotation holds a task's push configs as JSON.
var pushAnnotation = cellv1.GroupVersion.Group + "/a2a-push"

// maxPush is how many push configs a task keeps.
const maxPush = 5

var (
	pushID     = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,64}$`)
	pushScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~+-]{0,39}$`)
)

// pushClient posts the notifications: to public addresses only, checked on
// the address it dials (oci.SafeClient), following no redirect, for at
// most ten seconds.
var pushClient = func() *http.Client {
	c := oci.SafeClient()
	c.Timeout = 10 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}()

// pushConfig is an A2A TaskPushNotificationConfig.
type pushConfig struct {
	ID             string    `json:"id"`
	TaskID         string    `json:"taskId"`
	URL            string    `json:"url"`
	Token          string    `json:"token,omitempty"`
	Authentication *pushAuth `json:"authentication,omitempty"`
}

type pushAuth struct {
	Scheme      string `json:"scheme"`
	Credentials string `json:"credentials,omitempty"`
}

// check refuses a config the cell does not post to: a URL that is not
// https or names an address inside the cell's reach, and a token or
// credentials that do not fit a header.
func (p *pushConfig) check() error {
	if !safeURL(p.URL, true) {
		return rpcErr(rpcInvalidParams, "url: an https URL without login or fragment")
	}
	u, _ := url.Parse(p.URL)
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !oci.Public(ip) {
		return rpcErr(rpcInvalidParams, "url: %s is not a public address", ip)
	}
	token := func(s string) bool { return s == "" || len(s) <= 4096 && remoteToken.MatchString(s) }
	if !token(p.Token) {
		return rpcErr(rpcInvalidParams, "token: at most 4096 printable characters without spaces")
	}
	if a := p.Authentication; a != nil && (!pushScheme.MatchString(a.Scheme) || !token(a.Credentials)) {
		return rpcErr(rpcInvalidParams, "authentication: a scheme such as Bearer, and credentials of at most 4096 printable characters without spaces")
	}
	if p.ID != "" && !pushID.MatchString(p.ID) {
		return rpcErr(rpcInvalidParams, "id: at most 64 letters, digits and ._~-")
	}
	return nil
}

// view is p as callers read it: its token, credentials and the URL past its
// origin (where signed and catch-hook URLs carry their secret) are written,
// never read back.
func (p pushConfig) view() pushConfig {
	if u, err := url.Parse(p.URL); err == nil {
		p.URL = u.Scheme + "://" + u.Host + "/"
	}
	p.Token = ""
	if p.Authentication != nil {
		p.Authentication = &pushAuth{Scheme: p.Authentication.Scheme}
	}
	return p
}

func pushConfigs(t *cellv1.Task) ([]pushConfig, error) {
	var cs []pushConfig
	if raw := t.Annotations[pushAnnotation]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &cs); err != nil {
			return nil, fmt.Errorf("push configs of task %s: %w", t.Name, err)
		}
	}
	return cs, nil
}

// setPush changes the push configs of task name as change says, on the
// task as it is now.
func (s *Server) setPush(ctx context.Context, name string, change func(*cellv1.Task, []pushConfig) ([]pushConfig, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := s.task(ctx, name)
		if err != nil {
			return err
		}
		cs, err := pushConfigs(t)
		if err != nil {
			return err
		}
		if cs, err = change(t, cs); err != nil {
			return err
		}
		base := t.DeepCopy()
		if len(cs) == 0 {
			delete(t.Annotations, pushAnnotation)
		} else {
			data, err := json.Marshal(cs)
			if err != nil {
				return err
			}
			metav1.SetMetaDataAnnotation(&t.ObjectMeta, pushAnnotation, string(data))
		}
		return s.Kube.Patch(ctx, t, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// addPush keeps p for run n of task name, which has not ended and has room
// for it; it replaces a config with the same id. A config sent with a
// message (taken) was checked before the message was taken: it is kept
// whatever the run did since, and a run that ended meanwhile posts its end
// to it.
func (s *Server) addPush(ctx context.Context, name string, n int32, p *pushConfig, taken bool) error {
	if err := p.check(); err != nil {
		return err
	}
	p.TaskID = fmt.Sprintf("%s-%d", name, n)
	if p.ID == "" {
		p.ID = strings.ToLower(rand.Text())
	}
	return s.setPush(ctx, name, func(t *cellv1.Task, cs []pushConfig) ([]pushConfig, error) {
		if v, kept := runView(t, n); !taken && (!kept || n != t.Status.Run() || a2aEnded(v.Status.State)) {
			return nil, rpcErr(a2aUnsupported, "task %s has ended", p.TaskID)
		}
		if err := pushRoom(cs, *p); err != nil && !taken {
			return nil, err
		}
		cs = slices.DeleteFunc(cs, func(c pushConfig) bool { return c.TaskID == p.TaskID && c.ID == p.ID })
		return append(cs, *p), nil
	})
}

// pushRoom refuses config p once its run keeps maxPush others. Configs of
// runs that ended and are not yet dropped do not count.
func pushRoom(cs []pushConfig, p pushConfig) error {
	others := 0
	for _, c := range cs {
		if c.TaskID == p.TaskID && c.ID != p.ID {
			others++
		}
	}
	if others >= maxPush {
		return rpcErr(rpcInvalidParams, "task %s has %d push configs already", p.TaskID, maxPush)
	}
	return nil
}

func (s *Server) a2aPushSet(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	var p pushConfig
	if err := a2aParams(raw, &p); err != nil {
		return nil, err
	}
	t, n, err := s.a2aRun(ctx, agent, p.TaskID)
	if err != nil {
		return nil, err
	}
	if err := s.addPush(ctx, t.Name, n, &p, false); err != nil {
		return nil, err
	}
	affects(ctx, "task/"+t.Name)
	actionDetail(ctx, "CreateTaskPushNotificationConfig: "+p.TaskID+" "+p.ID)
	return p.view(), nil
}

type pushRef struct {
	TaskID string `json:"taskId"`
	ID     string `json:"id"`
}

// a2aPushes is the task of the run a call names, the call's params and the
// push configs of that run.
func (s *Server) a2aPushes(ctx context.Context, agent string, raw json.RawMessage) (*cellv1.Task, pushRef, []pushConfig, error) {
	var p pushRef
	if err := a2aParams(raw, &p); err != nil {
		return nil, p, nil, err
	}
	t, n, err := s.a2aRun(ctx, agent, p.TaskID)
	if err != nil {
		return nil, p, nil, err
	}
	p.TaskID = fmt.Sprintf("%s-%d", t.Name, n)
	cs, err := pushConfigs(t)
	return t, p, slices.DeleteFunc(cs, func(c pushConfig) bool { return c.TaskID != p.TaskID }), err
}

func (s *Server) a2aPushGet(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	_, p, cs, err := s.a2aPushes(ctx, agent, raw)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if c.ID == p.ID {
			return c.view(), nil
		}
	}
	return nil, rpcErr(a2aTaskNotFound, "task %s has no push config %q", p.TaskID, p.ID)
}

func (s *Server) a2aPushList(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	_, _, cs, err := s.a2aPushes(ctx, agent, raw)
	if err != nil {
		return nil, err
	}
	views := []pushConfig{}
	for _, c := range cs {
		views = append(views, c.view())
	}
	return map[string]any{"configs": views, "nextPageToken": ""}, nil
}

// a2aPushDelete deletes a push config; one that is gone already is no
// error.
func (s *Server) a2aPushDelete(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	t, p, _, err := s.a2aPushes(ctx, agent, raw)
	if err != nil {
		return nil, err
	}
	if err := s.setPush(ctx, t.Name, func(_ *cellv1.Task, cs []pushConfig) ([]pushConfig, error) {
		return slices.DeleteFunc(cs, func(c pushConfig) bool { return c.TaskID == p.TaskID && c.ID == p.ID }), nil
	}); err != nil {
		return nil, err
	}
	affects(ctx, "task/"+t.Name)
	actionDetail(ctx, "DeleteTaskPushNotificationConfig: "+p.TaskID+" "+p.ID)
	return map[string]any{}, nil
}

// WatchPush posts the push notifications until ctx ends. Which state went
// to which config is kept in memory: after a restart, the callers of a run
// that goes on hear its state once more.
func (s *Server) WatchPush(ctx context.Context) {
	sent := pushSent{}
	for {
		if err := s.watchPush(ctx, sent); err != nil && ctx.Err() == nil {
			s.log().Error("a2a push: watching tasks", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// watchPush posts what changed while nobody watched, then each change,
// until the watch ends.
// ponytail: one post at a time, so a slow URL holds the others up to ten
// seconds each; a worker per URL once cells have many A2A callers.
func (s *Server) watchPush(ctx context.Context, sent pushSent) error {
	var list cellv1.TaskList
	if err := s.Kube.List(ctx, &list); err != nil {
		return err
	}
	// The watch starts where the list ends, so each state comes in order.
	wi, err := s.Kube.Watch(ctx, &cellv1.TaskList{}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: list.ResourceVersion}})
	if err != nil {
		return err
	}
	defer wi.Stop()
	for i := range list.Items {
		s.push(ctx, &list.Items[i], sent)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-wi.ResultChan():
			if !ok {
				return nil
			}
			if e.Type == watch.Error {
				return apierrors.FromObject(e.Object)
			}
			t, isTask := e.Object.(*cellv1.Task)
			switch {
			case !isTask:
			case e.Type == watch.Deleted:
				delete(sent, t.Name)
			case t.Annotations[pushAnnotation] != "" || sent[t.Name] != nil:
				s.push(ctx, t, sent)
			}
		}
	}
}

// pushSent is what went where: task, then run and config id, then the
// config as it was and the state it got.
type pushSent map[string]map[string]pushed

type pushed struct {
	config pushConfig
	state  string
}

// push posts the state of each run of t that has push configs, if it is
// not the state that went to them last, and drops the configs of runs that
// ended. A config replaced under its id is a new one: it gets the state of
// the run as it was replaced, nothing from before.
func (s *Server) push(ctx context.Context, t *cellv1.Task, sent pushSent) {
	cs, err := pushConfigs(t)
	if err != nil {
		s.log().Error("a2a push: configs unread", "error", err)
		return
	}
	last, now := sent[t.Name], map[string]pushed{}
	var over []string
	for _, p := range cs {
		key := p.TaskID + " " + p.ID
		_, n, _ := runOf(p.TaskID)
		v, kept := runView(t, n)
		if kept {
			if l, ok := last[key]; !ok || l.state != v.Status.State || !reflect.DeepEqual(l.config, p) {
				if s.keptPush(ctx, t.Name, p) {
					s.deliver(ctx, p, v)
				}
			}
			// Kept also for a config that goes, in case dropping it fails.
			now[key] = pushed{p, v.Status.State}
		}
		if !kept || n != t.Status.Run() || a2aEnded(v.Status.State) {
			over = append(over, key)
		}
	}
	if len(now) == 0 {
		delete(sent, t.Name)
	} else {
		sent[t.Name] = now
	}
	if len(over) == 0 {
		return
	}
	err = s.setPush(ctx, t.Name, func(_ *cellv1.Task, cs []pushConfig) ([]pushConfig, error) {
		return slices.DeleteFunc(cs, func(p pushConfig) bool { return slices.Contains(over, p.TaskID+" "+p.ID) }), nil
	})
	if err != nil && ctx.Err() == nil {
		s.log().Error("a2a push: configs of ended runs kept", "task", t.Name, "error", err)
	}
}

// keptPush says whether task name keeps config p right now as it was when
// its state was read: a config deleted or replaced while an earlier post
// was on its way gets no state from before.
func (s *Server) keptPush(ctx context.Context, name string, p pushConfig) bool {
	t, err := s.task(ctx, name)
	if err != nil {
		if ctx.Err() == nil {
			s.log().Warn("a2a push not sent", "task", p.TaskID, "config", p.ID, "error", err)
		}
		return false
	}
	cs, err := pushConfigs(t)
	return err == nil && slices.ContainsFunc(cs, func(c pushConfig) bool { return reflect.DeepEqual(c, p) })
}

// deliver posts run v to p as an A2A StreamResponse. It is best effort: a
// post that fails is logged, not sent again. The log names neither the URL
// nor the token, as either may carry a secret.
func (s *Server) deliver(ctx context.Context, p pushConfig, v a2aTask) {
	body, err := json.Marshal(map[string]any{"task": v})
	if err != nil {
		s.log().Error("a2a push: body unwritten", "task", p.TaskID, "error", err)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL, bytes.NewReader(body))
	if err != nil {
		s.log().Warn("a2a push not sent", "task", p.TaskID, "config", p.ID, "error", "the URL does not parse")
		return
	}
	req.Header.Set("Content-Type", "application/a2a+json")
	if p.Token != "" {
		req.Header.Set("X-A2A-Notification-Token", p.Token)
	}
	if a := p.Authentication; a != nil {
		req.Header.Set("Authorization", strings.TrimSpace(a.Scheme+" "+a.Credentials))
	}
	resp, err := pushClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		s.log().Warn("a2a push not sent", "task", p.TaskID, "config", p.ID, "error", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		s.log().Warn("a2a push refused", "task", p.TaskID, "config", p.ID, "status", resp.StatusCode)
	}
}
