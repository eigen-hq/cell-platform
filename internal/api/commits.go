package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/authentik"
	"github.com/eigen-hq/eigen-platform/internal/oci"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// gitClient asks repositories for their commits: public addresses only.
var gitClient = oci.SafeClient()

// commitID is a full commit: a ref that is one never moves.
var commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// WatchCommits runs a repository's deploy again when its branch or tag
// names a new commit (E-195), every interval until ctx ends: a personal
// app updates itself, a company app's update waits for an admin. An app
// that is gone stays gone.
// The starter's account and right are checked again: a locked account or
// one that may no longer start the deploy updates nothing.
// ponytail: asks every repository each round; a webhook when there are
// many.
func (s *Server) WatchCommits(ctx context.Context, every time.Duration) {
	for {
		if err := s.watchCommits(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("watching repositories for new commits", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (s *Server) watchCommits(ctx context.Context) error {
	var list cellv1.DeployList
	if err := s.Kube.List(ctx, &list); err != nil {
		return err
	}
	byName, followed := map[string]*cellv1.Deploy{}, map[string]bool{}
	for i := range list.Items {
		d := &list.Items[i]
		byName[d.Name] = d
		if d.Spec.Start != nil && d.Spec.Start.Follows != "" {
			followed[d.Spec.Start.Follows] = true
		}
	}
	var errs []error
	var people map[string]authentik.User
	for i := range list.Items {
		d := &list.Items[i]
		in, st := d.Spec.Input, d.Status.Stage
		if in.Kind != "git" || d.Spec.Start == nil || followed[d.Name] || d.Spec.Cancelled ||
			st != cellv1.DeployReady && st != cellv1.DeployFailed || commitID.MatchString(in.Ref) {
			continue
		}
		known := lastCommit(d, byName)
		// A run that failed before it read its commit, as when the
		// repository did not answer, tries again an hour after it began.
		if known == "" || (d.Status.Source == nil || d.Status.Source.Commit == "") && s.now().Sub(d.CreationTimestamp.Time) < time.Hour {
			continue
		}
		commit, err := remoteCommit(ctx, in.URL, in.Ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("deploy %s: %w", d.Name, err))
			continue
		}
		if commit == "" || commit == known {
			continue
		}
		if people == nil {
			all, err := s.Identity.ListUsers(ctx)
			if err != nil {
				return errors.Join(append(errs, err)...)
			}
			people = map[string]authentik.User{}
			for _, u := range all {
				people[u.UID] = u
			}
		}
		if u, ok := people[d.Spec.Start.ByID]; !ok || !u.Active ||
			s.mayStartPersonal(&Caller{Username: u.Username, Role: RoleOf(u.Groups)}, d.Spec.Start.Mode) != nil {
			continue
		}
		start, err := s.followUp(ctx, d, people[d.Spec.Start.ByID].Username, d.Spec.Start.ByID)
		var refused *Error
		switch {
		case errors.As(err, &refused) && refused.Status < 500:
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("deploy %s: %w", d.Name, err))
			continue
		case start.AppUID == "":
			continue
		}
		next := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: followName(d)}, Spec: cellv1.DeploySpec{
			Input: in, Start: start, Requester: cellv1.Requester{Kind: "Operator", Name: "commit watch"}}}
		// The run is on the record before it starts, also one that fails
		// before its change; the record ends with whether it started.
		var id int64
		if s.Actions != nil {
			if id, err = s.Actions.StartAction(ctx, store.Action{ActorKind: store.ByOperator, Actor: operator, Action: "redeploy",
				Targets: []string{"app/" + start.Name, "deploy/" + next.Name}, StartedAt: s.now().UTC()}); err != nil {
				errs = append(errs, fmt.Errorf("deploy %s again: %w", d.Name, err))
				continue
			}
		}
		err = s.Kube.Create(ctx, next)
		if s.Actions != nil {
			outcome, detail := store.Succeeded, "commit "+commit
			if err != nil {
				outcome, detail = store.Failed, "commit "+commit+": not started"
			}
			if err := s.Actions.EndAction(ctx, id, s.now().UTC(), outcome, detail, nil); err != nil {
				errs = append(errs, fmt.Errorf("deploy %s again: %w", d.Name, err))
			}
		}
		if apierrors.IsAlreadyExists(err) {
			// Someone ran it again since: that one follows it.
			continue
		} else if err != nil {
			errs = append(errs, fmt.Errorf("deploy %s again: %w", d.Name, err))
			continue
		}
		s.log().Info("a new commit runs a deploy again", "deploy", next.Name, "follows", d.Name, "commit", commit)
	}
	return errors.Join(errs...)
}

// lastCommit is the commit d read, else that of the deploy it follows,
// back to one that read a commit; "" when none did.
func lastCommit(d *cellv1.Deploy, byName map[string]*cellv1.Deploy) string {
	for range len(byName) {
		if d.Status.Source != nil && d.Status.Source.Commit != "" {
			return d.Status.Source.Commit
		}
		if d = byName[d.Spec.Start.Follows]; d == nil || d.Spec.Start == nil {
			return ""
		}
	}
	return ""
}

// maxRefs is the most of a repository's ref list read.
const maxRefs = 8 << 20

// remoteCommit is the commit ref names in the public repository at url,
// read from its ref list over smart HTTP; "" when it names none. ref
// resolves as git fetch resolves it; empty is HEAD, and a tag is the
// commit it points to.
func remoteCommit(ctx context.Context, url, ref string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(url, "/")+"/info/refs?service=git-upload-pack", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "git/2 (cell)")
	res, err := gitClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, res.Status)
	}
	refs, err := readRefs(bufio.NewReader(io.LimitReader(res.Body, maxRefs)))
	if err != nil {
		return "", fmt.Errorf("%s: %w", url, err)
	}
	names := []string{"HEAD"}
	if ref != "" {
		names = []string{ref, "refs/" + ref, "refs/tags/" + ref, "refs/heads/" + ref}
	}
	for _, n := range names {
		if c := refs[n+"^{}"]; c != "" {
			return c, nil
		}
		if c := refs[n]; c != "" {
			return c, nil
		}
	}
	return "", nil
}

// readRefs reads a smart HTTP ref advertisement: name to commit.
func readRefs(r *bufio.Reader) (map[string]string, error) {
	refs := map[string]string{}
	first := true
	for {
		var size [4]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			if errors.Is(err, io.EOF) && !first {
				return refs, nil
			}
			return nil, fmt.Errorf("not a Git ref list: %w", err)
		}
		n, err := strconv.ParseUint(string(size[:]), 16, 16)
		if err != nil || n != 0 && n < 4 {
			return nil, fmt.Errorf("not a Git ref list")
		}
		if n == 0 {
			continue
		}
		line := make([]byte, n-4)
		if _, err := io.ReadFull(r, line); err != nil {
			return nil, fmt.Errorf("not a Git ref list: %w", err)
		}
		text := strings.TrimSuffix(string(line), "\n")
		if first {
			first = false
			if text != "# service=git-upload-pack" {
				return nil, fmt.Errorf("not a Git ref list")
			}
			continue
		}
		text, _, _ = strings.Cut(text, "\x00")
		id, name, ok := strings.Cut(text, " ")
		if ok && commitID.MatchString(id) {
			refs[name] = id
		}
	}
}
