package api

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/notify"
)

// A channel the cell's warnings go to besides mail (E-267). Its URL holds
// the service's token, so the API never gives it out.
type channelView struct {
	Name    string `json:"name"`
	Service string `json:"service"`
}

func (s *Server) listChannels(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	channels, err := notify.Read(r.Context(), s.Kube)
	if err != nil {
		return err
	}
	out := []channelView{}
	for _, name := range slices.Sorted(maps.Keys(channels)) {
		out = append(out, channelView{name, notify.Service(channels[name])})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// setChannel adds or replaces a channel. It is saved only once a test
// message reached it.
func (s *Server) setChannel(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		URL string `json:"url"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	name := r.PathValue("name")
	if !remoteName.MatchString(name) {
		return errorf(http.StatusBadRequest, "name: a lowercase name of at most 40 characters")
	}
	u, err := notify.URL(req.URL)
	if err != nil {
		return errorf(http.StatusBadRequest, "url: %v", err)
	}
	if err := s.sendTest(r.Context(), name, u); err != nil {
		return err
	}
	if err := s.setSecretKey(r.Context(), notify.Secret, name, []byte(u)); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, channelView{name, notify.Service(u)})
	return nil
}

func (s *Server) removeChannel(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	if err := s.setSecretKey(r.Context(), notify.Secret, r.PathValue("name"), nil); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// testChannel sends a test message to a channel.
func (s *Server) testChannel(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	channels, err := notify.Read(r.Context(), s.Kube)
	if err != nil {
		return err
	}
	name := r.PathValue("name")
	u, ok := channels[name]
	if !ok {
		return errorf(http.StatusNotFound, "no channel %s", name)
	}
	if err := s.sendTest(r.Context(), name, u); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) sendTest(ctx context.Context, name, u string) error {
	cfg, err := cell.LoadConfig(ctx, s.Kube)
	if err != nil {
		return err
	}
	send := s.SendChannel
	if send == nil {
		send = notify.Send
	}
	if err := send(ctx, u, fmt.Sprintf("Test from the cell %s", cfg.Domain),
		fmt.Sprintf("The cell %s sends its warnings here, as channel %s.", cfg.Domain, name)); err != nil {
		return errorf(http.StatusBadRequest, "test message to %s failed: %v", name, err)
	}
	return nil
}
