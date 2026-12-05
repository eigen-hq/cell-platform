package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// fakeBuckets plays Garage's admin API: bucket -> key id.
type fakeBuckets struct {
	mu        sync.Mutex
	buckets   map[string]string
	origins   map[string][]string
	snapshots int
	ensured   int
}

var store = &fakeBuckets{buckets: map[string]string{}}

func (f *fakeBuckets) EnsureBucket(_ context.Context, token, bucket, keyID, secret string, origins []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if token == "" || !strings.HasPrefix(keyID, "GK") || len(secret) != 64 {
		return fmt.Errorf("bad call: token %q, key %q", token, keyID)
	}
	f.buckets[bucket] = keyID
	f.ensured++
	if f.origins == nil {
		f.origins = map[string][]string{}
	}
	f.origins[bucket] = origins
	return nil
}

func (f *fakeBuckets) cors(bucket string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.origins[bucket]
}

func (f *fakeBuckets) Snapshot(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshots++
	return nil
}

func (f *fakeBuckets) Buckets(_ context.Context, _ string, prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for b := range f.buckets {
		if strings.HasPrefix(b, prefix) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (f *fakeBuckets) DropBucket(_ context.Context, _ string, bucket string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.buckets, bucket)
	return true, nil
}

func (f *fakeBuckets) key(bucket string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buckets[bucket]
}

// An app with needs.bucket starts the cell's object storage, gets a bucket
// and a key of its own, and its backup and restore carry the bucket's
// objects through rclone.
func TestBucketApp(t *testing.T) {
	ctx := context.Background()
	ns := "app-pail"
	app := &cellv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "pail"},
		Spec: cellv1.AppSpec{
			Version: "1", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/pail",
				Env: []corev1.EnvVar{{Name: "S3_BUCKET", Value: "{{ .bucket.name }}"}, {Name: "S3_ENDPOINT", Value: "{{ .bucket.url }}"}}}},
			Needs:  cellv1.Needs{Bucket: true},
			Access: cellv1.Access{Subdomain: "pail", Port: 80, Auth: cellv1.Auth{Mode: "none"}},
			Backup: cellv1.BackupPolicy{Schedule: "none"},
		},
	}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, app)
	// The block starts with the first app that needs it, and the app waits.
	var block appsv1.Deployment
	eventually(t, func() error { return k8s.Get(ctx, system(bucketBlock), &block) })
	if img := block.Spec.Template.Spec.Containers[0].Image; img != "garage:test" {
		t.Errorf("block image %s", img)
	}
	var sys corev1.Secret
	if err := k8s.Get(ctx, system(bucketBlock), &sys); err != nil || len(sys.Data["rpcSecret"]) != 64 || len(sys.Data["adminToken"]) == 0 {
		t.Fatalf("block secret %v: %v", sys.Data, err)
	}
	if a := phase(t, "pail", cellv1.PhaseInstalling); !strings.Contains(fmt.Sprint(a.Status.Conditions), "starting the object storage") {
		t.Errorf("the app does not say it waits for the object storage: %+v", a.Status.Conditions)
	}
	// The Deployment controller: the block runs (again after the operator
	// notes the image that ran, which moves its generation).
	var key corev1.Secret
	eventually(t, func() error {
		var d appsv1.Deployment
		if err := k8s.Get(ctx, system(bucketBlock), &d); err != nil {
			return err
		}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		if err := k8s.Status().Update(ctx, &d); err != nil {
			return err
		}
		return k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: bucketSecret}, &key)
	})
	bucket := string(key.Data["bucket"])
	if !strings.HasPrefix(bucket, "app-pail-") {
		t.Errorf("bucket %q", bucket)
	}
	eventually(t, func() error {
		if store.key(bucket) != string(key.Data["accessKeyId"]) {
			return fmt.Errorf("bucket %s not made with the app's key", bucket)
		}
		return nil
	})
	d := kubelet(t, ns, "pail")
	env := d.Spec.Template.Spec.Containers[0].Env
	if !slices.Contains(env, corev1.EnvVar{Name: "S3_BUCKET", Value: bucket}) || !slices.Contains(env, corev1.EnvVar{Name: "S3_ENDPOINT", Value: bucketURL}) {
		t.Errorf("app env %v", env)
	}
	healthy.Store("pail", true)
	issued(t, "pail", "pail.cell.localhost")
	phase(t, "pail", cellv1.PhaseReady)

	// A public bucket opens s3.<domain> and lets the app's pages reach it;
	// closed again once no app asks for it (E-305).
	public := func(on bool) {
		t.Helper()
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKey{Name: "pail"}, &a); err != nil {
				return err
			}
			a.Spec.Needs.BucketPublic = on
			a.Spec.Source.Image.Env = append(a.Spec.Source.Image.Env[:2], corev1.EnvVar{Name: "S3_PUBLIC", Value: "{{ .bucket.publicUrl }}"})
			if !on {
				a.Spec.Source.Image.Env = a.Spec.Source.Image.Env[:2]
			}
			return k8s.Update(ctx, &a)
		})
	}
	public(true)
	var ing networkingv1.Ingress
	eventually(t, func() error {
		if err := k8s.Get(ctx, system(bucketBlock), &ing); err != nil {
			return err
		}
		if c := store.cors(bucket); !slices.Equal(c, []string{"https://pail.cell.localhost"}) {
			return fmt.Errorf("cors %v", c)
		}
		return nil
	})
	if r := ing.Spec.Rules; len(r) != 1 || r[0].Host != "s3.cell.localhost" || len(r[0].HTTP.Paths) != 1 ||
		r[0].HTTP.Paths[0].Path != "/"+bucket || r[0].HTTP.Paths[0].Backend.Service.Name != bucketBlock {
		t.Errorf("ingress rules %+v", r)
	}
	eventually(t, func() error {
		if env := kubelet(t, ns, "pail").Spec.Template.Spec.Containers[0].Env; !slices.Contains(env, corev1.EnvVar{Name: "S3_PUBLIC", Value: "https://s3.cell.localhost"}) {
			return fmt.Errorf("app env %v", env)
		}
		return nil
	})
	public(false)
	eventually(t, func() error {
		if err := k8s.Get(ctx, system(bucketBlock), &ing); !apierrors.IsNotFound(err) {
			return fmt.Errorf("ingress still there: %v", err)
		}
		if c := store.cors(bucket); len(c) != 0 {
			return fmt.Errorf("cors %v", c)
		}
		return nil
	})

	// Backup: rclone copies the bucket into the snapshot first.
	if err := k8s.Create(ctx, &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "pail-b1"}, Spec: cellv1.BackupSpec{App: "pail"}}); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("backup", "pail-b1")}, &job)
	})
	init := job.Spec.Template.Spec.InitContainers
	if len(init) != 1 || init[0].Image != "rclone:test" || strings.Join(init[0].Args, " ") != "sync bucket:$(BUCKET) "+bucketStage {
		t.Fatalf("backup init containers %+v", init)
	}
	raw, _ := json.Marshal([]map[string]any{{"id": "snap-p", "tags": []string{"backup=pail-b1", "claims=recorded", "bucket=recorded"}}})
	completeJob(t, ns, jobName("backup", "pail-b1"), string(raw))
	var b cellv1.Backup
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "pail-b1"}, &b); err != nil {
			return err
		}
		if b.Status.Phase != cellv1.RunCompleted {
			return fmt.Errorf("backup %s %s", b.Status.Phase, b.Status.Message)
		}
		return nil
	})
	if !b.Status.Bucket || !strings.Contains(b.Status.Message, "bucket") {
		t.Errorf("backup status %+v", b.Status)
	}

	// Restore: restic fills the stage, then rclone makes the bucket match.
	if err := k8s.Create(ctx, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "pail-r1"}, Spec: cellv1.RestoreSpec{App: "pail", Backup: "pail-b1"}}); err != nil {
		t.Fatal(err)
	}
	snapshotFound(t, ns, "pail-r1")
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("restore", "pail-r1")}, &job)
	})
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != "restic" || len(spec.Containers) != 1 ||
		strings.Join(spec.Containers[0].Args, " ") != "sync "+bucketStage+" bucket:$(BUCKET)" {
		t.Fatalf("restore job init %+v, containers %+v", spec.InitContainers, spec.Containers)
	}
	completeJob(t, ns, jobName("restore", "pail-r1"), "")
	restorePhase(t, "pail-r1", cellv1.RunCompleted)
}

