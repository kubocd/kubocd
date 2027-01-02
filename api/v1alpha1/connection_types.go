/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type ConnectionSpec struct {

	// Define the service type and allow validation of rendered 'values'
	// +kubebuilder:validation:Required
	Contract string `json:"contract"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default=100
	Priority int `json:"priority"`

	// Must comply to the schema defined by contract
	// +kubebuilder:validation:Optional
	Values *apiextensionsv1.JSON `json:"values"`

	// For managed connections, the output name (Set by the release controller, at creation)
	// +kubebuilder:validation:Optional
	OutputName string `json:"outputName,omitempty"`

	// A human oriented description
	// +kubebuilder:validation:Optional
	Description string `json:"description,omitempty"`

	// Namespaces explicitly allowed to consume this Connection across namespaces.
	// Private to the Connection's own namespace when omitted or empty.
	// +kubebuilder:validation:Optional
	AllowedNamespaces AllowedNamespaces `json:"allowedNamespaces,omitempty"`
}

// ConnectionPhase describes the validation state of a Connection.
type ConnectionPhase string

const ConnectionPhaseReady = ConnectionPhase("READY")
const ConnectionPhaseError = ConnectionPhase("ERROR")

type ConnectionStatus struct {
	Phase ConnectionPhase `json:"phase"`
	// Name of the owner release (In case of managed connection). To be displayed to the user
	// +kubebuilder:validation:Optional
	Parent string `json:"parent,omitempty"`
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// ObservedGeneration is the .metadata.generation of the Connection this status was written for.
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ContractGeneration is the .metadata.generation of the contract this
	// connection was last checked against.
	// +kubebuilder:validation:Optional
	ContractGeneration int64 `json:"contractGeneration,omitempty"`
	// ContractUID is the .metadata.uid of the contract this connection was last checked against.
	// +kubebuilder:validation:Optional
	ContractUID types.UID `json:"contractUID,omitempty"`
	// ClusterContract. For user usage
	// +kubebuilder:validation:Optional as empty in initial state
	ContractKind Kind `json:"contractKind,omitempty"`
	// Decorated contract name, for user display
	// +kubebuilder:validation:Optional as empty in initial state
	ContractDisplay string `json:"contractDisplay,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cnx
// +kubebuilder:printcolumn:name="Contract",type=string,JSONPath=`.status.contractDisplay`
// +kubebuilder:printcolumn:name="Description",type=string,JSONPath=`.spec.description`
// +kubebuilder:printcolumn:name="Pri.",type=integer,JSONPath=`.spec.priority`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Parent Rel.",type=string,JSONPath=`.status.parent`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

type Connection struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ConnectionSpec   `json:"spec,omitempty"`
	Status ConnectionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type ConnectionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Connection `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Connection{}, &ConnectionList{})
}

// IsReady reports whether the Connection is READY for its current spec generation and not terminating.
func (cnx *Connection) IsReady() bool {
	return cnx.DeletionTimestamp.IsZero() &&
		cnx.Status.Phase == ConnectionPhaseReady &&
		cnx.Status.ObservedGeneration == cnx.Generation
}

// AllowsNamespace reports whether consumerNamespace is permitted to read this Connection.
func (cnx *Connection) AllowsNamespace(consumerNamespace string) bool {
	return cnx.Spec.AllowedNamespaces.AllowsNamespace(cnx.Namespace, consumerNamespace)
}

func (cnx *Connection) GetKind() Kind {
	return KindConnection
}

func (cnx *Connection) GetValues() *apiextensionsv1.JSON {
	return cnx.Spec.Values
}

func (cnx *Connection) GetValuesRaw() []byte {
	if cnx.Spec.Values == nil {
		return nil
	}
	return cnx.Spec.Values.Raw
}

func (cnx *Connection) GetContract() string {
	return cnx.Spec.Contract
}

func (cnx *Connection) GetOutputName() string {
	return cnx.Spec.OutputName
}

func (cnx *Connection) GetPriority() int {
	return cnx.Spec.Priority
}

func (cnx *Connection) GetStatusPhase() ConnectionPhase {
	return cnx.Status.Phase
}
