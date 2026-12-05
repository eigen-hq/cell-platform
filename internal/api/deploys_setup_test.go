package api

import (
	"testing"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// An agent reads a deploy's setup without the secret a person typed into
// its settings; people see it as typed (E-255).
func TestDeploySetupWithheldFromAgents(t *testing.T) {
	d := &cellv1.Deploy{Spec: cellv1.DeploySpec{Start: &cellv1.DeployStart{Name: "app", Setup: &cellv1.DeploySetup{
		Settings: []cellv1.SetupSetting{{Name: "SMTP_PASSWORD", Value: "hunter2-secret"}, {Name: "TZ", Value: "UTC"}}}}}}
	agent := viewDeployFor(&Caller{Role: RoleAgent}, d).Start.Setup.Settings
	if agent[0].Value == "hunter2-secret" || agent[1].Value != "UTC" {
		t.Errorf("agent reads %+v", agent)
	}
	if person := viewDeployFor(&Caller{Role: "admin"}, d).Start.Setup.Settings; person[0].Value != "hunter2-secret" {
		t.Errorf("person reads %+v", person)
	}
	if d.Spec.Start.Setup.Settings[0].Value != "hunter2-secret" {
		t.Error("the view changed the deploy")
	}
}
