package api

import (
	"slices"
	"testing"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// What a rollback brings back and loses follows the change controller's
// rules (E-314).
func TestRollbackOf(t *testing.T) {
	data := &cellv1.App{Spec: cellv1.AppSpec{Needs: cellv1.Needs{
		Database: &cellv1.Database{}, Bucket: true,
		Volumes: []cellv1.Volume{{Name: "files", Size: resource.MustParse("1Gi")}},
	}}}
	personal := data.DeepCopy()
	personal.Spec.Owner = "lea"
	update := func(by string) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{Action: "update", Approval: cellv1.Approval{By: by}}}
	}
	for name, tc := range map[string]struct {
		cr   *cellv1.ChangeRequest
		app  *cellv1.App
		kind string
		lose []string
	}{
		"update of an app with data": {update(""), data, "restore", []string{"database", "volume:files", "bucket"}},
		"update without data":        {update(""), &cellv1.App{}, "spec", nil},
		"personal app":               {update(""), personal, "spec", nil},
		"applied itself":             {update(cellv1.PolicyAutonomy), data, "spec", nil},
		"restart":                    {&cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{Action: "restart"}}, data, "none", nil},
		"install":                    {&cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{Action: "install"}}, nil, "none", nil},
	} {
		got := rollbackOf(tc.cr, tc.app)
		if got.Kind != tc.kind || !slices.Equal(got.Loses, tc.lose) && len(tc.lose) > 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
