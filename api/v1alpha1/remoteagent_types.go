package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RemoteAgent is an agent outside the cell that the cell's agents may ask
// over A2A (E-146). An admin registering it is the approval: only the
// agents it lists may call it. Its credential, if any, is the key of its
// name in Secret cell-remote-agents, which only the API reads.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.url`
// +kubebuilder:printcolumn:name="Agents",type=string,JSONPath=`.spec.agents`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$')",message="a remote agent's name is a lowercase name of at most 40 characters"
type RemoteAgent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec RemoteAgentSpec `json:"spec"`
}

type RemoteAgentSpec struct {
	// URL is the agent's A2A JSON-RPC endpoint.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^https://[^/?#@\s]+(/[^?#\s]*)?$`
	URL string `json:"url"`
	// Description tells the cell's agents what the remote agent is for.
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`
	// Agents are the cell's agents that may ask it; * stands for all of
	// them, none for nobody.
	// +kubebuilder:validation:items:Pattern=`^(\*|[a-z]([a-z0-9-]{0,28}[a-z0-9])?)$`
	Agents []string `json:"agents,omitempty"`
}

// Allows tells whether the cell's agent may ask it.
func (s RemoteAgentSpec) Allows(agent string) bool {
	return slices.Contains(s.Agents, "*") || slices.Contains(s.Agents, agent)
}

// +kubebuilder:object:root=true
type RemoteAgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RemoteAgent `json:"items"`
}

func init() {
	register(&RemoteAgent{}, &RemoteAgentList{})
}