// A Secret edited in the app's namespace never reaches another app's
// bucket: the name must be of the app's own form.
func TestBucketNameIsTheApps(t *testing.T) {
	ctx := context.Background()
	BucketImage = "garage:test"
	block := bucketDeployment(BucketImage, "", "")
	block.Generation = 1
	block.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	f := &fakeBuckets{buckets: map[string]string{}}
	for _, name := range []string{"app-foo-bar-abc123", "app-other-abc123", "app-foo-abc12", "app-foo-ABC123"} {
		sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-foo", Name: bucketSecret},
			Data: map[string][]byte{"bucket": []byte(name), "accessKeyId": []byte("GK" + strings.Repeat("0", 24)), "secretAccessKey": []byte(strings.Repeat("0", 64))}}
		r := &AppReconciler{Client: fakeClient(k8s.Scheme(), block.DeepCopy(), sec), Buckets: f}
		if _, _, err := r.ensureBucket(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "foo"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Bucket: true}}}, cell.Config{}, nil); err == nil {
			t.Errorf("bucket %q was taken for app foo", name)
		}
	}
	if len(f.buckets) != 0 {
		t.Errorf("buckets touched: %v", f.buckets)
	}
}

// Garage's admin API is asked once while nothing changes, again when the
// app's origins change or the resync is due.
func TestBucketEnsuredOnce(t *testing.T) {
	ctx := context.Background()
	BucketImage = "garage:test"
	block := bucketDeployment(BucketImage, "", "")
	block.Generation = 1
	block.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	now := time.Now()
	f := &fakeBuckets{buckets: map[string]string{}}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-foo", Name: bucketSecret},
		Data: map[string][]byte{"bucket": []byte("app-foo-abc123"), "accessKeyId": []byte("GK" + strings.Repeat("0", 24)), "secretAccessKey": []byte(strings.Repeat("0", 64))}}
	admin := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: block.Namespace, Name: bucketBlock},
		Data: map[string][]byte{"rpcSecret": []byte(strings.Repeat("0", 64)), "adminToken": []byte("token")}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), block, sec, admin), Buckets: f, Now: func() time.Time { return now }}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "foo"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Bucket: true, BucketPublic: true}}}
	for i, step := range []struct {
		origins []string
		later   time.Duration
		calls   int
	}{
		{[]string{"https://foo.cell.test"}, 0, 1},
		{[]string{"https://foo.cell.test"}, time.Minute, 1},
		{[]string{"https://foo.cell.test", "https://extra.test"}, 0, 2},
		{[]string{"https://foo.cell.test", "https://extra.test"}, bucketResync, 3},
	} {
		now = now.Add(step.later)
		if _, wait, err := r.ensureBucket(ctx, app, cell.Config{Domain: "cell.test"}, step.origins); err != nil || wait != "" {
			t.Fatalf("step %d: wait %q, err %v", i, wait, err)
		}
		if f.ensured != step.calls {
			t.Errorf("step %d: %d calls, want %d", i, f.ensured, step.calls)
		}
	}
}

