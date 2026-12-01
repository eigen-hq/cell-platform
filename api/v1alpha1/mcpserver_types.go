package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MCPServer is an MCP server outside the cell whose tools the cell's
// agents may call (E-163). An admin registering it is the approval: only
// the agents it lists may call it, and only the tools it marks read-only.
// Its endpoint and token are the key of its name in Secret
// cell-mcp-servers, which only the API reads: an endpoint may carry a key
// in its path or query.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Agents",type=string,JSONPath=`.spec.agents`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$')",message="an MCP server's name is a lowercase name of at most 40 characters"
type MCPServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec MCPServerSpec `json:"spec"`
}

type MCPServerSpec struct {
	// Description tells the cell's agents what the server is for.
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`
	// Agents are the cell's agents that may call it; * stands for all of
	// them, none for nobody.
	// +kubebuilder:validation:items:Pattern=`^(\*|[a-z]([a-z0-9-]{0,28}[a-z0-9])?)$`
	Agents []string `json:"agents,omitempty"`
	// Endpoint is the ID of the endpoint in Secret cell-mcp-servers that
	// the tool marks are for. The API sets both and calls the server only
	// while they match, so marks never meet an endpoint they were not set for.
	// +kubebuilder:validation:MaxLength=64
	Endpoint string `json:"endpoint,omitempty"`
	// ReadOnly are the tools an admin found to only read: the agents call
	// these, a person the others. The server's own marks do not count: it
	// is not the cell's.
	// +kubebuilder:validation:MaxItems=500
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]{1,128}$`
	ReadOnly []string `json:"readOnly,omitempty"`
}

// Allows tells whether the cell's agent may call it.
func (s MCPServerSpec) Allows(agent string) bool {
	return slices.Contains(s.Agents, "*") || slices.Contains(s.Agents, agent)
}

// +kubebuilder:object:root=true
type MCPServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPServer `json:"items"`
}

func init() {
	register(&MCPServer{}, &MCPServerList{})
}
