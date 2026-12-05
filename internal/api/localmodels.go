package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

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
	// Room tells, while a copy waits, that no machine has the memory it
	// needs (E-281).
	Room string `json:"room,omitempty"`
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
	machines, err := s.modelRoom(ctx)
	if err != nil {
		return err
	}
	out := []localModelView{}
	for i := range models.Items {
		v := viewLocalModel(&models.Items[i])
		if v.Waiting != "" {
			v.Room = roomFor(machines, models.Items[i].Spec.Resources.Requests.Memory().Value())
		}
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
func (s *Server) setLocalModel(w http.ResponseWriter, r *http.Request, c *Caller) error {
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
	// An agent's call is a proposal in its task (E-282): checked as the
	// model would be saved, and kept for an admin to approve.
	dry := c.Role == RoleAgent
	var update []client.UpdateOption
	var create []client.CreateOption
	if dry {
		update, create = append(update, client.DryRunAll), append(create, client.DryRunAll)
	}
	m.Name = name
	if exists {
		err = s.Kube.Update(ctx, &m, update...)
	} else {
		err = s.Kube.Create(ctx, &m, create...)
	}
	switch {
	case apierrors.IsInvalid(err):
		return errorf(http.StatusBadRequest, "%v", err)
	case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		return errorf(http.StatusConflict, "model %s changed meanwhile; try again", name)
	case err != nil:
		return err
	}
	if dry {
		raw, err := json.Marshal(cellModelProposal{Name: name, File: req.File, Replicas: req.Replicas, Memory: req.Memory, Storage: req.Storage})
		if err != nil {
			return err
		}
		return s.keepProposal(w, r, "setCellModel", raw, nil)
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

// What memory each machine has for copies of a model (E-281): the operator
// tells it every 30 seconds; nothing is refused for it.

type roomView struct {
	Machines []machineRoomView `json:"machines"`
	// Copies of the memory asked for that fit now, on all open machines.
	Copies *int64 `json:"copies,omitempty"`
}

type machineRoomView struct {
	Name string `json:"name"`
	// Memory is what the machine offers pods, Requested what its pods ask
	// for, in bytes.
	Memory    int64 `json:"memory"`
	Requested int64 `json:"requested"`
	// Free is what a new copy may take there: with model, its own copies
	// count as free, as a change replaces them.
	Free int64 `json:"free"`
	// Open: ready and taking new pods.
	Open   bool   `json:"open"`
	Copies *int64 `json:"copies,omitempty"`
}

func (s *Server) getModelRoom(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	q := r.URL.Query()
	var need int64
	if v := q.Get("memory"); v != "" {
		mem, err := resource.ParseQuantity(v)
		if err != nil || mem.Sign() <= 0 {
			return errorf(http.StatusBadRequest, "memory: the memory a copy needs, such as 8Gi")
		}
		need = mem.Value()
	}
	machines, err := s.modelRoom(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, room(machines, need, q.Get("model")))
	return nil
}

// modelRoom reads what the operator told; none before it told.
func (s *Server) modelRoom(ctx context.Context) ([]cell.MachineRoom, error) {
	var cm corev1.ConfigMap
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelsRoom}, &cm); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	var out []cell.MachineRoom
	if err := json.Unmarshal([]byte(cm.Data[cell.ModelsRoomKey]), &out); err != nil {
		return nil, fmt.Errorf("%s: %w", cell.ModelsRoom, err)
	}
	return out, nil
}

// room is each machine's memory for a copy, and with need how many copies
// of it fit there and in all.
func room(machines []cell.MachineRoom, need int64, model string) roomView {
	v := roomView{Machines: []machineRoomView{}}
	var all int64
	for _, m := range machines {
		mv := machineRoomView{Name: m.Name, Memory: m.Memory, Requested: m.Requested, Open: m.Open,
			Free: max(m.Memory-m.Requested+m.Models[model], 0)}
		if need > 0 {
			n := int64(0)
			if m.Open {
				n = mv.Free / need
			}
			mv.Copies = &n
			all += n
		}
		v.Machines = append(v.Machines, mv)
	}
	if need > 0 {
		v.Copies = &all
	}
	return v
}

// roomFor says why a copy that needs need waits, when it is memory: no
// open machine has that much free. "" when one has, or nothing was told.
func roomFor(machines []cell.MachineRoom, need int64) string {
	best, at := int64(-1), ""
	for _, m := range machines {
		if free := m.Memory - m.Requested; m.Open && free > best {
			best, at = free, m.Name
		}
	}
	switch {
	case len(machines) == 0 || need <= 0 || best >= need:
		return ""
	case best < 0:
		return "a copy needs " + gib(need) + "; no machine takes new copies now"
	}
	return fmt.Sprintf("a copy needs %s; the most a machine has free is %s (%s)", gib(need), gib(max(best, 0)), at)
}

// gib writes bytes in GiB, to a tenth.
func gib(n int64) string {
	return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + " GiB"
}

// cellModelProposal is a model the cell runs that an agent proposes
// (E-282): setCellModel's body and the model's name.
type cellModelProposal struct {
	Name     string `json:"name"`
	File     string `json:"file"`
	Replicas *int32 `json:"replicas,omitempty"`
	Memory   string `json:"memory"`
	Storage  string `json:"storage,omitempty"`
}

// cellModelApproval makes the approved proposal setCellModel's request.
func cellModelApproval(_ *Server, r *http.Request, values []byte) (*http.Request, error) {
	var q cellModelProposal
	if err := json.Unmarshal(values, &q); err != nil {
		return nil, fmt.Errorf("proposed model: %w", err)
	}
	r.SetPathValue("name", q.Name)
	q.Name = ""
	body, err := json.Marshal(struct {
		File     string `json:"file"`
		Replicas *int32 `json:"replicas,omitempty"`
		Memory   string `json:"memory"`
		Storage  string `json:"storage,omitempty"`
	}{q.File, q.Replicas, q.Memory, q.Storage})
	if err != nil {
		return nil, err
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	return r, nil
}

// cellModelDone tells the agent the model is saved and how many of its
// copies fit now (E-281).
func cellModelDone(ctx context.Context, s *Server, answer []byte) (string, error) {
	var v localModelView
	if err := json.Unmarshal(answer, &v); err != nil {
		return "", fmt.Errorf("saved model: %w", err)
	}
	text := "the model " + v.Model + " is saved; apps and agents reach it by that name once a copy answers, after its file is downloaded"
	mem, err := resource.ParseQuantity(v.Memory)
	if err != nil || v.Replicas == 0 {
		return text, nil
	}
	machines, err := s.modelRoom(ctx)
	if err != nil || len(machines) == 0 {
		return text, nil
	}
	fit := room(machines, mem.Value(), v.Model).Copies
	if fit != nil && *fit < int64(v.Replicas) {
		text += fmt.Sprintf("; %d of its %d copies fit on the machines now, the others wait until one has %s free", min(*fit, int64(v.Replicas)), v.Replicas, gib(mem.Value()))
	}
	return text, nil
}
