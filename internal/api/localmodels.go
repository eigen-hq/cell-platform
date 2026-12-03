package api

import (
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Models the cell runs (E-230): an admin adds, changes and removes them;
// apps, agents and outside clients ask the gateway for them by name. The
// platform refuses none for lack of hardware: a copy no machine can take
// waits and says why.

type localModelView struct {
	Name string `json:"name"`
	// Model is the name clients ask the gateway for: cell- and the name.
	Model    string `json:"model"`
	File     string `json:"file"`
	Replicas int32  `json:"replicas"`
	Memory   string `json:"memory"`
	Storage  string `json:"storage"`
	Ready    int32  `json:"ready"`
	Waiting  string `json:"waiting,omitempty"`
	// Apps and Agents ask for it now.
	Apps   []string `json:"apps"`
	Agents []string `json:"agents"`
}

func (s *Server) listLocalModels(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx := r.Context()
	var models cellv1.ModelList
	var apps cellv1.AppList
	var agents cellv1.AgentList
	for _, l := range []client.ObjectList{&models, &apps, &agents} {
		if err := s.Kube.List(ctx, l); err != nil {
			return err
		}
	}
	out := []localModelView{}
	for i := range models.Items {
		v := viewLocalModel(&models.Items[i])
		for _, a := range apps.Items {
			if a.Spec.Needs.Models == v.Model {
				v.Apps = append(v.Apps, a.Name)
			}
		}
		for _, a := range agents.Items {
			if a.Spec.Model == v.Model {
				v.Agents = append(v.Agents, a.Name)
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func viewLocalModel(m *cellv1.Model) localModelView {
	v := localModelView{Name: m.Name, Model: cell.LocalModelPrefix + m.Name, File: m.Spec.File, Replicas: 1,
		Memory: m.Spec.Resources.Requests.Memory().String(), Ready: m.Status.Ready, Waiting: m.Status.Waiting, Apps: []string{}, Agents: []string{}}
	if m.Spec.Replicas != nil {
		v.Replicas = *m.Spec.Replicas
	}
	if m.Spec.Storage != nil {
		v.Storage = m.Spec.Storage.String()
	}
	return v
}

// setLocalModel adds a model the cell runs or changes it. Its storage
// stays as it was made.
func (s *Server) setLocalModel(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		File     string `json:"file"`
		Replicas *int32 `json:"replicas"`
		Memory   string `json:"memory"`
		Storage  string `json:"storage"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	name := r.PathValue("name")
	if !cell.LocalModelName.MatchString(name) {
		return errorf(http.StatusBadRequest, "a model's name is a lowercase name of at most 40 characters")
	}
	mem, err := resource.ParseQuantity(req.Memory)
	if err != nil || mem.Sign() <= 0 {
		return errorf(http.StatusBadRequest, "memory: the memory a copy needs for its file and context, such as 8Gi")
	}
	ctx := r.Context()
	var m cellv1.Model
	err = s.Kube.Get(ctx, client.ObjectKey{Name: name}, &m)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if req.Storage != "" {
		q, err := resource.ParseQuantity(req.Storage)
		if err != nil {
			return errorf(http.StatusBadRequest, "storage: room for the file, such as 8Gi")
		}
		m.Spec.Storage = &q
	}
	m.Spec.File, m.Spec.Replicas = req.File, req.Replicas
	if m.Spec.Resources.Requests == nil {
		m.Spec.Resources.Requests = corev1.ResourceList{}
	}
	m.Spec.Resources.Requests[corev1.ResourceMemory] = mem
	if exists {
		err = s.Kube.Update(ctx, &m)
	} else {
		m.Name = name
		err = s.Kube.Create(ctx, &m)
	}
	switch {
	case apierrors.IsInvalid(err):
		return errorf(http.StatusBadRequest, "%v", err)
	case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		return errorf(http.StatusConflict, "model %s changed meanwhile; try again", name)
	case err != nil:
		return err
	}
	affects(ctx, "model/"+name)
	writeJSON(w, http.StatusOK, viewLocalModel(&m))
	return nil
}

// removeLocalModel removes a model the cell runs, even one apps or agents
// still ask for: their calls fail until they name another.
func (s *Server) removeLocalModel(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	m := &cellv1.Model{}
	m.Name = name
	err := s.Kube.Delete(r.Context(), m)
	if apierrors.IsNotFound(err) {
		return errorf(http.StatusNotFound, "no model %q", name)
	}
	if err != nil {
		return err
	}
	affects(r.Context(), "model/"+name)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
