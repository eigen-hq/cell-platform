package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// What applied itself goes to IT once a day, each change once; a quiet
// cell mails nothing (E-237).
func TestSummary(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	change := func(name, by string, ended time.Duration) *cellv1.ChangeRequest {
		at := metav1.NewTime(now.Add(-ended))
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: "wiki", Action: "restart", Task: "t-1", Reason: "It\n\nhung.",
				Requester: cellv1.Requester{Kind: "Agent", Name: "ops"}, Approval: cellv1.Approval{Decision: "Approved", By: by}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, FinishedAt: &at}}
	}
	m := cell.Mail{Host: "smtp.example.com", Port: 587, From: "cell@example.com"}
	c := fakeClient(k8s.Scheme(), change("recent", cellv1.PolicyAutonomy, time.Hour), change("decided", "admin-user", 30*time.Hour),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-config"}, Data: map[string]string{"domain": "cell.example.com"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-mail"}, Data: m.Data()})
	var bodies []string
	s := &Summary{Client: c, Reader: c,
		Recipients: func(context.Context) ([]string, error) { return []string{"it@example.com"}, nil },
		Send: func(_ context.Context, _ cell.Mail, _ []string, _, body string) error {
			bodies = append(bodies, body)
			return nil
		}}
	if err := s.Summarize(ctx, now); err != nil || len(bodies) != 0 {
		t.Fatalf("with the oldest an hour old: %v %v", err, bodies)
	}
	if err := c.Create(ctx, change("old", cellv1.PolicyAutonomy, 25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Summarize(ctx, now); err != nil || len(bodies) != 1 {
		t.Fatalf("with one a day old: %v %v", err, bodies)
	}
	if b := bodies[0]; !strings.Contains(b, "these 2 changes") || !strings.Contains(b, "restart of wiki by agent ops (task t-1), succeeded. It hung.") ||
		!strings.Contains(b, "https://console.cell.example.com/apps/wiki") {
		t.Errorf("summary: %s", b)
	}
	for _, name := range []string{"recent", "old"} {
		var cr cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &cr); err != nil || cr.Annotations[SummarizedAnnotation] == "" {
			t.Errorf("%s not marked: %v %v", name, cr.Annotations, err)
		}
	}
	if err := s.Summarize(ctx, now.Add(48*time.Hour)); err != nil || len(bodies) != 1 {
		t.Errorf("listed again: %v %v", err, bodies)
	}
}