// A personal app gets no bucket yet: it waits and says why.
func TestPersonalAppBucket(t *testing.T) {
	mine := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: cellv1.AppSpec{Owner: "alice", Needs: cellv1.Needs{Bucket: true}}}
	r := &AppReconciler{Client: fake.NewClientBuilder().Build(), Buckets: store}
	if _, wait, err := r.ensureBucket(context.Background(), mine, cell.Config{Domain: "cell.test"}, nil); err != nil || strings.Contains(wait, "personal") {
		t.Errorf("wait %q, err %v", wait, err)
	}
	// Its egress reaches the S3 port of the object storage, and only with
	// a bucket.
	egress := func(app *cellv1.App) string {
		for _, o := range network(app) {
			if o.GetName() == appEgress {
				return fmt.Sprint(o.(*networkingv1.NetworkPolicy).Spec.Egress)
			}
		}
		return ""
	}
	if e := egress(mine); !strings.Contains(e, bucketBlock) || !strings.Contains(e, "3900") {
		t.Errorf("egress %s", e)
	}
	mine.Spec.Needs.Bucket = false
	if e := egress(mine); strings.Contains(e, bucketBlock) {
		t.Errorf("egress without a bucket %s", e)
	}
}

// Only the buckets of the namespace's own form go, never the one its
// Secret names while the namespace stands; once it is gone, all of them.
func TestDropBuckets(t *testing.T) {
	ctx := context.Background()
	b := &fakeBuckets{buckets: map[string]string{"app-x-abc123": "", "app-x-def456": "", "app-x-y-123456": "", "app-xy-654321": ""}}
	block := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: bucketBlock}, Data: map[string][]byte{"adminToken": []byte("t")}}
	named := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-x", Name: bucketSecret}, Data: map[string][]byte{"bucket": []byte("app-x-def456")}}
	if done, err := dropBuckets(ctx, fake.NewClientBuilder().Build(), b, "app-x"); !done || err != nil || len(b.buckets) != 4 {
		t.Errorf("without the object storage: done %v, err %v, left %v", done, err, b.buckets)
	}
	c := fake.NewClientBuilder().WithObjects(block, named).Build()
	if done, err := dropBuckets(ctx, c, b, "app-x"); !done || err != nil {
		t.Fatal(done, err)
	}
	if _, ok := b.buckets["app-x-abc123"]; ok || len(b.buckets) != 3 {
		t.Errorf("left %v", b.buckets)
	}
	if err := c.Delete(ctx, named); err != nil {
		t.Fatal(err)
	}
	if done, err := dropBuckets(ctx, c, b, "app-x"); !done || err != nil || len(b.buckets) != 2 {
		t.Errorf("namespace gone: done %v, err %v, left %v", done, err, b.buckets)
	}
}

