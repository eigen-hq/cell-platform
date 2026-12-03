package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Keys from outside the cell to its model gateway (E-231): a client such as
// an editor on a laptop calls the cell's models at ModelsHost with one. The
// API keeps only each key's hash; the key is shown once.

type modelKeyView struct {
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	By      string    `json:"by"`
	// Stopped is a key at its budget: the gateway refuses it (E-232).
	Stopped bool `json:"stopped"`
}

type modelKeyMade struct {
	modelKeyView
	Key string `json:"key"`
	// The addresses an Anthropic and an OpenAI-compatible client take.
	AnthropicURL string `json:"anthropicUrl,omitempty"`
	OpenAIURL    string `json:"openaiUrl,omitempty"`
}

// modelKeysMap is ConfigMap ModelKeys: the keys by name, and the stopped
// ones in an annotation.
func (s *Server) modelKeysMap(ctx context.Context) (corev1.ConfigMap, error) {
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}, &cm)
	return cm, client.IgnoreNotFound(err)
}

func (s *Server) modelKeys(ctx context.Context) (map[string]string, error) {
	cm, err := s.modelKeysMap(ctx)
	return cm.Data, err
}

func (s *Server) patchModelKeys(ctx context.Context, patch map[string]any) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = cell.SystemNamespace, cell.ModelKeys
	return s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, data))
}

func (s *Server) patchModelKey(ctx context.Context, name string, value any) error {
	return s.patchModelKeys(ctx, map[string]any{"data": map[string]any{name: value}})
}

func (s *Server) listModelKeys(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	cm, err := s.modelKeysMap(r.Context())
	if err != nil {
		return err
	}
	stopped := strings.Fields(cm.Annotations[cell.ModelKeysStopped])
	out := []modelKeyView{}
	for _, name := range slices.Sorted(maps.Keys(cm.Data)) {
		// <hash> <unix seconds> <who>
		f := strings.Fields(cm.Data[name])
		v := modelKeyView{Name: name, Stopped: slices.Contains(stopped, name)}
		if len(f) == 3 {
			if sec, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				v.Created = time.Unix(sec, 0).UTC()
			}
			v.By = f[2]
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) addModelKey(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if !cell.LocalModelName.MatchString(req.Name) {
		return errorf(http.StatusBadRequest, "name %q: lowercase letters, digits and dashes, starting with a letter, at most 40", req.Name)
	}
	data, err := s.modelKeys(r.Context())
	if err != nil {
		return err
	}
	if _, ok := data[req.Name]; ok {
		return errorf(http.StatusConflict, "a key %q exists: remove it first to make a new one", req.Name)
	}
	key := "cell-" + rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(key))
	now := s.now().UTC().Truncate(time.Second)
	if err := s.patchModelKey(r.Context(), req.Name, fmt.Sprintf("sha256:%s %d %s", hex.EncodeToString(sum[:]), now.Unix(), c.Username)); err != nil {
		return err
	}
	affects(r.Context(), "model-key/"+req.Name)
	out := modelKeyMade{modelKeyView: modelKeyView{Name: req.Name, Created: now, By: c.Username}, Key: key}
	if s.ModelsHost != "" {
		out.AnthropicURL, out.OpenAIURL = "https://"+s.ModelsHost, "https://"+s.ModelsHost+"/v1"
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Server) removeModelKey(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	data, err := s.modelKeys(r.Context())
	if err != nil {
		return err
	}
	if _, ok := data[name]; !ok {
		return errorf(http.StatusNotFound, "no key %q", name)
	}
	// A merge patch removes a key with null.
	if err := s.patchModelKey(r.Context(), name, nil); err != nil {
		return err
	}
	// Its budget goes with it: a new key of the name starts without one.
	b, err := s.budget(r.Context())
	if err != nil {
		return err
	}
	if _, ok := b.Keys[name]; ok {
		delete(b.Keys, name)
		if err := s.saveBudget(r.Context(), b); err != nil {
			return err
		}
	}
	affects(r.Context(), "model-key/"+name)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
