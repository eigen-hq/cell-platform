package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Model is a language model the cell runs as a building block (E-230):
// the operator serves its file with llama.cpp, as many copies as asked, and
// the model gateway sends every request for cell- and the model's name to
// them, from apps, agents and outside clients alike. The same file may run under
// several names. It holds no data: its file is downloaded again, never
// backed up.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.ready`
// +kubebuilder:printcolumn:name="Waiting",type=string,JSONPath=`.status.waiting`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$')",message="a model's name is a lowercase name of at most 40 characters"
type Model struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelSpec   `json:"spec"`
	Status ModelStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="has(self.resources) && has(self.resources.requests) && 'memory' in self.resources.requests && quantity(string(self.resources.requests['memory'])).isGreaterThan(quantity('0'))",message="resources.requests.memory is the memory a copy needs, so it starts only on a machine that has it"
type ModelSpec struct {
	// File is the https address of the model's GGUF file. Pin it to a
	// commit, such as https://huggingface.co/<repo>/resolve/<commit>/<file>.gguf,
	// so every copy runs the file that was tried. No user or token in it:
	// agents read the address.
	// +kubebuilder:validation:Pattern=`^https://[^\s?#@/]+/[^\s?#]*\.gguf$`
	// +kubebuilder:validation:MaxLength=2048
	File string `json:"file"`
	// Replicas is how many copies run; each answers one request at a time
	// and holds its own copy of the file.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// Resources of each copy: the memory for the file and its context,
	// which every model states; later GPUs. The platform refuses none: a copy
	// no machine can take waits and says why.
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// Storage holds a copy's file. It stays as it is, since a StatefulSet
	// keeps the size of its volumes; remove the model and add it again.
	// +kubebuilder:default="8Gi"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the storage of a model stays as it is; remove the model and add it again"
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`
}

type ModelStatus struct {
	// Ready counts the copies that answer.
	Ready int32 `json:"ready,omitempty"`
	// Waiting tells why a copy does not run, such as no machine having the
	// memory it asks for.
	Waiting string `json:"waiting,omitempty"`
}

// +kubebuilder:object:root=true
type ModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Model `json:"items"`
}

func init() {
	register(&Model{}, &ModelList{})
}
