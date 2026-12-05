// Package v1alpha1 contains the API types of the cell.
//
// The API group is defined here and only here (placeholder, see O-03).
// +kubebuilder:object:generate=true
// +groupName=cell.internal
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "cell.internal", Version: "v1alpha1"}
	SchemeBuilder runtime.SchemeBuilder
	// AddToScheme registers every type added with register.
	AddToScheme = SchemeBuilder.AddToScheme
)

// register adds the API types of this group to the scheme builder.
func register(objs ...runtime.Object) {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, objs...)
		metav1.AddToGroupVersion(s, GroupVersion)
		return nil
	})
}

// Label keys put on everything the platform creates for an app.
var (
	LabelApp      = GroupVersion.Group + "/app"
	LabelRetained = GroupVersion.Group + "/retained"
	// LabelRestoreTest marks the copy a restore test made of the app it
	// names (E-275).
	LabelRestoreTest = GroupVersion.Group + "/restore-test"
	// LabelDeploy names the deploy a change or task belongs to (E-186).
	LabelDeploy = GroupVersion.Group + "/deploy"
	// AnnotationDescription and AnnotationCategory on a catalog entry say in
	// plain words what the app is for and where the catalog files it.
	AnnotationDescription = GroupVersion.Group + "/description"
	AnnotationCategory    = GroupVersion.Group + "/category"
	// AnnotationOwner names the owner of a personal app's namespace (E-189);
	// an annotation, since a username need not be a valid label value.
	AnnotationOwner = GroupVersion.Group + "/owner"
	// AnnotationAppGeneration on a change is the app's generation its patch
	// was made against; the change fails when the app moved on (E-195).
	AnnotationAppGeneration = GroupVersion.Group + "/app-generation"
	// AnnotationAppUID on a change is the app its patch was made for; the
	// change fails on another app under the name, whoever approved it.
	AnnotationAppUID = GroupVersion.Group + "/app-uid"
	// AnnotationChange on an app is the UID of the change that last wrote
	// its spec, so a change never takes another writer's equal spec, nor
	// that of an earlier change under its name, for its own.
	AnnotationChange = GroupVersion.Group + "/change"
	// AnnotationAssistant on a task is "true" when a person's assistant
	// (E-141) or an outside agent (A2A) opened or answered it and "false"
	// when none did; a task
	// without it predates the mark. Only "false" lets its agent's changes
	// apply themselves (E-205).
	AnnotationAssistant = GroupVersion.Group + "/assistant"
	// AnnotationCredentialsVersion on an app's pod template carries the
	// version of its credentials, so its pods restart when people enter a
	// credential anew; the API treats a pod with it as one that may print
	// credentials.
	AnnotationCredentialsVersion = GroupVersion.Group + "/credentials-version"
)