// A new image whose rollout fails goes back to the one that ran, and is
// not tried again; a switch from a running image snapshots the metadata.
func TestBucketBlockRollsBack(t *testing.T) {
	ctx := context.Background()
	old := BucketImage
	defer func() { BucketImage = old }()
	f := &fakeBuckets{buckets: map[string]string{}}
	running := bucketDeployment("garage:1", "garage:1", "")
	running.Generation = 1
	running.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	c := fakeClient(k8s.Scheme(), running)
	r := &AppReconciler{Client: c, Buckets: f}
	image := func() (string, map[string]string) {
		var d appsv1.Deployment
		if err := c.Get(ctx, system(bucketBlock), &d); err != nil {
			t.Fatal(err)
		}
		return d.Spec.Template.Spec.Containers[0].Image, d.Annotations
	}

	BucketImage = "garage:2"
	if _, _, err := r.ensureBucketBlock(ctx); err != nil {
		t.Fatal(err)
	}
	if img, _ := image(); img != "garage:2" || f.snapshots != 1 {
		t.Fatalf("update: image %s, snapshots %d", img, f.snapshots)
	}
	// The new pod never gets ready.
	var d appsv1.Deployment
	_ = c.Get(ctx, system(bucketBlock), &d)
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, Conditions: []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", LastUpdateTime: metav1.NewTime(time.Now())}}}
	if err := c.Status().Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and it stays back on the next pass
		if _, _, err := r.ensureBucketBlock(ctx); err != nil {
			t.Fatal(err)
		}
		img, ann := image()
		if img != "garage:1" || ann[annFailedImage] != "garage:2" || ann[annHealthyImage] != "garage:1" {
			t.Fatalf("rollback: image %s, annotations %v", img, ann)
		}
	}
	if f.snapshots != 1 {
		t.Errorf("snapshots %d: a rollback from a pod that never ran cannot snapshot", f.snapshots)
	}
}

// A personal app's bucket goes once its own namespace is gone: on the pass
// after, the grants found no namespace (a real API server refuses objects
// in one that is gone; envtest does not, so the call is direct).
func TestPersonalRemovalDropsBucket(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "trial", Finalizers: []string{finalizer}, DeletionTimestamp: &now}, Spec: cellv1.AppSpec{Owner: "ada"}}
	block := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: bucketBlock}, Data: map[string][]byte{"adminToken": []byte("t")}}
	b := &fakeBuckets{buckets: map[string]string{"app-trial-cccccc": "GKtrial"}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), app, block), Identity: ident, Buckets: b}
	if _, err := r.remove(ctx, app, false); err != nil {
		t.Fatal(err)
	}
	if len(b.buckets) != 0 {
		t.Errorf("left %v", b.buckets)
	}
}

// A public bucket needs a bucket and an admin's approval (no personal
// app), and s3 is the cell's subdomain.
func TestPublicBucketRules(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		spec cellv1.AppSpec
		want string
	}{
		{cellv1.AppSpec{Needs: cellv1.Needs{BucketPublic: true}, Access: cellv1.Access{Subdomain: "x1", Port: 80, Auth: cellv1.Auth{Mode: "none"}}}, "bucketPublic needs bucket"},
		{cellv1.AppSpec{Owner: "ada", Needs: cellv1.Needs{Bucket: true, BucketPublic: true}, Access: cellv1.Access{Subdomain: "x2", Port: 80, Auth: cellv1.Auth{Mode: "proxy"}}}, "stays inside the cell"},
		{cellv1.AppSpec{Access: cellv1.Access{Subdomain: "s3", Port: 80, Auth: cellv1.Auth{Mode: "none"}}}, "belong to the cell"},
	} {
		c.spec.Version = "1"
		c.spec.Source = cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/x"}}
		err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "rules-" + c.spec.Access.Subdomain}, Spec: c.spec})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.want, err)
		}
	}
}
